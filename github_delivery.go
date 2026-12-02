package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"

	"github.com/adnanh/webhook/internal/hook"
)

type githubDelivery struct {
	id   string
	body [sha256.Size]byte
}

var githubDeliveryID = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

func authenticateGitHubDelivery(r *http.Request, body []byte, config *hook.GitHubDelivery) (githubDelivery, int) {
	signatures := r.Header.Values("X-Hub-Signature-256")
	secret := os.Getenv(config.SecretEnv)
	if len(signatures) != 1 || !strings.HasPrefix(signatures[0], "sha256=") || secret == "" {
		return githubDelivery{}, http.StatusUnauthorized
	}
	signature, err := hex.DecodeString(strings.TrimPrefix(signatures[0], "sha256="))
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	if err != nil || !hmac.Equal(signature, mac.Sum(nil)) {
		return githubDelivery{}, http.StatusUnauthorized
	}

	ids := r.Header.Values("X-GitHub-Delivery")
	if len(ids) != 1 || !githubDeliveryID.MatchString(ids[0]) {
		return githubDelivery{}, http.StatusBadRequest
	}
	events := r.Header.Values("X-GitHub-Event")
	if len(events) != 1 || events[0] != "push" {
		return githubDelivery{}, http.StatusForbidden
	}

	var push struct {
		Ref        string `json:"ref"`
		After      string `json:"after"`
		Deleted    bool   `json:"deleted"`
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
	}
	if err := json.Unmarshal(body, &push); err != nil {
		return githubDelivery{}, http.StatusBadRequest
	}
	if push.Ref != config.Ref || !strings.EqualFold(push.Repository.FullName, config.Repository) ||
		push.After == "" || push.Deleted {
		return githubDelivery{}, http.StatusForbidden
	}
	return githubDelivery{id: strings.ToLower(ids[0]), body: sha256.Sum256(body)}, 0
}

// Hook URLs are outside GitHub's HMAC. Require a distinct signing secret for each endpoint.
func validateGitHubHooks(file string, incoming hook.Hooks) error {
	secrets := make(map[string]string)
	for path, hooks := range loadedHooksFromFiles {
		if path == file {
			continue
		}
		for _, h := range hooks {
			if h.AnsibleJobs != nil && h.AnsibleJobs.GitHub != nil {
				secrets[os.Getenv(h.AnsibleJobs.GitHub.SecretEnv)] = h.ID
			}
		}
	}
	for _, h := range incoming {
		if h.AnsibleJobs == nil || h.AnsibleJobs.GitHub == nil {
			continue
		}
		if ansibleJobs.db == nil {
			return fmt.Errorf("GitHub hook %q requires -ansible-state-db", h.ID)
		}
		secret := os.Getenv(h.AnsibleJobs.GitHub.SecretEnv)
		if other, exists := secrets[secret]; exists {
			return fmt.Errorf("GitHub hooks %q and %q must use distinct signing secrets", other, h.ID)
		}
		secrets[secret] = h.ID
	}
	return nil
}
