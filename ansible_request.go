package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/adnanh/webhook/internal/hook"
	"github.com/gorilla/mux"
)

func hookID(r *http.Request) string {
	vars := mux.Vars(r)
	if id := vars["ansibleHookID"]; id != "" {
		return id
	}
	return vars["id"]
}

func registerAnsibleRequestRoutes(router *mux.Router) {
	pattern := makeBaseURL(hooksURLPrefix) + "/_ansible/run/{ansibleHookID:[a-zA-Z0-9][a-zA-Z0-9._-]*}"
	router.HandleFunc(pattern, hookHandler)
	router.HandleFunc(pattern+"/{ansibleInputs:.+}", hookHandler)
}

func selectAnsibleRequest(h *hook.Hook, r *http.Request) (ansibleSelection, bool) {
	var selection ansibleSelection
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		return selection, false
	}
	for name := range r.Header {
		if !strings.HasPrefix(strings.ToLower(name), "x-ansible-") {
			continue
		}
		switch strings.ToLower(name) {
		case "x-ansible-playbook", "x-ansible-target", "x-ansible-profile":
		default:
			return selection, false
		}
	}
	selection.playbookAlias = selector(r, nil, "", "X-Ansible-Playbook")
	selection.targetAlias = selector(r, nil, "", "X-Ansible-Target")
	selection.profileName = selector(r, nil, "", "X-Ansible-Profile")
	selection.playbook = h.AnsibleJobs.Playbooks[selection.playbookAlias]
	selection.target = h.AnsibleJobs.Targets[selection.targetAlias]
	definition := h.AnsibleJobs.Request.Playbooks[selection.playbookAlias]
	profile, exists := definition.Profiles[selection.profileName]
	selection.profile = profile
	return selection, selection.playbook != "" && selection.target.Limit != "" && exists
}

func readAnsibleInputs(definition hook.AnsiblePlaybookRequest, r *http.Request, body []byte) (map[string]interface{}, error) {
	inputs := make(map[string]interface{})
	if len(bytes.TrimSpace(body)) != 0 {
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.UseNumber()
		start, err := decoder.Token()
		if err != nil || start != json.Delim('{') {
			return nil, errors.New("input body must be a JSON object")
		}
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return nil, errors.New("invalid input object")
			}
			name, ok := key.(string)
			if !ok {
				return nil, errors.New("invalid input name")
			}
			if _, duplicate := inputs[name]; duplicate {
				return nil, fmt.Errorf("duplicate body input %q", name)
			}
			var value interface{}
			if err := decoder.Decode(&value); err != nil {
				return nil, errors.New("invalid input value")
			}
			inputs[name] = value
		}
		if _, err := decoder.Token(); err != nil {
			return nil, errors.New("invalid input object")
		}
		if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
			return nil, errors.New("input body must contain one JSON object")
		}
	}

	var path []string
	if raw := mux.Vars(r)["ansibleInputs"]; raw != "" {
		escaped := strings.ToLower(r.URL.EscapedPath())
		if strings.Contains(escaped, "%2f") || strings.Contains(escaped, "%5c") {
			return nil, errors.New("encoded path separators are not allowed")
		}
		path = strings.Split(raw, "/")
	}
	if len(path) != len(definition.PathInputs) {
		return nil, fmt.Errorf("expected %d path inputs", len(definition.PathInputs))
	}
	for i, name := range definition.PathInputs {
		if path[i] == "" || strings.ContainsAny(path[i], "\\\x00") {
			return nil, fmt.Errorf("invalid path input %q", name)
		}
		if _, exists := inputs[name]; exists {
			return nil, fmt.Errorf("input %q must be supplied in the path only", name)
		}
		inputs[name] = path[i]
	}
	for name, value := range inputs {
		rule, exists := definition.Inputs[name]
		if !exists {
			return nil, errors.New("unknown playbook input")
		}
		if !validAnsibleInput(value, rule) {
			return nil, fmt.Errorf("input %q does not match its configured type or pattern", name)
		}
	}
	for name, rule := range definition.Inputs {
		if _, exists := inputs[name]; rule.Required && !exists {
			return nil, fmt.Errorf("required input %q is missing", name)
		}
	}
	return inputs, nil
}

func validAnsibleInput(value interface{}, input hook.AnsibleInput) bool {
	switch value := value.(type) {
	case string:
		if input.Type != "string" {
			return false
		}
		if input.Pattern == "" {
			return true
		}
		matched, err := regexp.MatchString(input.Pattern, value)
		return err == nil && matched
	case json.Number:
		if input.Type == "integer" {
			_, err := value.Int64()
			return err == nil
		}
		_, err := value.Float64()
		return input.Type == "number" && err == nil
	case bool:
		return input.Type == "boolean"
	case []interface{}:
		return input.Type == "array"
	case map[string]interface{}:
		return input.Type == "object"
	default:
		return false
	}
}
