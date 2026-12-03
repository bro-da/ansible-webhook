package hook

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestHookConfigurationIncludes(t *testing.T) {
	t.Setenv("CONFIG_TEST_TOKEN", "example-token")
	dir := t.TempDir()
	root := writeConfigFixture(t, dir, "hooks.yml", `
include: hooks/deploy.yml
hooks:
  - id: verify
    execute-playbook: verify.yml
    response-message: true
`)
	deploy := writeConfigFixture(t, dir, "hooks/deploy.yml", `
include: extras.json
hooks:
  - include:
      - ../settings/base.yml
      - ../settings/staging.json
    id: deploy
    ansible-jobs:
      targets:
        staging:
          playbooks: [deploy]
    trigger-rule:
      match:
        type: value
        value: push
        parameter: {source: header, name: X-Event}
`)
	extras := writeConfigFixture(t, dir, "hooks/extras.json", `[{"id":"extra","execute-playbook":"extra.yml"}]`)
	base := writeConfigFixture(t, dir, "settings/base.yml", `
include: shared.yml
ansible-jobs:
  timeout: 10m
  playbooks:
    deploy: deploy.yml
  targets:
    staging:
      secret-env: CONFIG_TEST_TOKEN
      limit: staging
trigger-rule:
  and:
    - match:
        type: value
        value: original
        parameter: {source: header, name: X-Event}
`)
	shared := writeConfigFixture(t, dir, "settings/shared.yml", `
http-methods: [POST]
ansible-inventory: inventory.ini
response-message: '{{ getenv "CONFIG_TEST_TOKEN" }}'
`)
	staging := writeConfigFixture(t, dir, "settings/staging.json", `{"ansible-jobs":{"targets":{"staging":{"inventory":"staging.ini"}}}}`)

	var hooks Hooks
	paths, err := hooks.LoadFromFileWithIncludes(root, true)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, h := range hooks {
		ids = append(ids, h.ID)
	}
	if want := []string{"extra", "deploy", "verify"}; !slices.Equal(ids, want) {
		t.Fatalf("hooks = %v, want %v", ids, want)
	}
	if got := hooks.Match("verify").ResponseMessage; got != "true" {
		t.Errorf("existing YAML scalar coercion returned %q, want true", got)
	}
	for _, path := range []string{root, deploy, extras, base, shared, staging} {
		if !slices.Contains(paths, path) {
			t.Errorf("configuration paths did not include %q", path)
		}
	}
	h := hooks.Match("deploy")
	if h.AnsibleInventory != "inventory.ini" || h.ResponseMessage != "example-token" ||
		!slices.Equal(h.HTTPMethods, []string{"POST"}) || h.AnsibleJobs.Timeout != "10m" {
		t.Errorf("shared settings were not applied: %+v", h)
	}
	target := h.AnsibleJobs.Targets["staging"]
	if target.Limit != "staging" || target.Inventory != "staging.ini" || target.SecretEnv != "CONFIG_TEST_TOKEN" ||
		!slices.Equal(target.Playbooks, []string{"deploy"}) {
		t.Errorf("target settings did not merge: %+v", target)
	}
	if h.TriggerRule.And != nil || h.TriggerRule.Match == nil || h.TriggerRule.Match.Value != "push" {
		t.Errorf("trigger-rule should be replaced as a whole: %+v", h.TriggerRule)
	}
}

func TestHookConfigurationIncludeErrorsKeepPreviousHooks(t *testing.T) {
	dir := t.TempDir()
	for _, tt := range []struct {
		name, config, want string
	}{
		{"nested cycle", "include: alternate.yml", "include cycle"},
		{"missing include", "include: missing.yml", "missing.yml"},
		{"invalid fragment", "- id: deploy\n  include: alternate.yml", "hook settings mapping"},
		{"malformed include", "include: {path: alternate.yml}", "path or a list of paths"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			writeConfigFixture(t, dir, "alternate.yml", "include: hooks.yml\nhooks: []")
			root := writeConfigFixture(t, dir, "hooks.yml", tt.config)
			hooks := Hooks{{ID: "previous"}}
			paths, err := hooks.LoadFromFileWithIncludes(root, false)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("LoadFromFileWithIncludes returned %v, want %q", err, tt.want)
			}
			if len(hooks) != 1 || hooks[0].ID != "previous" || !slices.Contains(paths, root) {
				t.Fatalf("unexpected configuration after failed reload: %+v, %v", hooks, paths)
			}
			if tt.name == "missing include" && !slices.Contains(paths, filepath.Join(dir, "missing.yml")) {
				t.Error("missing path was not reported for the watcher")
			}
		})
	}
}

func writeConfigFixture(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}
