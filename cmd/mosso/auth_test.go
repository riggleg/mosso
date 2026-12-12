package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/riggleg/mosso/internal/codex"
	"github.com/riggleg/mosso/internal/github"
	"github.com/riggleg/mosso/internal/integration"
)

// TestSaveCheckedGitHubToken: `mosso auth github` saves a token only after
// GitHub accepts it, so a failed check keeps the stored token.
func TestSaveCheckedGitHubToken(t *testing.T) {
	const (
		previous    = "github_pat_11PREVIOUS_workingtoken0"
		fineGrained = "github_pat_11NEW_finegrainedtoken00"
		classic     = "ghp_CLASSICtoken0000000000000000000000"
		rejected    = "github_pat_11REVOKED_rejectedtoken0"
	)
	var scopes *string // X-OAuth-Scopes for the classic token; nil: none
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer " + fineGrained:
		case "Bearer " + classic:
			if scopes != nil {
				w.Header().Set("X-OAuth-Scopes", *scopes)
			}
		default:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"message":"Bad credentials"}`)
			return
		}
		_, _ = io.WriteString(w, `{"login":"octo","id":42}`)
	}))
	defer api.Close()
	newClient := func(tok github.Token) *github.Client {
		c := github.NewClient(tok)
		c.BaseURL = api.URL
		return c
	}
	str := func(s string) *string { return &s }

	for _, tc := range []struct {
		name, token string
		scopes      *string
		want        string // error substring; "" for success
	}{
		{"malformed", "not a token", nil, "does not look like"},
		{"rejected by GitHub", rejected, nil, "GitHub rejected the token"},
		{"classic without the scopes header", classic, nil, "cannot verify"},
		{"classic without repo", classic, str("public_repo"), "lacks the repo scope"},
		{"classic with repo", classic, str("repo, read:org"), ""},
		{"fine-grained", fineGrained, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stored := github.Token(previous)
			save := func(_ context.Context, tok github.Token) error { stored = tok; return nil }
			scopes = tc.scopes

			user, err := saveCheckedGitHubToken(context.Background(), tc.token, newClient, save)
			if tc.want == "" {
				if err != nil || user.Login != "octo" || stored.Reveal() != tc.token {
					t.Fatalf("user %v, err %v, stored the new token: %v", user, err, stored.Reveal() == tc.token)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if stored.Reveal() != previous {
				t.Fatal("a token that failed the check replaced the stored one")
			}
			if strings.Contains(err.Error(), tc.token) && tc.token != "not a token" {
				t.Fatal("the error includes the token")
			}
		})
	}
}

// TestAuthCodex: `mosso auth codex` runs `codex login` with a temporary
// CODEX_HOME and file storage, and stores the login it wrote in Mosso's
// secret store; the temporary copy is gone afterwards.
func TestAuthCodex(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("would use the real Keychain")
	}
	bin, data := t.TempDir(), t.TempDir()
	const login = `{"OPENAI_API_KEY":null,"tokens":{"id_token":"id-1","access_token":"access-1","refresh_token":"refresh-1","account_id":"a"},"last_refresh":"2026-12-01T00:00:00Z"}`
	fake := "#!/bin/sh\n" +
		`[ "$*" = '-c cli_auth_credentials_store="file" login --device-auth' ] || { echo "args: $*" >&2; exit 1; }` + "\n" +
		`echo "$CODEX_HOME" > "` + bin + `/home"` + "\n" +
		`printf '%s' '` + login + `' > "$CODEX_HOME/auth.json"` + "\n"
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("MOSSO_DATA_DIR", data)
	t.Setenv("MOSSO_DB_PATH", "")
	t.Setenv(integration.EnvSecretsKey, base64.StdEncoding.EncodeToString(key))

	if err := runAuth(context.Background(), []string{"codex", "--device-auth"}); err != nil {
		t.Fatal(err)
	}
	cred, err := integration.DefaultSecretStore(data).Get(context.Background(), codex.SecretName)
	if err != nil || cred.Reveal() != login {
		t.Fatalf("stored login: %v", err)
	}
	home, _ := os.ReadFile(filepath.Join(bin, "home"))
	if _, err := os.Stat(strings.TrimSpace(string(home))); !os.IsNotExist(err) {
		t.Fatalf("the temporary CODEX_HOME %s was not removed", home)
	}
	if err := runAuth(context.Background(), []string{"codex", "--bogus"}); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Fatalf("bad flag: %v", err)
	}
}
