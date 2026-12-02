package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/adnanh/webhook/internal/hook"
	"github.com/gorilla/mux"
)

func TestWebhookProviderDeliveries(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell for the test playbook runner")
	}

	binDir := t.TempDir()
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	runner := filepath.Join(binDir, "ansible-playbook")
	if err := os.WriteFile(runner, []byte("#!/bin/sh\nprintf 'playbook ran: %s\\n' \"$HOOK_DELIVERY_VALUE\"\n"), 0755); err != nil {
		t.Fatal(err)
	}

	const secret = "provider-test-secret"
	valueRule := func(source, name, value string) hook.Rules {
		return hook.Rules{Match: &hook.MatchRule{
			Type: hook.MatchValue, Value: value, Parameter: hook.Argument{Source: source, Name: name},
		}}
	}
	signatureRule := func(header string) hook.Rules {
		return hook.Rules{Match: &hook.MatchRule{
			Type: hook.MatchHMACSHA256, Secret: secret, Parameter: hook.Argument{Source: hook.SourceHeader, Name: header},
		}}
	}
	sign := func(body string) string {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(body))
		return hex.EncodeToString(mac.Sum(nil))
	}
	playbookHook := func(payloadField string, rules ...hook.Rules) *hook.Hook {
		and := hook.AndRule(rules)
		return &hook.Hook{
			ExecutePlaybook:                     "verify.yml",
			HTTPMethods:                         []string{http.MethodPost},
			TriggerRule:                         &hook.Rules{And: &and},
			TriggerRuleMismatchHttpResponseCode: http.StatusForbidden,
			CaptureCommandOutput:                true,
			PassEnvironmentToCommand: []hook.Argument{
				{Source: hook.SourcePayload, Name: payloadField, EnvName: "HOOK_DELIVERY_VALUE"},
			},
		}
	}

	ciphertext, modifiedCiphertext := encryptedHeaderFixture(t)
	hooks := map[string]*hook.Hook{
		"github": playbookHook("head_commit.id",
			signatureRule("X-Hub-Signature-256"),
			valueRule(hook.SourceHeader, "X-GitHub-Event", "push"),
			valueRule(hook.SourcePayload, "ref", "refs/heads/main")),
		"gitlab": playbookHook("checkout_sha",
			valueRule(hook.SourceHeader, "X-Gitlab-Token", secret),
			valueRule(hook.SourceHeader, "X-Gitlab-Event", "Push Hook"),
			valueRule(hook.SourcePayload, "ref", "refs/heads/main")),
		"dockerhub": playbookHook("repository.repo_name",
			valueRule(hook.SourceQuery, "token", secret),
			valueRule(hook.SourcePayload, "repository.repo_name", "example/web"),
			valueRule(hook.SourcePayload, "push_data.tag", "stable")),
		"gitea": playbookHook("after",
			signatureRule("X-Gitea-Signature"),
			valueRule(hook.SourceHeader, "X-Gitea-Event", "push")),
		"encrypted-header": playbookHook("revision",
			valueRule(hook.SourceHeader, "X-Encrypted-Token", ciphertext)),
	}
	for id, configuredHook := range hooks {
		configuredHook.ID = id
	}
	router := mux.NewRouter()
	router.HandleFunc("/hooks/{id}", func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), requestHookKey{}, hooks[mux.Vars(r)["id"]])
		hookHandler(w, r.WithContext(ctx))
	})
	server := httptest.NewTLSServer(router)
	t.Cleanup(server.Close)
	client := server.Client()

	type delivery struct {
		name       string
		endpoint   string
		payload    string
		headers    map[string]string
		wantStatus int
		wantValue  string
	}
	githubBody := `{"ref":"refs/heads/main","head_commit":{"id":"a1b2c3"},"repository":{"full_name":"example/web"}}`
	githubOtherBranch := strings.Replace(githubBody, "/main", "/dev", 1)
	githubHeaders := map[string]string{"X-GitHub-Event": "push", "X-Hub-Signature-256": "sha256=" + sign(githubBody)}
	gitlabBody := `{"object_kind":"push","ref":"refs/heads/main","checkout_sha":"d4e5f6","project":{"path_with_namespace":"example/web"}}`
	dockerBody := `{"push_data":{"tag":"stable","pusher":"example"},"repository":{"repo_name":"example/web"}}`
	giteaBody := `{"ref":"refs/heads/main","after":"g7h8i9","repository":{"full_name":"example/web"}}`
	encryptedHeaderBody := `{"revision":"release-1"}`

	for _, tt := range []delivery{
		{"GitHub valid push", "github", githubBody, githubHeaders, http.StatusOK, "a1b2c3"},
		{"GitHub modified raw body", "github", githubBody + "\n", githubHeaders, http.StatusInternalServerError, ""},
		{"GitHub missing signature", "github", githubBody, map[string]string{"X-GitHub-Event": "push"}, http.StatusForbidden, ""},
		{"GitHub signed push to another branch", "github", githubOtherBranch, map[string]string{"X-GitHub-Event": "push", "X-Hub-Signature-256": "sha256=" + sign(githubOtherBranch)}, http.StatusForbidden, ""},
		{"GitLab valid push", "gitlab", gitlabBody, map[string]string{"X-Gitlab-Event": "Push Hook", "X-Gitlab-Token": secret}, http.StatusOK, "d4e5f6"},
		{"GitLab wrong token", "gitlab", gitlabBody, map[string]string{"X-Gitlab-Event": "Push Hook", "X-Gitlab-Token": "wrong"}, http.StatusForbidden, ""},
		{"GitLab different event", "gitlab", gitlabBody, map[string]string{"X-Gitlab-Event": "Tag Push Hook", "X-Gitlab-Token": secret}, http.StatusForbidden, ""},
		// The token belongs to the configured callback URL in this test.
		{"Docker Hub stable push", "dockerhub?token=" + secret, dockerBody, nil, http.StatusOK, "example/web"},
		{"Docker Hub different tag", "dockerhub?token=" + secret, strings.Replace(dockerBody, "stable", "dev", 1), nil, http.StatusForbidden, ""},
		{"Docker Hub different repository", "dockerhub?token=" + secret, strings.Replace(dockerBody, "example/web", "example/other", 1), nil, http.StatusForbidden, ""},
		{"Docker Hub missing callback token", "dockerhub", dockerBody, nil, http.StatusForbidden, ""},
		{"Gitea unprefixed HMAC", "gitea", giteaBody, map[string]string{"X-Gitea-Event": "push", "X-Gitea-Signature": sign(giteaBody)}, http.StatusOK, "g7h8i9"},
		{"Gitea wrong signature", "gitea", giteaBody, map[string]string{"X-Gitea-Event": "push", "X-Gitea-Signature": sign("another delivery")}, http.StatusInternalServerError, ""},
		{"Custom opaque encrypted header", "encrypted-header", encryptedHeaderBody, map[string]string{"X-Encrypted-Token": ciphertext}, http.StatusOK, "release-1"},
		{"Custom modified encrypted header", "encrypted-header", encryptedHeaderBody, map[string]string{"X-Encrypted-Token": modifiedCiphertext}, http.StatusForbidden, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, server.URL+"/hooks/"+tt.endpoint, strings.NewReader(tt.payload))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			for name, header := range tt.headers {
				req.Header.Set(name, header)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.TLS == nil {
				t.Fatal("delivery did not use HTTPS")
			}
			if resp.StatusCode != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body: %s", resp.StatusCode, tt.wantStatus, body)
			}
			if tt.wantValue != "" {
				if want := "playbook ran: " + tt.wantValue + "\n"; string(body) != want {
					t.Errorf("response = %q, want %q", body, want)
				}
			} else if strings.Contains(string(body), "playbook ran:") {
				t.Errorf("rejected delivery ran the playbook: %q", body)
			}
		})
	}
}

// Produce an encrypted value so the tests can exercise opaque header matching.
func encryptedHeaderFixture(t *testing.T) (original, modified string) {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	wire := gcm.Seal(nonce, nonce, []byte("test authorization value"), nil)
	original = base64.RawURLEncoding.EncodeToString(wire)
	wire[len(wire)-1] ^= 1
	return original, base64.RawURLEncoding.EncodeToString(wire)
}
