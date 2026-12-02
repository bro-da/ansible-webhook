package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/adnanh/webhook/internal/hook"
	"github.com/gorilla/mux"
)

func TestManagedAnsibleJobs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell for the test executable")
	}

	dir := t.TempDir()
	logs := &buffer{}
	previousLogOutput := log.Writer()
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(previousLogOutput) })
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("WEBHOOK_TEST_STAGING_TOKEN", "staging-token")
	t.Setenv("WEBHOOK_TEST_PRODUCTION_TOKEN", "production-token")
	const executable = `#!/bin/sh
test -z "$WEBHOOK_TEST_STAGING_TOKEN$WEBHOOK_TEST_PRODUCTION_TOKEN" || exit 22
test "$1" = "--inventory=local inventory.ini" || exit 23
test "$2" = "--limit=staging" || exit 24
test "$3" = "--" || exit 25
case "$4" in
  "slow playbook.yml")
    sleep 10
    ;;
  "quick playbook.yml")
    test "$HOOK_REVISION" = "private revision" || exit 27
    case "$HOOK_HEADERS" in *Authorization*|*staging-token*) exit 28 ;; esac
    case "$HOOK_HEADERS" in *X-Approval*) ;; *) exit 29 ;; esac
    printf '%s\n' "private playbook output"
    ;;
  "failure playbook.yml")
    printf '%s\n' "private failure output" >&2
    exit 42
    ;;
  *) exit 26 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "ansible-playbook"), []byte(executable), 0755); err != nil {
		t.Fatal(err)
	}
	const config = `
- id: managed-ansible-test
  ansible-inventory: local inventory.ini
  ansible-jobs:
    timeout: 700ms
    playbooks:
      slow: slow playbook.yml
      quick: quick playbook.yml
      failure: failure playbook.yml
      release: release playbook.yml
    targets:
      staging:
        limit: staging
        secret-env: WEBHOOK_TEST_STAGING_TOKEN
        playbooks: [slow, quick, failure]
      production:
        limit: production
        secret-env: WEBHOOK_TEST_PRODUCTION_TOKEN
        playbooks: [release]
  trigger-rule:
    match:
      type: value
      value: approved
      parameter:
        source: header
        name: X-Approval
  pass-environment-to-command:
    - source: payload
      name: revision
      envname: HOOK_REVISION
    - source: entire-headers
      envname: HOOK_HEADERS
