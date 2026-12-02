package hook

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"time"
)

type AnsibleRequest struct {
	Playbooks map[string]AnsiblePlaybookRequest `json:"playbooks"`
}

func (r *AnsibleRequest) UnmarshalJSON(data []byte) error {
	type request AnsibleRequest
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode((*request)(r))
}

type AnsiblePlaybookRequest struct {
	Inputs     map[string]AnsibleInput   `json:"inputs,omitempty"`
	PathInputs []string                  `json:"path-inputs,omitempty"`
	Profiles   map[string]AnsibleProfile `json:"profiles"`
}

type AnsibleInput struct {
	Type     string `json:"type"`
	Required bool   `json:"required,omitempty"`
	Pattern  string `json:"pattern,omitempty"`
}

type AnsibleProfile struct {
	Targets  []string              `json:"targets"`
	Options  AnsibleProfileOptions `json:"options,omitempty"`
	Timeout  string                `json:"timeout,omitempty"`
	Duration time.Duration         `json:"-"`
}

type AnsibleProfileOptions struct {
	Check    bool     `json:"check,omitempty"`
	Tags     []string `json:"tags,omitempty"`
	SkipTags []string `json:"skip-tags,omitempty"`
	Forks    int      `json:"forks,omitempty"`
}

func (p AnsibleProfile) AllowsTarget(target string) bool {
	return slices.Contains(p.Targets, target)
}

var ansibleInputName = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]{0,63}$`)

func (h *Hook) validateAnsibleRequest() error {
	jobs := h.AnsibleJobs
	if jobs.GitHub != nil || h.ExecutePlaybook != "" || !ansibleAlias.MatchString(h.ID) {
		return fmt.Errorf("ansible-jobs request requires an alias-based bearer hook with a simple hook ID")
	}
	if len(h.PassEnvironmentToCommand) != 0 || len(h.PassFileToCommand) != 0 || len(h.JSONStringParameters) != 0 {
		return fmt.Errorf("ansible-jobs request supplies its own input mapping")
	}
	if len(jobs.Playbooks) != len(jobs.Request.Playbooks) {
		return fmt.Errorf("ansible-jobs request requires an input definition for each playbook alias")
	}
	for alias, definition := range jobs.Request.Playbooks {
		if jobs.Playbooks[alias] == "" {
			return fmt.Errorf("request defines unknown playbook %q", alias)
		}
		if err := definition.validate(); err != nil {
			return fmt.Errorf("request playbook %q: %w", alias, err)
		}
		for name, profile := range definition.Profiles {
			if !ansibleAlias.MatchString(name) || len(profile.Targets) == 0 {
				return fmt.Errorf("playbook %q has an invalid profile name or target list", alias)
			}
			for _, target := range profile.Targets {
				allowed, ok := jobs.Targets[target]
				if !ok || !allowed.AllowsPlaybook(alias) {
					return fmt.Errorf("playbook %q profile %q is not allowed for target %q", alias, name, target)
				}
			}
			options := profile.Options
			if options.Forks < 0 || options.Forks > 128 {
				return fmt.Errorf("playbook %q profile %q forks must be between 1 and 128 when set", alias, name)
			}
			for _, tags := range [][]string{options.Tags, options.SkipTags} {
				for _, tag := range tags {
					if !ansibleAlias.MatchString(tag) {
						return fmt.Errorf("playbook %q profile %q has an invalid tag", alias, name)
					}
				}
			}
			if profile.Timeout != "" {
				duration, err := time.ParseDuration(profile.Timeout)
				if err != nil || duration <= 0 || duration > jobs.RunTimeout {
					return fmt.Errorf("playbook %q profile %q requires a positive timeout within the hook timeout", alias, name)
				}
				profile.Duration = duration
				definition.Profiles[name] = profile
			}
		}
	}
	return nil
}

func (p AnsiblePlaybookRequest) validate() error {
	if len(p.Profiles) == 0 {
		return fmt.Errorf("at least one execution profile is required")
	}
	for name, input := range p.Inputs {
		if !ansibleInputName.MatchString(name) {
			return fmt.Errorf("invalid input name %q", name)
		}
		switch input.Type {
		case "string", "integer", "number", "boolean", "array", "object":
		default:
			return fmt.Errorf("invalid input type for %q", name)
		}
		if input.Pattern != "" {
			if input.Type != "string" {
				return fmt.Errorf("input %q needs type string to use a pattern", name)
			}
			if _, err := regexp.Compile(input.Pattern); err != nil {
				return fmt.Errorf("invalid pattern for input %q: %w", name, err)
			}
		}
	}
	seen := make(map[string]bool, len(p.PathInputs))
	for _, name := range p.PathInputs {
		if p.Inputs[name].Type != "string" || seen[name] {
			return fmt.Errorf("path input %q must name a unique string input", name)
		}
		seen[name] = true
	}
	return nil
}
