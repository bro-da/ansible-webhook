package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/adnanh/webhook/internal/hook"
	"github.com/gorilla/mux"
)

const (
	ansibleJobLimit  = 128
	ansibleJobTTL    = time.Hour
	ansibleBodyLimit = 1 << 20
)

type ansibleSelection struct {
	playbook      string
	playbookAlias string
	targetAlias   string
	target        hook.AnsibleTarget
	profileName   string
	profile       hook.AnsibleProfile
	inputJSON     []byte
}

func (s ansibleSelection) inventory(h *hook.Hook) string {
	if s.target.Inventory != "" {
		return s.target.Inventory
	}
	return h.AnsibleInventory
}

func (s ansibleSelection) timeout(h *hook.Hook) time.Duration {
	if s.profile.Duration != 0 {
		return s.profile.Duration
	}
	return h.AnsibleJobs.RunTimeout
}

func (s ansibleSelection) inputs(h *hook.Hook, r *hook.Request) hookInputs {
	if s.inputJSON != nil {
		return hookInputs{RequestJSON: s.inputJSON}
	}
	return collectHookInputs(h, r)
}

func selector(r *http.Request, query url.Values, name, header string) string {
	values := query[name]
	headers := r.Header.Values(header)
	if len(values)+len(headers) != 1 {
		return ""
	}
	if len(headers) == 1 {
		return headers[0]
	}
	return values[0]
}

func selectAnsibleRun(h *hook.Hook, r *http.Request) (ansibleSelection, bool) {
	var selection ansibleSelection
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return selection, false
	}
	selection.playbook = h.ExecutePlaybook
	if github := h.AnsibleJobs.GitHub; github != nil {
		if query.Has("playbook") || query.Has("target") ||
			len(r.Header.Values("X-Ansible-Playbook")) != 0 || len(r.Header.Values("X-Ansible-Target")) != 0 {
			return selection, false
		}
		selection.playbookAlias = github.Playbook
		if selection.playbook == "" {
			selection.playbook = h.AnsibleJobs.Playbooks[github.Playbook]
		}
		selection.targetAlias = github.Target
		selection.target = h.AnsibleJobs.Targets[github.Target]
		return selection, selection.playbook != "" && selection.target.Limit != ""
	}
	if selection.playbook == "" {
		selection.playbookAlias = selector(r, query, "playbook", "X-Ansible-Playbook")
		selection.playbook = h.AnsibleJobs.Playbooks[selection.playbookAlias]
	} else if query.Has("playbook") || len(r.Header.Values("X-Ansible-Playbook")) != 0 {
		return selection, false
	}
	selection.targetAlias = selector(r, query, "target", "X-Ansible-Target")
	selection.target = h.AnsibleJobs.Targets[selection.targetAlias]
	return selection, selection.playbook != "" && selection.target.Limit != ""
}

func ansibleSecretEnv(config *hook.AnsibleJobs) []string {
	if config == nil {
		return nil
	}
	names := make([]string, 0, len(config.Targets)+1)
	for _, target := range config.Targets {
		names = append(names, target.SecretEnv)
	}
	if config.GitHub != nil {
		names = append(names, config.GitHub.SecretEnv)
	}
	return names
}

func ansibleProcessEnvironment(env []string, exclude []string) []string {
	secrets := make(map[string]bool, len(exclude))
	for _, name := range exclude {
		secrets[name] = true
	}
	hooksMu.RLock()
	for _, hooks := range loadedHooksFromFiles {
		for _, h := range hooks {
			for _, name := range ansibleSecretEnv(h.AnsibleJobs) {
				secrets[name] = true
			}
		}
	}
	hooksMu.RUnlock()
	filtered := env[:0]
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if !secrets[name] {
			filtered = append(filtered, entry)
		}
	}
	return filtered
}

func validAnsibleToken(r *http.Request, secretEnv string) bool {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return false
	}
	scheme, token, _ := strings.Cut(values[0], " ")
	if !strings.EqualFold(scheme, "Bearer") || token == "" {
		return false
	}
	expected := os.Getenv(secretEnv)
	gotHash, expectedHash := sha256.Sum256([]byte(token)), sha256.Sum256([]byte(expected))
	return expected != "" && subtle.ConstantTimeCompare(gotHash[:], expectedHash[:]) == 1
}