`
	path := filepath.Join(dir, "hooks.yaml")
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	var hooks hook.Hooks
	if err := hooks.LoadFromFile(path, false); err != nil {
		t.Fatal(err)
	}
	h := &hooks[0]
	h.CommandWorkingDirectory = dir
	router := mux.NewRouter()
	router.HandleFunc(ansibleStatusRoute()+"/{ansibleJobID:[a-f0-9]{32}}", ansibleJobStatus)
	router.HandleFunc(makeRoutePattern(hooksURLPrefix), hookHandler)
	call := func(method, path, token, body string, headers map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), requestHookKey{}, h))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Approval", "approved")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		for name, value := range headers {
			req.Header.Set(name, value)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	base := makeBaseURL(hooksURLPrefix) + "/" + h.ID
	const staging = "staging-token"
	const production = "production-token"
	const payload = `{"revision":"private revision"}`
	for _, tt := range []struct {
		query string
		token string
		want  int
	}{
		{"?playbook=quick&target=staging", "", http.StatusUnauthorized},
		{"?playbook=quick&target=production", staging, http.StatusUnauthorized},
		{"?playbook=release&target=staging", staging, http.StatusForbidden},
		{"?playbook=quick&target=production", production, http.StatusForbidden},
		{"?playbook=../unlisted.yml&target=staging", staging, http.StatusBadRequest},
		{"?playbook=quick&target=unknown", staging, http.StatusBadRequest},
		{"?playbook=quick&target=staging&target=production", staging, http.StatusBadRequest},
	} {
		if got := call(http.MethodPost, base+tt.query, tt.token, payload, nil); got.Code != tt.want {
			t.Errorf("%s returned %d, want %d", tt.query, got.Code, tt.want)
		}
	}
	quickPath := base + "?playbook=quick&target=staging"
	if got := call(http.MethodPost, quickPath, staging, payload, map[string]string{"X-Ansible-Target": "staging"}); got.Code != http.StatusBadRequest {
		t.Errorf("target supplied in both header and query returned %d, want 400", got.Code)
	}
	if got := call(http.MethodPost, quickPath, staging, payload, map[string]string{"X-Approval": "denied"}); got.Code != http.StatusForbidden {
		t.Errorf("rejected trigger rule returned %d, want 403", got.Code)
	}
	if got := call(http.MethodPost, quickPath, staging, strings.Repeat("x", ansibleBodyLimit+1), nil); got.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized request returned %d, want 413", got.Code)
	}
	if got := call(http.MethodGet, quickPath, staging, "", nil); got.Code != http.StatusMethodNotAllowed || got.Header().Get("Allow") != http.MethodPost {
		t.Errorf("GET to submission endpoint returned %d with Allow %q", got.Code, got.Header().Get("Allow"))
	}

	decode := func(rec *httptest.ResponseRecorder, want int) ansibleJob {
		t.Helper()
		if rec.Code != want {
			t.Fatalf("response %d: %s", rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("job response Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
		}
		for _, private := range []string{"private playbook output", "private failure output", "private revision", staging} {
			if strings.Contains(rec.Body.String(), private) {
				t.Errorf("job response exposed %q", private)
			}
		}
		var job ansibleJob
		if err := json.Unmarshal(rec.Body.Bytes(), &job); err != nil {
			t.Fatal(err)
		}
		return job
	}
	slow := call(http.MethodPost, base+"?playbook=slow&target=staging", staging, payload, nil)
	if job := decode(slow, http.StatusAccepted); job.Status != "queued" {
		t.Fatalf("unexpected job: %+v", job)
	}
	quick := call(http.MethodPost, base, staging, payload, map[string]string{"X-Ansible-Playbook": "quick", "X-Ansible-Target": "staging"})
	decode(quick, http.StatusAccepted)
	failure := call(http.MethodPost, base+"?playbook=failure&target=staging", staging, payload, nil)
	decode(failure, http.StatusAccepted)
	slowURL, quickURL := slow.Header().Get("Location"), quick.Header().Get("Location")
	if denied := call(http.MethodGet, quickURL, production, "", nil); denied.Code != http.StatusUnauthorized || denied.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Fatalf("unrelated target credential returned %d", denied.Code)
	}
	if got := call(http.MethodPost, quickURL, staging, payload, nil); got.Code != http.StatusMethodNotAllowed || got.Header().Get("Allow") != http.MethodGet {
		t.Errorf("POST to job status returned %d with Allow %q", got.Code, got.Header().Get("Allow"))
	}
	if got := call(http.MethodGet, ansibleStatusRoute()+"/"+strings.Repeat("0", 32), staging, "", nil); got.Code != http.StatusNotFound {
		t.Errorf("unknown job returned %d, want 404", got.Code)
	}

	waitForJob := func(path, state string) ansibleJob {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			job := decode(call(http.MethodGet, path, staging, "", nil), http.StatusOK)
			if job.FinishedAt != nil {
				if job.Status != state {
					t.Fatalf("job %s ended in %s, want %s", job.ID, job.Status, state)
				}
				return job
			}
			if time.Now().After(deadline) {
				t.Fatalf("job at %s did not finish", path)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	timedOut := waitForJob(slowURL, "timed-out")
	succeeded := waitForJob(quickURL, "succeeded")
	if succeeded.StartedAt == nil || succeeded.StartedAt.Before(*timedOut.FinishedAt) {
		t.Fatal("the second playbook started before the first finished")
	}
	if succeeded.ExitCode == nil || *succeeded.ExitCode != 0 {
		t.Fatal("the successful playbook did not report exit code 0")
	}
	failed := waitForJob(failure.Header().Get("Location"), "failed")
	if failed.ExitCode == nil || *failed.ExitCode != 42 {
		t.Fatalf("failed playbook did not report exit code 42: %+v", failed)
	}
	if failed.StartedAt == nil || failed.StartedAt.Before(*succeeded.FinishedAt) {
		t.Fatal("the third job started before the second finished")
	}
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logs.String(), "status=failed exit_code=42") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	output := logs.String()
	if !strings.Contains(output, "status=failed exit_code=42") {
		t.Fatal("failed job did not log its exit code")
	}
	for _, private := range []string{"private revision", "private playbook output", "private failure output", staging, production} {
		if strings.Contains(output, private) {
			t.Errorf("job logs exposed %q", private)
		}
	}
}

func TestAnsibleJobQueueCapacityAndRetention(t *testing.T) {
	const queueName = "staging"
	q := ansibleJobQueue{
		jobs: make(map[string]*ansibleJob),
		// Mark the queue active so submission is testable without starting a worker.
		queues: map[string][]ansibleWork{queueName: nil},
	}
	for i := 0; i < ansibleJobLimit; i++ {
		id := fmt.Sprintf("job-%d", i)
		q.jobs[id] = &ansibleJob{ID: id, Status: "queued"}
	}
	h := &hook.Hook{ID: "deploy"}
	r := &hook.Request{}
	selection := ansibleSelection{target: hook.AnsibleTarget{Queue: queueName}}
	if _, _, err := q.submit(h, r, selection, nil); !errors.Is(err, errAnsibleQueueFull) {
		t.Fatalf("full queue error = %v, want %v", err, errAnsibleQueueFull)
	}

	now := time.Now()
	oldest := now.Add(-10 * time.Minute)
	recent := now.Add(-time.Minute)
	q.jobs["job-0"] = &ansibleJob{ID: "job-0", Status: "succeeded", FinishedAt: &oldest}
	q.jobs["job-1"] = &ansibleJob{ID: "job-1", Status: "succeeded", FinishedAt: &recent}
	submitted, _, err := q.submit(h, r, selection, nil)
	if err != nil {
		t.Fatal(err)
	}
	if q.jobs["job-0"] != nil || q.jobs["job-1"] == nil || q.jobs[submitted.ID] == nil || len(q.jobs) != ansibleJobLimit {
		t.Fatal("submission at capacity did not evict only the oldest completed job")
	}
	if queued := q.queues[queueName]; len(queued) != 1 || queued[0].job.ID != submitted.ID {
		t.Fatal("the accepted job was not added to the existing queue")
	}

	q.prune(recent.Add(ansibleJobTTL))
	if q.jobs["job-1"] != nil || q.jobs[submitted.ID] == nil {
		t.Fatal("retention did not expire the completed job and preserve the pending job")
	}
}

func TestFixedAnsiblePlaybookSelection(t *testing.T) {
	target := hook.AnsibleTarget{Limit: "staging_hosts", Queue: "staging"}
	h := &hook.Hook{
		ExecutePlaybook: "fixed.yml",
		AnsibleJobs:     &hook.AnsibleJobs{Targets: map[string]hook.AnsibleTarget{"staging": target}},
	}

	for _, tt := range []struct {
		name           string
		query          string
		playbookHeader string
		wantOK         bool
	}{
		{name: "configured target only", query: "?target=staging", wantOK: true},
		{name: "missing target"},
		{name: "playbook query override", query: "?target=staging&playbook=other"},
		{name: "playbook header override", query: "?target=staging", playbookHeader: "other"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/hooks/deploy"+tt.query, nil)
			if tt.playbookHeader != "" {
				r.Header.Set("X-Ansible-Playbook", tt.playbookHeader)
			}
			selection, ok := selectAnsibleRun(h, r)
			if ok != tt.wantOK {
				t.Fatalf("selectAnsibleRun returned ok=%t, want %t", ok, tt.wantOK)
			}
			if ok && (selection.playbook != "fixed.yml" || selection.playbookAlias != "" || selection.target.Limit != target.Limit || selection.target.Queue != target.Queue) {
				t.Errorf("unexpected selection for fixed playbook: %+v", selection)
			}
		})
	}
}
