package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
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

func ansibleProcessEnvironment(env []string, config *hook.AnsibleJobs) []string {
	secrets := make(map[string]bool, len(config.Targets))
	for _, target := range config.Targets {
		secrets[target.SecretEnv] = true
	}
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
	mu     sync.Mutex
	jobs   map[string]*ansibleJob
	queues map[string][]ansibleWork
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

func (q *ansibleJobQueue) submit(h *hook.Hook, r *hook.Request, selection ansibleSelection) (ansibleJob, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return ansibleJob{}, err
	}
	job := ansibleJob{
		ID: hex.EncodeToString(random[:]), Hook: h.ID, Playbook: selection.playbookAlias,
		Target: selection.targetAlias, Status: "queued", QueuedAt: time.Now().UTC(),
		secretEnv: selection.target.SecretEnv,
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	oldest := q.prune(job.QueuedAt)
	if len(q.jobs) >= ansibleJobLimit {
		if oldest == nil {
			return ansibleJob{}, errAnsibleQueueFull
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
	return job, nil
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
		q.mu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), work.hook.AnsibleJobs.RunTimeout)
		h := *work.hook
		h.ExecutePlaybook = work.selection.playbook
		_, err := runHook(ctx, &h, work.request, work.selection.target.Limit)
		timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
		cancel()
		status := "succeeded"
		var exitCode *int
		var exitErr *exec.ExitError
		switch {
		case timedOut:
			status = "timed-out"
		case err != nil:
			status = "failed"
			if errors.As(err, &exitErr) {
				code := exitErr.ExitCode()
				exitCode = &code
			}
		default:
			code := 0
			exitCode = &code
		}
		finished := time.Now().UTC()
		q.mu.Lock()
		work.job.Status, work.job.FinishedAt, work.job.ExitCode = status, &finished, exitCode
		q.mu.Unlock()
		if exitCode != nil {
			log.Printf("Ansible job %s hook=%q target=%q status=%s exit_code=%d duration=%s", work.job.ID, h.ID, work.selection.targetAlias, status, *exitCode, finished.Sub(started))
		} else {
			log.Printf("Ansible job %s hook=%q target=%q status=%s duration=%s", work.job.ID, h.ID, work.selection.targetAlias, status, finished.Sub(started))
		}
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
	var job ansibleJob
	if stored := ansibleJobs.jobs[mux.Vars(r)["ansibleJobID"]]; stored != nil {
		job = *stored
	}
	ansibleJobs.mu.Unlock()
	if job.ID == "" {
		http.NotFound(w, r)
		return
	}
	if requireAnsibleToken(w, r, job.secretEnv) {
		writeAnsibleJob(w, http.StatusOK, job)
	}
}
