package server

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/riggleg/mosso/internal/google"
	"github.com/riggleg/mosso/internal/google/googletest"
	"github.com/riggleg/mosso/internal/integration"
)

// googleWithoutEnv returns a server with the Google provider over the
// fake Google, as Mosso started without MOSSO_GOOGLE_CLIENT_ID and
// MOSSO_GOOGLE_CLIENT_SECRET, and the secret store given.
func googleWithoutEnv(t *testing.T, g *googletest.Fake, secrets integration.SecretStore) *Server {
	t.Helper()
	cfg := g.Config()
	cfg.ClientID, cfg.ClientSecret = "", ""
	srv := New(nil)
	srv.secrets = secrets
	if err := srv.RegisterProvider(google.New(srv, cfg)); err != nil {
		t.Fatal(err)
	}
	if err := srv.Restore(context.Background(), filepath.Join(t.TempDir(), "mosso.db"), ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Shutdown(context.Background()) })
	return srv
}

func googleInfo(t *testing.T, h http.Handler) integration.Info {
	t.Helper()
	for _, p := range getIntegrations(t, h).Providers {
		if p.ID == google.ProviderID {
			if p.OAuthClient == nil {
				t.Fatalf("Google lists no OAuth client: %+v", p)
			}
			return p
		}
	}
	t.Fatal("Google is not listed")
	return integration.Info{}
}

const clientPath = "/integrations/providers/google/oauth-client"

// captureLogs returns what the server logs until the test ends.
func captureLogs(t *testing.T) *bytes.Buffer {
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return &buf
}

// TestOAuthClientInSettings: Google's OAuth client entered in Settings is
// used at once, without a restart, kept in the secret store and loaded
// again on the next start. The secret never comes back from the API or
// appears in the logs.
func TestOAuthClientInSettings(t *testing.T) {
	logs := captureLogs(t)
	g := googletest.New(t)
	secrets := integration.NewMemoryStore()
	srv := googleWithoutEnv(t, g, secrets)
	h := srv.Handler()

	p := googleInfo(t, h)
	if p.Unavailable == "" || p.OAuthClient.Source != "" || p.OAuthClient.SecretSet || !strings.Contains(p.Unavailable, "Settings") {
		t.Fatalf("before setting up: %+v %+v", p, p.OAuthClient)
	}
	mustStatus(t, h, http.MethodPost, "/integrations/oauth/start", `{"provider":"google"}`, http.StatusServiceUnavailable)

	// What is not a client is refused, and nothing is saved.
	for _, body := range []string{
		`{}`,
		`{"client_id":"` + googletest.ClientID + `"}`,
		`{"client_secret":"` + googletest.ClientSecret + `"}`,
		// The secret pasted as the ID.
		`{"client_id":"` + googletest.ClientSecret + `","client_secret":"` + googletest.ClientSecret + `"}`,
		`{"client_id":"` + googletest.ClientID + `","client_secret":"two words"}`,
	} {
		out := mustStatus(t, h, http.MethodPut, clientPath, body, http.StatusBadRequest)
		if strings.Contains(out, googletest.ClientSecret) {
			t.Fatalf("PUT %s: the error repeats the secret: %s", body, out)
		}
	}
	mustStatus(t, h, http.MethodPut, "/integrations/providers/nope/oauth-client", `{}`, http.StatusNotFound)
	if _, err := secrets.Get(context.Background(), oauthClientSecret("google")); err != integration.ErrNoSecret {
		t.Fatalf("after refused clients, stored: %v", err)
	}

	out := mustStatus(t, h, http.MethodPut, clientPath, `{"client_id":" `+googletest.ClientID+` ","client_secret":"`+googletest.ClientSecret+`"}`, http.StatusOK)
	if strings.Contains(out, googletest.ClientSecret) {
		t.Fatalf("PUT returns the secret: %s", out)
	}
	p = googleInfo(t, h)
	if p.Unavailable != "" || p.OAuthClient.Source != integration.OAuthClientFromSettings || p.OAuthClient.ClientID != googletest.ClientID || !p.OAuthClient.SecretSet {
		t.Fatalf("after setting up: %+v %+v", p, p.OAuthClient)
	}
	// Signing in works at once: the fake Google checks the client ID and
	// secret at its token endpoint.
	conn := connectGoogle(t, h, g, google.ScopeRead)
	selectFile(t, h, conn, "sheet-budget-0001", "read") // the refresh token works with the client

	// Saving again without the secret keeps it, for the same client only.
	mustStatus(t, h, http.MethodPut, clientPath, `{"client_id":"`+googletest.ClientID+`"}`, http.StatusOK)
	if p := googleInfo(t, h); p.Unavailable != "" {
		t.Fatalf("after saving the same client without its secret: %+v", p)
	}
	mustStatus(t, h, http.MethodPut, clientPath, `{"client_id":"other.apps.googleusercontent.com"}`, http.StatusBadRequest)

	// Nothing the API returns, and nothing logged, has the secret.
	body := do(t, h, http.MethodGet, "/integrations", "").Body.String()
	noTokens(t, g, "GET /integrations", body)
	noTokens(t, g, "the logs", logs.String())

	// The next start uses the saved client.
	again := googleWithoutEnv(t, g, secrets)
	if p := googleInfo(t, again.Handler()); p.Unavailable != "" || p.OAuthClient.Source != integration.OAuthClientFromSettings || p.OAuthClient.ClientID != googletest.ClientID {
		t.Fatalf("after a restart: %+v %+v", p, p.OAuthClient)
	}
	startGoogle(t, again.Handler(), g, google.ScopeRead)

	// Removing it stops sign-ins at once and for the next start.
	out = mustStatus(t, h, http.MethodDelete, clientPath, "", http.StatusOK)
	if !strings.Contains(out, `"unavailable"`) {
		t.Fatalf("DELETE: %s", out)
	}
	mustStatus(t, h, http.MethodPost, "/integrations/oauth/start", `{"provider":"google"}`, http.StatusServiceUnavailable)
	if _, err := secrets.Get(context.Background(), oauthClientSecret("google")); err != integration.ErrNoSecret {
		t.Fatalf("after removing the client, stored: %v", err)
	}
	if p := googleInfo(t, googleWithoutEnv(t, g, secrets).Handler()); p.Unavailable == "" || p.OAuthClient.Source != "" {
		t.Fatalf("after removing and a restart: %+v %+v", p, p.OAuthClient)
	}
	noTokens(t, g, "the logs", logs.String())
}

