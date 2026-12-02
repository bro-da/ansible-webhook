package hook

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadAnsibleJobConfiguration(t *testing.T) {
	t.Setenv("WEBHOOK_CONFIG_DEFAULT_TOKEN", "default-test-token")
	t.Setenv("WEBHOOK_CONFIG_PROD_TOKEN", "production-test-token")
	t.Setenv("WEBHOOK_CONFIG_MISSING_TOKEN", "")
	const config = `
- id: deploy
  ansible-inventory: inventory.ini
  ansible-jobs:
    secret-env: WEBHOOK_CONFIG_DEFAULT_TOKEN
    playbooks:
      deploy: deploy.yml
    targets:
      staging:
        limit: staging_hosts
      production:
        limit: production_hosts
        queue: deployments
        secret-env: WEBHOOK_CONFIG_PROD_TOKEN
`
	path := filepath.Join(t.TempDir(), "hooks.yaml")
	writeConfig := func(content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}

	writeConfig(config)
	var hooks Hooks
	if err := hooks.LoadFromFile(path, false); err != nil {
		t.Fatal(err)
	}
	if len(hooks) != 1 || hooks[0].AnsibleJobs == nil {
		t.Fatalf("expected one Ansible job hook, got %+v", hooks)
	}
	jobs := hooks[0].AnsibleJobs
	if jobs.RunTimeout != 30*time.Minute {
		t.Errorf("default timeout = %s, want 30m", jobs.RunTimeout)
	}
	if got := jobs.Targets["staging"]; got.Queue != "staging_hosts" || got.SecretEnv != "WEBHOOK_CONFIG_DEFAULT_TOKEN" {
		t.Errorf("staging target inherited incorrect defaults: %+v", got)
	}
	if got := jobs.Targets["production"]; got.Queue != "deployments" || got.SecretEnv != "WEBHOOK_CONFIG_PROD_TOKEN" {
		t.Errorf("production target did not keep its overrides: %+v", got)
	}

	for _, tt := range []struct {
		name    string
		content string
		wantErr string
	}{
		{"conflicting execution modes", config + "  execute-command: deploy.sh\n", "cannot use execute-command"},
		{"fixed playbook and aliases", config + "  execute-playbook: deploy.yml\n", "either execute-playbook or a playbooks map"},
		{"missing target token", strings.Replace(config, "WEBHOOK_CONFIG_PROD_TOKEN", "WEBHOOK_CONFIG_MISSING_TOKEN", 1), "nonempty token"},
		{"invalid timeout", strings.Replace(config, "  ansible-jobs:\n", "  ansible-jobs:\n    timeout: 0s\n", 1), "positive duration"},
		{"unsafe environment name", config + "  pass-environment-to-command:\n    - source: payload\n      name: path\n      envname: PATH\n", "must start with HOOK_"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			writeConfig(tt.content)
			if err := hooks.LoadFromFile(path, false); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("LoadFromFile returned %v, want error containing %q", err, tt.wantErr)
			}
			if len(hooks) != 1 || hooks[0].AnsibleJobs != jobs {
				t.Fatal("invalid configuration replaced the previously loaded hooks")
			}
		})
	}
}
