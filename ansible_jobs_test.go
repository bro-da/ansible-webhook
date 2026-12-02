package main

import (
	"context"
	"encoding/json"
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
  "quick playbook.yml") printf '%s\n' "private playbook output" ;;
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
    targets:
      staging:
        limit: staging
        secret-env: WEBHOOK_TEST_STAGING_TOKEN
      production:
        limit: production
        secret-env: WEBHOOK_TEST_PRODUCTION_TOKEN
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
	call := func(method, path, token string, headers map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader("{}"))
		req = req.WithContext(context.WithValue(req.Context(), requestHookKey{}, h))
		req.Header.Set("Content-Type", "application/json")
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
	for _, tt := range []struct {
		query string
		token string
		want  int
	}{
		{"?playbook=quick&target=staging", "", http.StatusUnauthorized},
		{"?playbook=quick&target=production", staging, http.StatusUnauthorized},
		{"?playbook=../unlisted.yml&target=staging", staging, http.StatusBadRequest},
		{"?playbook=quick&target=unknown", staging, http.StatusBadRequest},
		{"?playbook=quick&target=staging&target=production", staging, http.StatusBadRequest},
	} {
		if got := call(http.MethodPost, base+tt.query, tt.token, nil); got.Code != tt.want {
			t.Errorf("%s returned %d, want %d", tt.query, got.Code, tt.want)
		}
	}

	decode := func(rec *httptest.ResponseRecorder, want int) ansibleJob {
		t.Helper()
		if rec.Code != want || strings.Contains(rec.Body.String(), "private playbook output") {
			t.Fatalf("response %d: %s", rec.Code, rec.Body.String())
		}
		var job ansibleJob
		if err := json.Unmarshal(rec.Body.Bytes(), &job); err != nil {
			t.Fatal(err)
		}
		return job
	}
	slow := call(http.MethodPost, base+"?playbook=slow&target=staging", staging, nil)
	if job := decode(slow, http.StatusAccepted); job.Status != "queued" {
		t.Fatalf("unexpected job: %+v", job)
	}
	quick := call(http.MethodPost, base, staging, map[string]string{"X-Ansible-Playbook": "quick", "X-Ansible-Target": "staging"})
	decode(quick, http.StatusAccepted)
	slowURL, quickURL := slow.Header().Get("Location"), quick.Header().Get("Location")
	if denied := call(http.MethodGet, quickURL, production, nil); denied.Code != http.StatusUnauthorized {
		t.Fatalf("unrelated target credential returned %d", denied.Code)
	}

	waitForJob := func(path, state string) ansibleJob {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			job := decode(call(http.MethodGet, path, staging, nil), http.StatusOK)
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
}
