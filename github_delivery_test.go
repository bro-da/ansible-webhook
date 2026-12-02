package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/adnanh/webhook/internal/hook"
)

func TestAuthenticateGitHubDelivery(t *testing.T) {
	const secret = "github-test-signing-secret"
	t.Setenv("GITHUB_TEST_SIGNING_SECRET", secret)
	config := &hook.GitHubDelivery{
		SecretEnv: "GITHUB_TEST_SIGNING_SECRET", Repository: "example/web", Ref: "refs/heads/main",
	}
	const body = `{"ref":"refs/heads/main","after":"abcdef","repository":{"full_name":"example/web"}}`
	const id = "37492415-b8f4-434e-accd-2814fbc4cbfb"
	for _, tt := range []struct {
		name      string
		signed    string
		delivered string
		event     string
		delivery  string
		want      int
	}{
		{"allowed push", body, body, "push", id, 0},
		{"modified body", body, body + "\n", "push", id, http.StatusUnauthorized},
		{"missing signature", "", body, "push", id, http.StatusUnauthorized},
		{"branch outside production policy", strings.Replace(body, "/main", "/dev", 1), "", "push", id, http.StatusForbidden},
		{"different repository", strings.Replace(body, "example/web", "example/test", 1), "", "push", id, http.StatusForbidden},
		{"different event", body, body, "ping", id, http.StatusForbidden},
		{"deleted branch", strings.Replace(body, `"after"`, `"deleted":true,"after"`, 1), "", "push", id, http.StatusForbidden},
		{"invalid delivery ID", body, body, "push", "invalid", http.StatusBadRequest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/hooks/deploy", nil)
			r.Header.Set("X-GitHub-Event", tt.event)
			r.Header.Set("X-GitHub-Delivery", tt.delivery)
			if tt.signed != "" {
				mac := hmac.New(sha256.New, []byte(secret))
				mac.Write([]byte(tt.signed))
				r.Header.Set("X-Hub-Signature-256", fmt.Sprintf("sha256=%x", mac.Sum(nil)))
			}
			payload := tt.delivered
			if payload == "" {
				payload = tt.signed
			}
			if delivery, status := authenticateGitHubDelivery(r, []byte(payload), config); status != tt.want || status == 0 && delivery.id != id {
				t.Fatalf("GitHub authentication returned status %d and ID %q, want status %d", status, delivery.id, tt.want)
			}
		})
	}
}
