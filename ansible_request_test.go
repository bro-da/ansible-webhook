package main

import (
	"context"
	"encoding/json"
	"errors"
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

func TestAnsibleRequestAPI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell for the test executable")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("REQUEST_STAGING_TOKEN", "staging-token")
	t.Setenv("REQUEST_PRODUCTION_TOKEN", "production-token")
	const runner = `#!/bin/sh
test "$#" -eq 7 || exit 11
test "$1" = "--inventory=staging.ini" || exit 12
test "$2" = "--limit=staging" || exit 13
test "$3" = "--check" || exit 14
test "$4" = "--tags=deploy" || exit 15
test "$5" = "--forks=2" || exit 16
test "$6" = "--" && test "$7" = "deploy.yml" || exit 17
test -z "$REQUEST_STAGING_TOKEN$REQUEST_PRODUCTION_TOKEN" || exit 18
printf '%s' "$HOOK_INPUTS_FILE" > input-file
cat "$HOOK_INPUTS_FILE" > inputs.json
`
	if err := os.WriteFile(filepath.Join(dir, "ansible-playbook"), []byte(runner), 0755); err != nil {
		t.Fatal(err)
	}
	const config = `
- id: automation
  ansible-inventory: inventory.ini
  ansible-jobs:
    playbooks:
      deploy: deploy.yml
    targets:
      staging:
        limit: staging
        inventory: staging.ini
        secret-env: REQUEST_STAGING_TOKEN
      production:
        limit: production
        secret-env: REQUEST_PRODUCTION_TOKEN
    request:
      playbooks:
        deploy:
          path-inputs: [service]
          inputs:
            service: {type: string, pattern: '^[a-z]+$'}
            revision: {type: string, required: true}
            replicas: {type: integer}
            restart: {type: boolean}
          profiles:
            preview:
              targets: [staging]
              timeout: 5s
              options: {check: true, tags: [deploy], forks: 2}
            release:
              targets: [production]
`
	filename := filepath.Join(dir, "hooks.yml")
	badConfig := strings.Replace(config, "check: true", "chek: true", 1)
	if err := os.WriteFile(filename, []byte(badConfig), 0600); err != nil {
		t.Fatal(err)
	}
	var hooks hook.Hooks
	if err := hooks.LoadFromFile(filename, false); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("expected a misspelled execution option to fail configuration validation, got %v", err)
	}
	if err := os.WriteFile(filename, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	if err := hooks.LoadFromFile(filename, false); err != nil {
		t.Fatal(err)
	}
	h := &hooks[0]
	h.CommandWorkingDirectory = dir
	router := mux.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestHookKey{}, hooks.Match(hookID(r)))))
		})
	})
	registerAnsibleRequestRoutes(router)
	router.HandleFunc(ansibleStatusRoute()+"/{ansibleJobID:[a-f0-9]{32}}", ansibleJobStatus)
	router.HandleFunc(makeRoutePattern(hooksURLPrefix), hookHandler)

	call := func(method, uri, profile, body string, extra map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, uri, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer staging-token")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Ansible-Playbook", "deploy")
		r.Header.Set("X-Ansible-Target", "staging")
		r.Header.Set("X-Ansible-Profile", profile)
		for name, value := range extra {
			r.Header.Add(name, value)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}
	base := makeBaseURL(hooksURLPrefix)
	path := base + "/_ansible/run/automation/billing"
	body := `{"revision":"v2","replicas":3,"restart":true}`
	for _, tt := range []struct {
		name    string
		path    string
		profile string
		body    string
		headers map[string]string
		status  int
	}{
		{"unknown profile", path, "missing", body, nil, http.StatusBadRequest},
		{"profile outside target scope", path, "release", body, nil, http.StatusForbidden},
		{"duplicate profile", path, "preview", body, map[string]string{"x-ansible-profile": "release"}, http.StatusBadRequest},
		{"unapproved Ansible header", path, "preview", body, map[string]string{"X-Ansible-Limit": "all"}, http.StatusBadRequest},
		{"query parameters", path + "?limit=all", "preview", body, nil, http.StatusBadRequest},
		{"missing input", path, "preview", `{"replicas":3}`, nil, http.StatusBadRequest},
		{"wrong type", path, "preview", `{"revision":"v2","replicas":"3"}`, nil, http.StatusBadRequest},
		{"duplicate JSON member", path, "preview", `{"revision":"v2","revision":"v3"}`, nil, http.StatusBadRequest},
		{"undeclared connection variable", path, "preview", `{"revision":"v2","ansible_host":"example.com"}`, nil, http.StatusBadRequest},
		{"path overridden by body", path, "preview", `{"revision":"v2","service":"shipping"}`, nil, http.StatusBadRequest},
		{"invalid path pattern", base + "/_ansible/run/automation/BILLING", "preview", body, nil, http.StatusBadRequest},
		{"encoded path separator", path + "%2Fshipping", "preview", body, nil, http.StatusBadRequest},
		{"legacy route does not bypass schema", base + "/automation", "preview", body, nil, http.StatusNotFound},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := call(http.MethodPost, tt.path, tt.profile, tt.body, tt.headers)
			if got.Code != tt.status {
				t.Errorf("status = %d, want %d: %s", got.Code, tt.status, got.Body)
			}
		})
	}

	accepted := call(http.MethodPost, path, "preview", body, nil)
	if accepted.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", accepted.Code, accepted.Body)
	}
	location := accepted.Header().Get("Location")
	deadline := time.Now().Add(6 * time.Second)
	for {
		status := call(http.MethodGet, location, "", "", nil)
		var job ansibleJob
		if err := json.Unmarshal(status.Body.Bytes(), &job); status.Code != http.StatusOK || err != nil {
			t.Fatalf("status lookup failed: %d: %s", status.Code, status.Body)
		}
		if job.FinishedAt != nil {
			if job.Status != "succeeded" || job.Profile != "preview" {
				t.Fatalf("unexpected job result: %s", status.Body)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("job did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	inputs, err := os.ReadFile(filepath.Join(dir, "inputs.json"))
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"replicas":3,"restart":true,"revision":"v2","service":"billing"}`; string(inputs) != want {
		t.Errorf("playbook inputs = %s, want %s", inputs, want)
	}
	temp, err := os.ReadFile(filepath.Join(dir, "input-file"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(string(temp)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("temporary JSON input file was not removed: %v", err)
	}
}