// TestOAuthClientFromEnvTakesPrecedence: a client from the environment is
// used whatever was saved in Settings, and cannot be changed there.
func TestOAuthClientFromEnvTakesPrecedence(t *testing.T) {
	g := googletest.New(t)
	secrets := integration.NewMemoryStore()
	// Saved in Settings by an earlier run.
	if err := secrets.Set(context.Background(), oauthClientSecret("google"), `{"client_id":"saved.apps.googleusercontent.com","client_secret":"saved-secret"}`); err != nil {
		t.Fatal(err)
	}
	srv := New(nil)
	srv.secrets = secrets
	withGoogle(t, g)(srv) // the fake's client, as from the environment
	if err := srv.Restore(context.Background(), filepath.Join(t.TempDir(), "mosso.db"), ""); err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown(context.Background())
	h := srv.Handler()

	p := googleInfo(t, h)
	if p.OAuthClient.Source != integration.OAuthClientFromEnv || p.OAuthClient.ClientID != googletest.ClientID || p.OAuthClient.EnvClientID != google.EnvClientID {
		t.Fatalf("with the environment: %+v", p.OAuthClient)
	}
	out := mustStatus(t, h, http.MethodPut, clientPath, `{"client_id":"other.apps.googleusercontent.com","client_secret":"other-secret"}`, http.StatusConflict)
	if !strings.Contains(out, google.EnvClientID) {
		t.Fatalf("PUT with the environment: %s", out)
	}
	mustStatus(t, h, http.MethodDelete, clientPath, "", http.StatusConflict)
	// The environment's client is the one Google sees.
	connectGoogle(t, h, g, google.ScopeRead)
}

// TestOAuthClientNeedsStorage: without somewhere safe to keep the secret,
// it is not saved.
func TestOAuthClientNeedsStorage(t *testing.T) {
	g := googletest.New(t)
	secrets := newCountingSecrets()
	secrets.notReady = integration.ErrNoKey
	srv := googleWithoutEnv(t, g, secrets)
	out := mustStatus(t, srv.Handler(), http.MethodPut, clientPath, `{"client_id":"`+googletest.ClientID+`","client_secret":"`+googletest.ClientSecret+`"}`, http.StatusServiceUnavailable)
	if !strings.Contains(out, integration.EnvSecretsKey) {
		t.Fatalf("PUT without a key: %s", out)
	}
	if p := googleInfo(t, srv.Handler()); p.Unavailable == "" {
		t.Fatalf("a client that was not saved is used: %+v", p)
	}
}

// TestOAuthClientNeedsJSON: like every other change, a PUT must be JSON,
// so a cross-site form cannot send one.
func TestOAuthClientNeedsJSON(t *testing.T) {
	g := googletest.New(t)
	srv := googleWithoutEnv(t, g, integration.NewMemoryStore())
	req := httptest.NewRequest(http.MethodPut, "http://127.0.0.1:8080"+clientPath, strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "text/plain")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("PUT as text/plain: status %d", rec.Code)
	}
}