type ansibleJob struct {
	ID         string     `json:"id"`
	Hook       string     `json:"hook"`
	Playbook   string     `json:"playbook,omitempty"`
	Profile    string     `json:"profile,omitempty"`
	Target     string     `json:"target"`
	Status     string     `json:"status"`
	QueuedAt   time.Time  `json:"queued_at"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	ExitCode   *int       `json:"exit_code,omitempty"`
	secretEnv  string
}

type ansibleWork struct {
	job       *ansibleJob
	hook      *hook.Hook
	request   *hook.Request
	selection ansibleSelection
}

type ansibleJobQueue struct {
	mu             sync.Mutex
	jobs           map[string]*ansibleJob
	queues         map[string][]ansibleWork
	db             *sql.DB
	durableWorkers map[string]bool
}

var ansibleJobs = ansibleJobQueue{
	jobs:   make(map[string]*ansibleJob),
	queues: make(map[string][]ansibleWork),
}

func (q *ansibleJobQueue) prune(now time.Time) *ansibleJob {
	var oldest *ansibleJob
	for id, job := range q.jobs {
		if job.FinishedAt == nil {
			continue
		}
		if now.Sub(*job.FinishedAt) >= ansibleJobTTL {
			delete(q.jobs, id)
		} else if oldest == nil || job.FinishedAt.Before(*oldest.FinishedAt) {
			oldest = job
		}
	}
	return oldest
}

var errAnsibleQueueFull = errors.New("Ansible job queue is full")

func (q *ansibleJobQueue) lookupJob(id string) (ansibleJob, error) {
	if stored := q.jobs[id]; stored != nil {
		return *stored, nil
	}
	if q.db != nil {
		return loadAnsibleJob(q.db, id)
	}
	return ansibleJob{}, nil
}

func (q *ansibleJobQueue) submit(h *hook.Hook, r *hook.Request, selection ansibleSelection, delivery *githubDelivery) (ansibleJob, bool, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return ansibleJob{}, false, err
	}
	job := ansibleJob{
		ID: hex.EncodeToString(random[:]), Hook: h.ID, Playbook: selection.playbookAlias,
		Target: selection.targetAlias, Profile: selection.profileName, Status: "queued", QueuedAt: time.Now().UTC(),
		secretEnv: selection.target.SecretEnv,
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	if q.db != nil {
		return q.submitDurable(h, r, selection, job, delivery)
	}
	if delivery != nil {
		return ansibleJob{}, false, errors.New("GitHub delivery store is unavailable")
	}
	oldest := q.prune(job.QueuedAt)
	if len(q.jobs) >= ansibleJobLimit {
		if oldest == nil {
			return ansibleJob{}, false, errAnsibleQueueFull
		}
		delete(q.jobs, oldest.ID)
	}
	stored := job
	q.jobs[job.ID] = &stored
	queue := selection.target.Queue
	_, active := q.queues[queue]
	q.queues[queue] = append(q.queues[queue], ansibleWork{&stored, h, r, selection})
	if !active {
		go q.run(queue)
	}
	return job, false, nil
}

// submitDurable is called with q.mu locked so an idle worker cannot miss a new job.
func (q *ansibleJobQueue) submitDurable(h *hook.Hook, r *hook.Request, selection ansibleSelection, job ansibleJob, delivery *githubDelivery) (ansibleJob, bool, error) {
	if delivery != nil {
		id, err := findGitHubJob(q.db, h.ID, *delivery)
		if err != nil {
			return ansibleJob{}, false, err
		}
		if id != "" {
			existing, err := q.lookupJob(id)
			return existing, true, err
		}
	}

	directory, err := filepath.Abs(h.CommandWorkingDirectory)
	if err != nil {
		return ansibleJob{}, false, err
	}
	run := persistedAnsibleRun{
		Playbook: selection.playbook, Inventory: selection.inventory(h), Directory: directory,
		Limit: selection.target.Limit, Timeout: selection.timeout(h), Options: selection.profile.Options,
		Inputs: selection.inputs(h, r), SecretEnv: ansibleSecretEnv(h.AnsibleJobs),
	}
	queue := selection.target.Queue
	inserted, err := enqueueAnsibleJob(q.db, queue, job, run, delivery)
	if err != nil {
		return ansibleJob{}, false, err
	}
	if !inserted {
		id, err := findGitHubJob(q.db, h.ID, *delivery)
		if err != nil {
			return ansibleJob{}, false, err
		}
		if id == "" {
			return ansibleJob{}, false, errors.New("could not reserve a unique job ID")
		}
		existing, err := q.lookupJob(id)
		return existing, true, err
	}
	q.startDurableWorker(queue)
	return job, false, nil
}

// startDurableWorker is called with q.mu locked.
func (q *ansibleJobQueue) startDurableWorker(queue string) {
	if q.durableWorkers == nil {
		q.durableWorkers = make(map[string]bool)
	}
	if !q.durableWorkers[queue] {
		q.durableWorkers[queue] = true
		go q.runDurable(queue)
	}
}

func (q *ansibleJobQueue) resume() error {
	if q.db == nil {
		return nil
	}
	queues, err := pendingAnsibleQueues(q.db)
	if err != nil {
		return err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, queue := range queues {
		q.startDurableWorker(queue)
	}
	return nil
}

func (q *ansibleJobQueue) runDurable(queue string) {
	for {
		q.mu.Lock()
		job, run, err := claimAnsibleJob(q.db, queue)
		if err == nil && job.ID == "" {
			delete(q.durableWorkers, queue)
			q.mu.Unlock()
			return
		}
		q.mu.Unlock()
		if err != nil {
			log.Printf("Could not claim an Ansible job in queue %q: %v", queue, err)
			time.Sleep(time.Second)
			continue
		}
		completed := executeAnsibleJob(job, run.Timeout, func(ctx context.Context) error {
			h := &hook.Hook{
				ID: job.Hook, ExecutePlaybook: run.Playbook, AnsibleInventory: run.Inventory,
				CommandWorkingDirectory: run.Directory, AnsibleJobs: &hook.AnsibleJobs{},
			}
			cmd, err := newAnsibleCommand(ctx, h, run.Limit, run.Options)
			if err != nil {
				return err
			}
			_, err = runHookCommand(cmd, h, job.ID, run.Inputs, run.SecretEnv)
			return err
		})
		for {
			if err := finishAnsibleJob(q.db, completed); err != nil {
				log.Printf("Could not persist status for Ansible job %s: %v", job.ID, err)
				time.Sleep(time.Second)
				continue
			}
			break
		}
		logAnsibleJob(completed)
	}
}

func (q *ansibleJobQueue) run(queue string) {
	for {
		q.mu.Lock()
		pending := q.queues[queue]
		if len(pending) == 0 {
			delete(q.queues, queue)
			q.mu.Unlock()
			return
		}
		work := pending[0]
		pending[0] = ansibleWork{}
		q.queues[queue] = pending[1:]
		started := time.Now().UTC()
		work.job.Status, work.job.StartedAt = "running", &started
		job := *work.job
		q.mu.Unlock()

		h := *work.hook
		h.ExecutePlaybook = work.selection.playbook
		h.AnsibleInventory = work.selection.inventory(&h)
		job = executeAnsibleJob(job, work.selection.timeout(&h), func(ctx context.Context) error {
			cmd, err := newAnsibleCommand(ctx, &h, work.selection.target.Limit, work.selection.profile.Options)
			if err != nil {
				return err
			}
			_, err = runHookCommand(cmd, &h, work.request.ID, work.selection.inputs(&h, work.request), ansibleSecretEnv(h.AnsibleJobs))
			return err
		})
		q.mu.Lock()
		*work.job = job
		q.mu.Unlock()
		logAnsibleJob(job)
	}
}

func executeAnsibleJob(job ansibleJob, timeout time.Duration, execute func(context.Context) error) ansibleJob {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	err := execute(ctx)
	finished := time.Now().UTC()
	job.FinishedAt = &finished
	var exitErr *exec.ExitError
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		job.Status = "timed-out"
	case err != nil:
		job.Status = "failed"
		if errors.As(err, &exitErr) {
			code := exitErr.ExitCode()
			job.ExitCode = &code
		}
	default:
		job.Status = "succeeded"
		code := 0
		job.ExitCode = &code
	}
	return job
}

func logAnsibleJob(job ansibleJob) {
	duration := job.FinishedAt.Sub(*job.StartedAt)
	if job.ExitCode != nil {
		log.Printf("Ansible job %s hook=%q target=%q status=%s exit_code=%d duration=%s", job.ID, job.Hook, job.Target, job.Status, *job.ExitCode, duration)
	} else {
		log.Printf("Ansible job %s hook=%q target=%q status=%s duration=%s", job.ID, job.Hook, job.Target, job.Status, duration)
	}
}

func ansibleStatusRoute() string {
	return makeBaseURL(hooksURLPrefix) + "/_ansible/jobs"
}

func writeAnsibleJob(w http.ResponseWriter, code int, job ansibleJob) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(job)
}

func requireAnsibleToken(w http.ResponseWriter, r *http.Request, secretEnv string) bool {
	if validAnsibleToken(r, secretEnv) {
		return true
	}
	w.Header().Set("WWW-Authenticate", "Bearer")
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, "Valid Ansible target credentials required.", http.StatusUnauthorized)
	return false
}

func ansibleJobStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	ansibleJobs.mu.Lock()
	ansibleJobs.prune(time.Now())
	job, err := ansibleJobs.lookupJob(mux.Vars(r)["ansibleJobID"])
	ansibleJobs.mu.Unlock()
	if err != nil {
		http.Error(w, "Ansible job status is unavailable.", http.StatusServiceUnavailable)
		return
	}
	if job.ID == "" {
		http.NotFound(w, r)
		return
	}
	if requireAnsibleToken(w, r, job.secretEnv) {
		writeAnsibleJob(w, http.StatusOK, job)
	}
}
