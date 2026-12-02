package hook

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

type AnsibleJobs struct {
	Playbooks  map[string]string        `json:"playbooks,omitempty"`
	Targets    map[string]AnsibleTarget `json:"targets"`
	SecretEnv  string                   `json:"secret-env,omitempty"`
	Timeout    string                   `json:"timeout,omitempty"`
	GitHub     *GitHubDelivery          `json:"github,omitempty"`
	Request    *AnsibleRequest          `json:"request,omitempty"`
	RunTimeout time.Duration            `json:"-"`
}

type AnsibleTarget struct {
	Limit     string   `json:"limit"`
	Queue     string   `json:"queue,omitempty"`
	SecretEnv string   `json:"secret-env,omitempty"`
	Playbooks []string `json:"playbooks,omitempty"`
	Inventory string   `json:"inventory,omitempty"`
}

type GitHubDelivery struct {
	SecretEnv  string `json:"secret-env"`
	Repository string `json:"repository"`
	Ref        string `json:"ref"`
	Target     string `json:"target"`
	Playbook   string `json:"playbook,omitempty"`
}

func (t AnsibleTarget) AllowsPlaybook(alias string) bool {
	return t.Playbooks == nil || slices.Contains(t.Playbooks, alias)
}

func (h *Hook) RunsAnsible() bool {
	return h.ExecutePlaybook != "" || h.AnsibleJobs != nil
}

var ansibleAlias = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

func (h *Hook) validateAnsible() error {
	if !h.RunsAnsible() {
		if h.AnsibleInventory != "" {
			return fmt.Errorf("ansible-inventory requires execute-playbook or ansible-jobs")
		}
		return nil
	}
	if h.ExecuteCommand != "" || len(h.PassArgumentsToCommand) != 0 {
		return fmt.Errorf("Ansible hooks cannot use execute-command or pass-arguments-to-command")
	}
	jobs := h.AnsibleJobs
	if jobs == nil {
		return nil
	}
	if (h.ExecutePlaybook != "") == (len(jobs.Playbooks) != 0) {
		return fmt.Errorf("ansible-jobs requires either execute-playbook or a playbooks map")
	}
	for name, path := range jobs.Playbooks {
		if !ansibleAlias.MatchString(name) || strings.TrimSpace(path) == "" {
			return fmt.Errorf("invalid Ansible playbook alias or path for %q", name)
		}
	}
	if len(jobs.Targets) == 0 {
		return fmt.Errorf("ansible-jobs requires at least one target")
	}
	type tokenScope struct {
		target string
		scoped bool
	}
	tokens := make(map[string]tokenScope, len(jobs.Targets))
	for name, target := range jobs.Targets {
		if !ansibleAlias.MatchString(name) || strings.TrimSpace(target.Limit) == "" {
			return fmt.Errorf("invalid Ansible target alias or limit for %q", name)
		}
		if target.Queue == "" {
			target.Queue = target.Limit
		} else if !ansibleAlias.MatchString(target.Queue) {
			return fmt.Errorf("invalid Ansible queue name for target %q", name)
		}
		if target.SecretEnv == "" {
			target.SecretEnv = jobs.SecretEnv
		}
		secret := os.Getenv(target.SecretEnv)
		if secret == "" || strings.ContainsAny(secret, " \t\r\n") {
			return fmt.Errorf("Ansible target %q requires a secret-env variable containing a nonempty token", name)
		}
		if target.Playbooks != nil && len(target.Playbooks) == 0 {
			return fmt.Errorf("Ansible target %q has an empty playbook allowlist", name)
		}
		if previous, exists := tokens[secret]; exists && (previous.scoped || target.Playbooks != nil) {
			return fmt.Errorf("Ansible targets %q and %q must use distinct tokens when playbook scopes are configured", name, previous.target)
		}
		tokens[secret] = tokenScope{name, target.Playbooks != nil}
		for _, alias := range target.Playbooks {
			if jobs.Playbooks[alias] == "" {
				return fmt.Errorf("Ansible target %q names an unknown playbook %q", name, alias)
			}
		}
		jobs.Targets[name] = target
	}
	if github := jobs.GitHub; github != nil {
		signingSecret := os.Getenv(github.SecretEnv)
		if signingSecret == "" {
			return fmt.Errorf("ansible-jobs github requires a populated signing secret-env")
		}
		for _, target := range jobs.Targets {
			if os.Getenv(target.SecretEnv) == signingSecret {
				return fmt.Errorf("GitHub signing secret must differ from the target bearer tokens")
			}
		}
		owner, repo, ok := strings.Cut(github.Repository, "/")
		if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") ||
			!strings.HasPrefix(github.Ref, "refs/heads/") || github.Ref == "refs/heads/" {
			return fmt.Errorf("ansible-jobs github requires an exact owner/repository and branch ref")
		}
		target, ok := jobs.Targets[github.Target]
		if !ok || !target.AllowsPlaybook(github.Playbook) ||
			(h.ExecutePlaybook != "" && github.Playbook != "") ||
			(h.ExecutePlaybook == "" && jobs.Playbooks[github.Playbook] == "") {
			return fmt.Errorf("ansible-jobs github must select a configured target and authorized playbook")
		}
	}
	jobs.RunTimeout = 30 * time.Minute
	if jobs.Timeout != "" {
		timeout, err := time.ParseDuration(jobs.Timeout)
		if err != nil || timeout <= 0 {
			return fmt.Errorf("ansible-jobs timeout must be a positive duration")
		}
		jobs.RunTimeout = timeout
	}
	if jobs.Request != nil {
		if err := h.validateAnsibleRequest(); err != nil {
			return err
		}
	}
	for _, args := range [][]Argument{h.PassEnvironmentToCommand, h.PassFileToCommand} {
		for _, arg := range args {
			if arg.EnvName != "" && !strings.HasPrefix(arg.EnvName, EnvNamespace) {
				return fmt.Errorf("ansible-jobs request environment variable names must start with %s", EnvNamespace)
			}
		}
	}
	return nil
}
