package hook

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"
)

type AnsibleJobs struct {
	Playbooks  map[string]string        `json:"playbooks,omitempty"`
	Targets    map[string]AnsibleTarget `json:"targets"`
	SecretEnv  string                   `json:"secret-env,omitempty"`
	Timeout    string                   `json:"timeout,omitempty"`
	RunTimeout time.Duration            `json:"-"`
}

type AnsibleTarget struct {
	Limit     string `json:"limit"`
	Queue     string `json:"queue,omitempty"`
	SecretEnv string `json:"secret-env,omitempty"`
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
		if secret := os.Getenv(target.SecretEnv); secret == "" || strings.ContainsAny(secret, " \t\r\n") {
			return fmt.Errorf("Ansible target %q requires a secret-env variable containing a nonempty token", name)
		}
		jobs.Targets[name] = target
	}
	jobs.RunTimeout = 30 * time.Minute
	if jobs.Timeout != "" {
		timeout, err := time.ParseDuration(jobs.Timeout)
		if err != nil || timeout <= 0 {
			return fmt.Errorf("ansible-jobs timeout must be a positive duration")
		}
		jobs.RunTimeout = timeout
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
