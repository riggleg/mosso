package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/riggleg/mosso/internal/integration"
)

// fakeProvider is an integration provider for tests: an imaginary issue
// tracker. Connecting takes a site and a token; the credential it returns
// is "cred-" + the token.
type fakeProvider struct {
	mu sync.Mutex
	// accountScopes, if set, are the scopes Connect says the token has.
	accountScopes []string
	connects      []integration.ConnectRequest
	revoked       []string
	revokeErr     error
}

const (
	testToken      = "tracker-token-1234567890"
	testCredential = "cred-" + testToken
)

func (*fakeProvider) Info() integration.Info {
	return integration.Info{
		ID: "tracker", Name: "Tracker", Description: "An imaginary issue tracker.",
		Scopes: []integration.Scope{
			{ID: "issues:read", Name: "Read issues"},
			{ID: "issues:write", Name: "Create and edit issues"},
			{ID: "admin", Name: "Administer projects"},
		},
		Fields: []integration.Field{{ID: "site", Label: "Site"}, {ID: "token", Label: "API token", Secret: true}},
	}
}

func (p *fakeProvider) Connect(_ context.Context, req integration.ConnectRequest) (integration.Account, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.connects = append(p.connects, req)
	token := req.Fields["token"]
	if !strings.HasPrefix(token, "tracker-token-") {
		// A careless provider: its error repeats the token.
		return integration.Account{}, errors.New("the tracker rejected the token " + token)
	}
	return integration.Account{Label: "octocat at " + req.Fields["site"], Credential: integration.Credential("cred-" + token), Scopes: p.accountScopes}, nil
}

func (p *fakeProvider) Revoke(_ context.Context, cred integration.Credential) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.revoked = append(p.revoked, cred.Reveal())
	return p.revokeErr
}

// withIntegrations gives a server the fake provider and a secret store
// (in memory unless given), before it is restored.
func withIntegrations(t *testing.T, p *fakeProvider, secrets integration.SecretStore) func(*Server) {
	return func(srv *Server) {
		if secrets == nil {
			secrets = integration.NewMemoryStore()
		}
		srv.secrets = secrets
		if err := srv.RegisterProvider(p); err != nil {
			t.Fatal(err)
		}
	}
}

// newIntegrationServer returns a server with the fake provider, a secret
// store in memory, and what creating workspaces needs.
func newIntegrationServer(t *testing.T) (*Server, *fakeVercel, *fakeProvider) {
	t.Helper()
	p := &fakeProvider{}
	fake, api := newFakeVercel(t)
	srv := newServerOver(t, fake, api, t.TempDir(), withIntegrations(t, p, nil))
	withToken(srv, testClaudeToken, nil)
	withGitHub(t, srv, &fakeGitHubAPI{})
	fake.stdoutFor = fakeRepoSandbox()
	return srv, fake, p
}

type testIntegrations struct {
	Providers    []integration.Info       `json:"providers"`
	Connections  []integration.Connection `json:"connections"`
	Storage      string                   `json:"storage"`
	StorageError string                   `json:"storage_error"`
}

// secretOf returns the name a connection's credential is stored under.
func secretOf(t *testing.T, srv *Server, connection int64) string {
	t.Helper()
	srv.mu.Lock()
	id, err := srv.store.connectionSecret(connection)
	srv.mu.Unlock()
	if err != nil || !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(id) {
		t.Fatalf("connection %d: secret ID %q, %v; want 32 random hex digits", connection, id, err)
	}
	return secretName(id)
}

func getIntegrations(t *testing.T, h http.Handler) testIntegrations {
	t.Helper()
	rec := do(t, h, http.MethodGet, "/integrations", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list integrations: status = %d: %s", rec.Code, rec.Body)
	}
	var out testIntegrations
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// connectTracker connects an account of the fake provider with the scopes
// given (all of them if none) and returns the connection.
func connectTracker(t *testing.T, h http.Handler, scopes ...string) integration.Connection {
	t.Helper()
	body := map[string]any{"provider": "tracker", "fields": map[string]string{"site": "example", "token": testToken}}
	if len(scopes) > 0 {
		body["scopes"] = scopes
	}
	rec := do(t, h, http.MethodPost, "/integrations/connections", mustJSON(t, body))
	if rec.Code != http.StatusCreated {
		t.Fatalf("connect: status = %d: %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), testToken) {
		t.Fatalf("the response contains the credential: %s", rec.Body)
	}
	var conn integration.Connection
	if err := json.Unmarshal(rec.Body.Bytes(), &conn); err != nil {
		t.Fatal(err)
	}
	return conn
}

// grantBody is the body that enables a connection with scopes, or
// disables it without any.
func grantBody(t *testing.T, scopes ...string) string {
	return mustJSON(t, map[string]any{"enabled": len(scopes) > 0, "scopes": scopes})
}

// access returns what GET {path}/integrations says about a connection.
func access(t *testing.T, h http.Handler, path string, connection int64) integrationAccess {
	t.Helper()
	rec := do(t, h, http.MethodGet, path+"/integrations", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s/integrations: status = %d: %s", path, rec.Code, rec.Body)
	}
	var out struct {
		Integrations []integrationAccess `json:"integrations"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	for _, row := range out.Integrations {
		if row.Connection.ID == connection {
			return row
		}
	}
	t.Fatalf("GET %s/integrations does not list connection %d: %s", path, connection, rec.Body)
	return integrationAccess{}
}

func wantAccess(t *testing.T, got integration.Access, source string, scopes ...string) {
	t.Helper()
	want := integration.Access{Enabled: len(scopes) > 0, Scopes: append([]string{}, scopes...), Source: source, Resources: []integration.ResourceGrant{}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("access = %+v, want %+v", got, want)
	}
}

func mustStatus(t *testing.T, h http.Handler, method, path, body string, want int) string {
	t.Helper()
	rec := do(t, h, method, path, body)
	if rec.Code != want {
		t.Fatalf("%s %s %s: status = %d, want %d: %s", method, path, body, rec.Code, want, rec.Body)
	}
	return rec.Body.String()
}

// authorize asks the server's Authorizer, as a provider's code would.
func authorize(srv *Server, workspace, scope string) (*integration.Authorization, error) {
	return srv.Authorize(context.Background(), integration.Request{Workspace: workspace, Provider: "tracker", Scope: scope})
}

func wantDenied(t *testing.T, srv *Server, workspace, scope, why string) {
	t.Helper()
	auth, err := authorize(srv, workspace, scope)
	if auth != nil || !errors.Is(err, integration.ErrDenied) || !strings.Contains(err.Error(), why) {
		t.Fatalf("Authorize(%s, %s) = %+v, %v; want a denial mentioning %q", workspace, scope, auth, err, why)
	}
	if strings.Contains(err.Error(), testToken) {
		t.Fatalf("the denial contains the credential: %v", err)
	}
}

func wantAllowed(t *testing.T, srv *Server, workspace, scope string, connection int64) *integration.Authorization {
	t.Helper()
	auth, err := authorize(srv, workspace, scope)
	if err != nil {
		t.Fatalf("Authorize(%s, %s): %v", workspace, scope, err)
	}
	if auth.Connection.ID != connection || auth.Credential.Reveal() != testCredential {
		t.Fatalf("Authorize(%s, %s) = connection %d with the wrong credential", workspace, scope, auth.Connection.ID)
	}
	return auth
}

// TestNoProvidersYet: a Mosso without providers lists none, and nothing
// can be connected.
func TestNoProvidersYet(t *testing.T) {
	srv := New(nil)
	srv.secrets = integration.NewMemoryStore()
	if err := srv.Restore(context.Background(), filepath.Join(t.TempDir(), "mosso.db"), ""); err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	got := getIntegrations(t, h)
	if len(got.Providers) != 0 || len(got.Connections) != 0 || got.Providers == nil || got.Connections == nil {
		t.Fatalf("integrations = %+v", got)
	}
	mustStatus(t, h, http.MethodPost, "/integrations/connections", `{"provider":"tracker","fields":{"token":"x"}}`, http.StatusBadRequest)
	if _, err := authorize(srv, "mosso-000000000000", "issues:read"); !errors.Is(err, integration.ErrDenied) {
		t.Fatalf("Authorize without providers: %v", err)
	}

	// Without the database there are no integrations at all.
	h = New(nil).Handler()
	if got := getIntegrations(t, h); len(got.Connections) != 0 {
		t.Fatalf("integrations without a database = %+v", got)
	}
	mustStatus(t, h, http.MethodDelete, "/integrations/connections/1", "", http.StatusServiceUnavailable)
}

// TestIntegrationConnections: accounts are connected, listed and revoked
// in Settings; the credential goes to the secret store only.
func TestIntegrationConnections(t *testing.T) {
	p := &fakeProvider{}
	secrets := integration.NewMemoryStore()
	dir := t.TempDir()
	srv := New(nil) // no Vercel: connections only need the database
	withIntegrations(t, p, secrets)(srv)
	if err := srv.Restore(context.Background(), filepath.Join(dir, "mosso.db"), ""); err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	ctx := context.Background()

	got := getIntegrations(t, h)
	if len(got.Providers) != 1 || got.Providers[0].ID != "tracker" || len(got.Providers[0].Scopes) != 3 || len(got.Providers[0].Fields) != 2 || got.Storage == "" {
		t.Fatalf("integrations = %+v", got)
	}

	// What cannot be connected.
	for name, body := range map[string]string{
		"unknown provider": `{"provider":"nope","fields":{"token":"` + testToken + `"}}`,
		"unknown scope":    `{"provider":"tracker","fields":{"token":"` + testToken + `"},"scopes":["issues:read","everything"]}`,
		"no scopes":        `{"provider":"tracker","fields":{"token":"` + testToken + `"},"scopes":[]}`,
		"not JSON":         `{`,
	} {
		if out := mustStatus(t, h, http.MethodPost, "/integrations/connections", body, http.StatusBadRequest); strings.Contains(out, testToken) {
			t.Fatalf("%s: the error repeats the token: %s", name, out)
		}
	}
	// The provider refuses the token; its error is shown without it.
	out := mustStatus(t, h, http.MethodPost, "/integrations/connections", `{"provider":"tracker","fields":{"token":"wrong-token-abcdef"}}`, http.StatusBadRequest)
	if strings.Contains(out, "wrong-token-abcdef") || !strings.Contains(out, "the tracker rejected the token [REDACTED]") {
		t.Fatalf("refused token: %s", out)
	}
	if got := getIntegrations(t, h); len(got.Connections) != 0 {
		t.Fatalf("connections after failures = %+v", got.Connections)
	}

	// Fields the provider did not ask for do not reach it.
	mustStatus(t, h, http.MethodPost, "/integrations/connections",
		`{"provider":"tracker","fields":{"site":"example","token":"`+testToken+`","extra":"x"},"scopes":["issues:write","issues:read"]}`, http.StatusCreated)
	p.mu.Lock()
	last := p.connects[len(p.connects)-1]
	p.mu.Unlock()
	if !reflect.DeepEqual(last.Fields, map[string]string{"site": "example", "token": testToken}) || !reflect.DeepEqual(last.Scopes, []string{"issues:read", "issues:write"}) {
		t.Fatalf("the provider got %+v", last)
	}
	list := getIntegrations(t, h).Connections
	if len(list) != 1 || list[0].Provider != "tracker" || list[0].Label != "octocat at example" ||
		!reflect.DeepEqual(list[0].Scopes, []string{"issues:read", "issues:write"}) || list[0].CreatedAt.IsZero() {
		t.Fatalf("connections = %+v", list)
	}
	first := list[0]

	// The credential is in the secret store, under the connection's
	// name, and nowhere in the database or the API.
	if cred, err := secrets.Get(ctx, secretOf(t, srv, first.ID)); err != nil || cred.Reveal() != testCredential {
		t.Fatalf("stored credential: %v", err)
	}
	if body := do(t, h, http.MethodGet, "/integrations", "").Body.String(); strings.Contains(body, testToken) {
		t.Fatalf("GET /integrations contains the credential: %s", body)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*"))
	for _, f := range files {
		if b, _ := os.ReadFile(f); strings.Contains(string(b), testToken) {
			t.Fatalf("%s contains the credential", f)
		}
	}

	// A token with fewer scopes than asked for gives a narrower
	// connection; one with none of them gives none.
	p.accountScopes = []string{"issues:read", "admin"}
	second := connectTracker(t, h, "issues:read", "issues:write")
	if !reflect.DeepEqual(second.Scopes, []string{"issues:read"}) || second.ID == first.ID {
		t.Fatalf("narrowed connection = %+v", second)
	}
	mustStatus(t, h, http.MethodPost, "/integrations/connections", `{"provider":"tracker","fields":{"token":"`+testToken+`"},"scopes":["issues:write"]}`, http.StatusBadRequest)
	p.accountScopes = nil

	// Revoking deletes the credential and the connection, and tells the
	// service.
	firstSecret := secretOf(t, srv, first.ID)
	if out := mustStatus(t, h, http.MethodDelete, "/integrations/connections/"+sid(first.ID), "", http.StatusOK); strings.Contains(out, "warning") {
		t.Fatalf("revoke: %s", out)
	}
	if _, err := secrets.Get(ctx, firstSecret); !errors.Is(err, integration.ErrNoSecret) {
		t.Fatalf("the credential is still stored after revoking: %v", err)
	}
	if !reflect.DeepEqual(p.revoked, []string{testCredential}) {
		t.Fatalf("the service was told to revoke %v", p.revoked)
	}
	if list := getIntegrations(t, h).Connections; len(list) != 1 || list[0].ID != second.ID {
		t.Fatalf("connections after revoking = %+v", list)
	}
	mustStatus(t, h, http.MethodDelete, "/integrations/connections/"+sid(first.ID), "", http.StatusNotFound)
	mustStatus(t, h, http.MethodDelete, "/integrations/connections/nope", "", http.StatusNotFound)

	// If the service does not confirm, the connection is revoked here all
	// the same, with a warning that does not repeat the credential.
	p.revokeErr = errors.New("503 while revoking " + testCredential)
	out = mustStatus(t, h, http.MethodDelete, "/integrations/connections/"+sid(second.ID), "", http.StatusOK)
	if !strings.Contains(out, "warning") || strings.Contains(out, testToken) {
		t.Fatalf("revoke with a failing service: %s", out)
	}
	if list := getIntegrations(t, h).Connections; len(list) != 0 {
		t.Fatalf("connections after revoking all = %+v", list)
	}

	// IDs are not reused, so a new connection cannot be given an old
	// one's credential or grants.
	if third := connectTracker(t, h); third.ID <= second.ID {
		t.Fatalf("connection ID %d was reused (last was %d)", third.ID, second.ID)
	}
}

// failingSecrets is a secret store whose writes or deletes fail.
type failingSecrets struct {
	integration.SecretStore
	failSet, failDelete bool
}

func (f *failingSecrets) Set(ctx context.Context, name string, c integration.Credential) error {
	if f.failSet {
		return errors.New("the keychain is locked")
	}
	return f.SecretStore.Set(ctx, name, c)
}

func (f *failingSecrets) Delete(ctx context.Context, name string) error {
	if f.failDelete {
		return errors.New("the keychain is locked")
	}
	return f.SecretStore.Delete(ctx, name)
}

// TestIntegrationSecretStoreFailures: an account is not connected unless
// its credential is stored, and not shown as revoked unless it is deleted.
func TestIntegrationSecretStoreFailures(t *testing.T) {
	p := &fakeProvider{}
	secrets := &failingSecrets{SecretStore: integration.NewMemoryStore(), failSet: true}
	srv := New(nil)
	withIntegrations(t, p, secrets)(srv)
	if err := srv.Restore(context.Background(), filepath.Join(t.TempDir(), "mosso.db"), ""); err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	out := mustStatus(t, h, http.MethodPost, "/integrations/connections", `{"provider":"tracker","fields":{"token":"`+testToken+`"}}`, http.StatusInternalServerError)
	if strings.Contains(out, testToken) || !strings.Contains(out, "was not connected") {
		t.Fatalf("connect with a failing secret store: %s", out)
	}
	if list := getIntegrations(t, h).Connections; len(list) != 0 {
		t.Fatalf("a connection without a credential was kept: %+v", list)
	}

	secrets.failSet = false
	conn := connectTracker(t, h)
	secrets.failDelete = true
	mustStatus(t, h, http.MethodDelete, "/integrations/connections/"+sid(conn.ID), "", http.StatusInternalServerError)
	if list := getIntegrations(t, h).Connections; len(list) != 1 {
		t.Fatalf("the connection disappeared although its credential is still stored: %+v", list)
	}
	if len(p.revoked) != 0 {
		t.Fatalf("the service was told to revoke a connection that was not revoked")
	}
	// Trying again works.
	secrets.failDelete = false
	mustStatus(t, h, http.MethodDelete, "/integrations/connections/"+sid(conn.ID), "", http.StatusOK)
	if list := getIntegrations(t, h).Connections; len(list) != 0 {
		t.Fatalf("connections = %+v", list)
	}
}

// TestIntegrationGrants: a connection is enabled for a section or a
// workspace with some of its scopes; a workspace's grant overrides its
// section's, and removing it follows the section again.
func TestIntegrationGrants(t *testing.T) {
	srv, _, _ := newIntegrationServer(t)
	h := srv.Handler()
	conn := connectTracker(t, h, "issues:read", "issues:write")
	perx := createSection(t, h, map[string]string{"name": "Perx API", "repo": "octo/widgets"})
	other := createSection(t, h, map[string]string{"name": "Other", "repo": "octo/widgets"})
	inPerx := createSectionWorkspace(t, h, `{"section_id":`+sid(perx.ID)+`}`)
	loose := createSectionWorkspace(t, h, `{"repo":"octo/widgets"}`)
	secPath, wsPath, loosePath := "/sections/"+sid(perx.ID), "/workspaces/"+inPerx.Name, "/workspaces/"+loose.Name
	grant := func(path string) string { return path + "/integrations/" + sid(conn.ID) }

	// Nothing is enabled until someone enables it.
	wantAccess(t, access(t, h, secPath, conn.ID).Access, integration.SourceNone)
	wantAccess(t, access(t, h, wsPath, conn.ID).Access, integration.SourceNone)

	// What cannot be granted.
	for name, tc := range map[string]struct {
		path, body string
		status     int
	}{
		"a scope the connection lacks": {grant(secPath), grantBody(t, "issues:read", "admin"), http.StatusBadRequest},
		"enabled without scopes":       {grant(secPath), `{"enabled":true,"scopes":[]}`, http.StatusBadRequest},
		"no enabled":                   {grant(secPath), `{"scopes":["issues:read"]}`, http.StatusBadRequest},
		"not JSON":                     {grant(wsPath), `{`, http.StatusBadRequest},
		"unknown connection":           {secPath + "/integrations/999", grantBody(t, "issues:read"), http.StatusNotFound},
		"unknown section":              {"/sections/999/integrations/" + sid(conn.ID), grantBody(t, "issues:read"), http.StatusNotFound},
		"unknown workspace":            {"/workspaces/mosso-000000000000/integrations/" + sid(conn.ID), grantBody(t, "issues:read"), http.StatusNotFound},
		"unknown workspace connection": {wsPath + "/integrations/999", grantBody(t, "issues:read"), http.StatusNotFound},
	} {
		if rec := do(t, h, http.MethodPost, tc.path, tc.body); rec.Code != tc.status {
			t.Errorf("%s: status = %d, want %d: %s", name, rec.Code, tc.status, rec.Body)
		}
	}
	mustStatus(t, h, http.MethodGet, "/sections/999/integrations", "", http.StatusNotFound)
	mustStatus(t, h, http.MethodGet, "/workspaces/mosso-000000000000/integrations", "", http.StatusNotFound)
	wantAccess(t, access(t, h, secPath, conn.ID).Access, integration.SourceNone)

	// Enabled for the section: its workspaces have it, others do not.
	mustStatus(t, h, http.MethodPost, grant(secPath), grantBody(t, "issues:write", "issues:read"), http.StatusOK)
	wantAccess(t, access(t, h, secPath, conn.ID).Access, integration.SourceSection, "issues:read", "issues:write")
	row := access(t, h, wsPath, conn.ID)
	wantAccess(t, row.Access, integration.SourceSection, "issues:read", "issues:write")
	if row.Section == nil || row.Workspace != nil {
		t.Fatalf("inherited row = %+v", row)
	}
	wantAccess(t, access(t, h, loosePath, conn.ID).Access, integration.SourceNone)
	wantAccess(t, access(t, h, "/sections/"+sid(other.ID), conn.ID).Access, integration.SourceNone)

	// The workspace narrows it, switches it off, and follows the section
	// again.
	mustStatus(t, h, http.MethodPost, grant(wsPath), grantBody(t, "issues:read"), http.StatusOK)
	row = access(t, h, wsPath, conn.ID)
	wantAccess(t, row.Access, integration.SourceWorkspace, "issues:read")
	if row.Section == nil || !row.Section.Enabled || len(row.Section.Scopes) != 2 || row.Workspace == nil {
		t.Fatalf("overridden row = %+v", row)
	}
	mustStatus(t, h, http.MethodPost, grant(wsPath), grantBody(t), http.StatusOK)
	row = access(t, h, wsPath, conn.ID)
	wantAccess(t, row.Access, integration.SourceWorkspace)
	if row.Workspace == nil || row.Workspace.Enabled {
		t.Fatalf("switched off row = %+v", row)
	}
	// The section and its other workspaces are not affected.
	wantAccess(t, access(t, h, secPath, conn.ID).Access, integration.SourceSection, "issues:read", "issues:write")
	mustStatus(t, h, http.MethodDelete, grant(wsPath), "", http.StatusOK)
	wantAccess(t, access(t, h, wsPath, conn.ID).Access, integration.SourceSection, "issues:read", "issues:write")
	mustStatus(t, h, http.MethodDelete, grant(wsPath), "", http.StatusOK) // nothing to remove

	// A workspace without a section (or in one without the integration)
	// can have it on its own.
	mustStatus(t, h, http.MethodPost, grant(loosePath), grantBody(t, "issues:write"), http.StatusOK)
	wantAccess(t, access(t, h, loosePath, conn.ID).Access, integration.SourceWorkspace, "issues:write")

	// Access follows the workspace's current section; its own grant
	// moves with it.
	moveTo(t, h, inPerx.Name, other.ID)
	wantAccess(t, access(t, h, wsPath, conn.ID).Access, integration.SourceNone)
	moveTo(t, h, loose.Name, perx.ID)
	wantAccess(t, access(t, h, loosePath, conn.ID).Access, integration.SourceWorkspace, "issues:write")
	moveTo(t, h, inPerx.Name, perx.ID)
	wantAccess(t, access(t, h, wsPath, conn.ID).Access, integration.SourceSection, "issues:read", "issues:write")

	// Disabling it for the section, and deleting the section, take the
	// access away; duplicating a section does not copy it.
	rec := do(t, h, http.MethodPost, "/sections/"+sid(perx.ID)+"/duplicate", `{}`)
	var dup section
	_ = json.Unmarshal(rec.Body.Bytes(), &dup)
	wantAccess(t, access(t, h, "/sections/"+sid(dup.ID), conn.ID).Access, integration.SourceNone)
	mustStatus(t, h, http.MethodPost, grant(secPath), grantBody(t), http.StatusOK)
	if row := access(t, h, secPath, conn.ID); row.Section != nil || row.Access.Enabled {
		t.Fatalf("disabled section row = %+v", row)
	}
	wantAccess(t, access(t, h, wsPath, conn.ID).Access, integration.SourceNone)
	mustStatus(t, h, http.MethodPost, grant(secPath), grantBody(t, "issues:read"), http.StatusOK)
	mustStatus(t, h, http.MethodDelete, "/sections/"+sid(perx.ID), "", http.StatusNoContent)
	wantAccess(t, access(t, h, wsPath, conn.ID).Access, integration.SourceNone)
	wantAccess(t, access(t, h, loosePath, conn.ID).Access, integration.SourceWorkspace, "issues:write")
	if n := savedRows(t, srv, "integration_grants"); n != 1 {
		t.Fatalf("%d grants are saved; want only the workspace's own", n)
	}

	// Revoking the connection removes every grant of it.
	mustStatus(t, h, http.MethodDelete, "/integrations/connections/"+sid(conn.ID), "", http.StatusOK)
	if n := savedRows(t, srv, "integration_grants"); n != 0 {
		t.Fatalf("%d grants are left after revoking", n)
	}
}

// TestAuthorize: the Authorizer gives a credential only for a scope the
// workspace has, checks again on every call, and never after revocation.
func TestAuthorize(t *testing.T) {
	srv, _, _ := newIntegrationServer(t)
	h := srv.Handler()
	sec := createSection(t, h, map[string]string{"name": "Perx API", "repo": "octo/widgets"})
	ws := createSectionWorkspace(t, h, `{"section_id":`+sid(sec.ID)+`}`)
	sibling := createSectionWorkspace(t, h, `{"section_id":`+sid(sec.ID)+`}`)
	loose := createSectionWorkspace(t, h, `{"repo":"octo/widgets"}`)

	wantDenied(t, srv, ws.Name, "issues:read", "no tracker account is connected")
	conn := connectTracker(t, h, "issues:read", "issues:write")
	secGrant := "/sections/" + sid(sec.ID) + "/integrations/" + sid(conn.ID)
	wsGrant := "/workspaces/" + ws.Name + "/integrations/" + sid(conn.ID)

	// Connected, but enabled nowhere: denied.
	wantDenied(t, srv, ws.Name, "issues:read", "not enabled")

	// Enabled for the section with one scope.
	mustStatus(t, h, http.MethodPost, secGrant, grantBody(t, "issues:read"), http.StatusOK)
	auth := wantAllowed(t, srv, ws.Name, "issues:read", conn.ID)
	if !reflect.DeepEqual(auth.Scopes, []string{"issues:read"}) || auth.Connection.Label != "octocat at example" {
		t.Fatalf("authorization = %+v", auth)
	}
	wantAllowed(t, srv, sibling.Name, "issues:read", conn.ID)
	wantDenied(t, srv, ws.Name, "issues:write", `does not include the scope "issues:write"`)
	wantDenied(t, srv, ws.Name, "admin", "does not include the scope")
	wantDenied(t, srv, ws.Name, "", "no scope")
	wantDenied(t, srv, loose.Name, "issues:read", "not enabled")
	wantDenied(t, srv, "mosso-000000000000", "issues:read", "unknown workspace")
	if _, err := srv.Authorize(context.Background(), integration.Request{Workspace: ws.Name, Provider: "other", Scope: "issues:read"}); !errors.Is(err, integration.ErrDenied) {
		t.Fatalf("unknown provider: %v", err)
	}
	if _, err := srv.Authorize(context.Background(), integration.Request{Workspace: ws.Name, Provider: "tracker", Scope: "issues:read", Connection: conn.ID + 1}); !errors.Is(err, integration.ErrDenied) {
		t.Fatalf("another connection: %v", err)
	}

	// The workspace's override: wider, then off; its sibling keeps the
	// section's.
	mustStatus(t, h, http.MethodPost, wsGrant, grantBody(t, "issues:read", "issues:write"), http.StatusOK)
	wantAllowed(t, srv, ws.Name, "issues:write", conn.ID)
	wantDenied(t, srv, sibling.Name, "issues:write", "does not include the scope")
	mustStatus(t, h, http.MethodPost, wsGrant, grantBody(t), http.StatusOK)
	wantDenied(t, srv, ws.Name, "issues:read", "not enabled")
	wantAllowed(t, srv, sibling.Name, "issues:read", conn.ID)
	mustStatus(t, h, http.MethodDelete, wsGrant, "", http.StatusOK)
	wantAllowed(t, srv, ws.Name, "issues:read", conn.ID)

	// Moving out of the section takes its access away.
	moveTo(t, h, sibling.Name, 0)
	wantDenied(t, srv, sibling.Name, "issues:read", "not enabled")

	// A second connection with the same scope: the caller must choose.
	second := connectTracker(t, h, "issues:read")
	wantAllowed(t, srv, ws.Name, "issues:read", conn.ID) // the second is not enabled here
	mustStatus(t, h, http.MethodPost, "/sections/"+sid(sec.ID)+"/integrations/"+sid(second.ID), grantBody(t, "issues:read"), http.StatusOK)
	wantDenied(t, srv, ws.Name, "issues:read", "several")
	if auth, err := srv.Authorize(context.Background(), integration.Request{Workspace: ws.Name, Provider: "tracker", Scope: "issues:read", Connection: second.ID}); err != nil || auth.Connection.ID != second.ID {
		t.Fatalf("naming the connection: %+v, %v", auth, err)
	}
	mustStatus(t, h, http.MethodDelete, "/integrations/connections/"+sid(second.ID), "", http.StatusOK)
	wantAllowed(t, srv, ws.Name, "issues:read", conn.ID)

	// A credential that went missing from the secret store is a denial
	// that says what to do, not a crash.
	name := secretOf(t, srv, conn.ID)
	if err := srv.secrets.Delete(context.Background(), name); err != nil {
		t.Fatal(err)
	}
	wantDenied(t, srv, ws.Name, "issues:read", "connect the account again")
	if err := srv.secrets.Set(context.Background(), name, testCredential); err != nil {
		t.Fatal(err)
	}
	wantAllowed(t, srv, ws.Name, "issues:read", conn.ID)

	// A terminated workspace has no agent to act for.
	mustStatus(t, h, http.MethodDelete, "/workspaces/"+loose.Name, "", http.StatusNoContent)
	mustStatus(t, h, http.MethodPost, "/workspaces/"+loose.Name+"/integrations/"+sid(conn.ID), grantBody(t, "issues:read"), http.StatusOK)
	wantDenied(t, srv, loose.Name, "issues:read", "terminated")

	// Revoked: denied at once, whatever was granted.
	mustStatus(t, h, http.MethodDelete, "/integrations/connections/"+sid(conn.ID), "", http.StatusOK)
	wantDenied(t, srv, ws.Name, "issues:read", "no tracker account is connected")

	// Connecting the account again does not bring the old grants back.
	connectTracker(t, h, "issues:read")
	wantDenied(t, srv, ws.Name, "issues:read", "not enabled")
}

// TestIntegrationsSurviveRestart: connections, grants and credentials are
// still there after a restart, the credentials in files only their owner
// can read, outside the database.
func TestIntegrationsSurviveRestart(t *testing.T) {
	p := &fakeProvider{}
	fake, api := newFakeVercel(t)
	fake.stdoutFor = fakeRepoSandbox()
	dir := t.TempDir()
	secretsDir := filepath.Join(dir, "secrets")
	key := []byte("0123456789abcdef0123456789abcdef")
	start := func() *Server {
		secrets, err := integration.NewEncryptedFileStore(secretsDir, key)
		if err != nil {
			t.Fatal(err)
		}
		srv := newServerOver(t, fake, api, dir, withIntegrations(t, p, secrets))
		withToken(srv, testClaudeToken, nil)
		withGitHub(t, srv, &fakeGitHubAPI{})
		return srv
	}
	srv := start()
	h := srv.Handler()
	conn := connectTracker(t, h, "issues:read", "issues:write")
	sec := createSection(t, h, map[string]string{"name": "Perx API", "repo": "octo/widgets"})
	ws := createSectionWorkspace(t, h, `{"section_id":`+sid(sec.ID)+`}`)
	mustStatus(t, h, http.MethodPost, "/sections/"+sid(sec.ID)+"/integrations/"+sid(conn.ID), grantBody(t, "issues:read", "issues:write"), http.StatusOK)
	mustStatus(t, h, http.MethodPost, "/workspaces/"+ws.Name+"/integrations/"+sid(conn.ID), grantBody(t, "issues:read"), http.StatusOK)
	name := secretOf(t, srv, conn.ID)
	b, err := os.ReadFile(filepath.Join(secretsDir, name))
	if err != nil || strings.Contains(string(b), testToken) {
		t.Fatalf("credential file: %v; in the clear: %t", err, err == nil)
	}
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	srv = start()
	h = srv.Handler()
	if got := secretOf(t, srv, conn.ID); got != name {
		t.Fatalf("the credential's name changed over the restart: %s, was %s", got, name)
	}
	if list := getIntegrations(t, h).Connections; len(list) != 1 || !reflect.DeepEqual(list[0], conn) {
		t.Fatalf("connections after the restart = %+v, want %+v", list, conn)
	}
	row := access(t, h, "/workspaces/"+ws.Name, conn.ID)
	wantAccess(t, row.Access, integration.SourceWorkspace, "issues:read")
	if row.Section == nil || len(row.Section.Scopes) != 2 {
		t.Fatalf("row after the restart = %+v", row)
	}
	wantAllowed(t, srv, ws.Name, "issues:read", conn.ID)
	wantDenied(t, srv, ws.Name, "issues:write", "does not include the scope")

	mustStatus(t, h, http.MethodDelete, "/integrations/connections/"+sid(conn.ID), "", http.StatusOK)
	if entries, _ := os.ReadDir(secretsDir); len(entries) != 0 {
		t.Fatalf("credential files left after revoking: %v", entries)
	}
}

// TestIntegrationsMigration: a database from before integrations opens
// with its sections and workspaces as they were, and no connections.
func TestIntegrationsMigration(t *testing.T) {
	released := migrations
	defer func() { migrations = released }()
	path := filepath.Join(t.TempDir(), "mosso.db")
	migrations = released[:4]
	st, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`INSERT INTO sections (id, name, created_at, updated_at) VALUES (7, 'Perx API', '2026-05-01T12:00:00.000000Z', '2026-05-01T12:00:00.000000Z');
		INSERT INTO workspaces (id, repo, base, branch, sandbox_id, status, state, created_at, updated_at, section_id)
		VALUES ('mosso-0123456789ab', 'octo/widgets', 'main', 'mosso/x', 'mosso-0123456789ab', 'terminated', '{}', '2026-05-01T12:00:00.000000Z', '2026-05-01T12:00:00.000000Z', 7)`); err != nil {
		t.Fatal(err)
	}
	st.close()

	migrations = released
	srv := New(nil)
	withIntegrations(t, &fakeProvider{}, nil)(srv)
	if err := srv.Restore(context.Background(), path, ""); err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown(context.Background())
	h := srv.Handler()
	if ws := getSectionWorkspace(t, h, "mosso-0123456789ab"); ws.SectionID != 7 {
		t.Fatalf("migrated workspace = %+v", ws)
	}
	if got := getIntegrations(t, h); len(got.Connections) != 0 {
		t.Fatalf("connections after the migration = %+v", got.Connections)
	}
	// The old section and workspace can be given integrations.
	conn := connectTracker(t, h)
	mustStatus(t, h, http.MethodPost, "/sections/7/integrations/"+sid(conn.ID), grantBody(t, "admin"), http.StatusOK)
	wantAccess(t, access(t, h, "/workspaces/mosso-0123456789ab", conn.ID).Access, integration.SourceSection, "admin")
	mustStatus(t, h, http.MethodPost, "/workspaces/mosso-0123456789ab/integrations/"+sid(conn.ID), grantBody(t), http.StatusOK)
	wantAccess(t, access(t, h, "/workspaces/mosso-0123456789ab", conn.ID).Access, integration.SourceWorkspace)
}

// TestCredentialsStayOutOfSandbox: enabling an integration for a
// workspace sends nothing about the credential to its sandbox: not in a
// command, a file or Claude's prompt.
func TestCredentialsStayOutOfSandbox(t *testing.T) {
	srv, fake, _ := newIntegrationServer(t)
	h := srv.Handler()
	conn := connectTracker(t, h)
	sec := createSection(t, h, map[string]string{"name": "Perx API", "repo": "octo/widgets"})
	mustStatus(t, h, http.MethodPost, "/sections/"+sid(sec.ID)+"/integrations/"+sid(conn.ID), grantBody(t, "issues:read", "issues:write", "admin"), http.StatusOK)
	ws := createSectionWorkspace(t, h, `{"section_id":`+sid(sec.ID)+`}`)
	mustStatus(t, h, http.MethodPost, "/workspaces/"+ws.Name+"/integrations/"+sid(conn.ID), grantBody(t, "issues:read"), http.StatusOK)
	wantAllowed(t, srv, ws.Name, "issues:read", conn.ID)
	mustStatus(t, h, http.MethodPost, "/workspaces/"+ws.Name+"/claude/messages", `{"prompt":"List the open issues"}`, http.StatusOK)

	fake.mu.Lock()
	cmds, _ := json.Marshal(fake.cmds)
	sent := string(cmds)
	for _, files := range fake.files {
		for path, b := range files {
			sent += "\n" + path + "\n" + string(b)
		}
	}
	fake.mu.Unlock()
	fake.claude.mu.Lock()
	tasks, _ := json.Marshal(fake.claude.tasks)
	fake.claude.mu.Unlock()
	sent += string(tasks)
	if len(fake.cmds) == 0 || len(fake.claude.tasks) == 0 {
		t.Fatal("nothing was sent to the sandbox: the test checks nothing")
	}
	if strings.Contains(sent, testToken) {
		t.Fatal("the credential was sent to the sandbox")
	}
	if body := do(t, h, http.MethodGet, "/workspaces/"+ws.Name, "").Body.String(); strings.Contains(body, testToken) {
		t.Fatal("the workspace's API response contains the credential")
	}
}

// countingSecrets is a secret store that records what is stored in it,
// and can hold up Set to test what happens meanwhile.
type countingSecrets struct {
	mu     sync.Mutex
	stored map[string]integration.Credential
	// inSet, if set, is sent to when a Set starts, which then waits for
	// release to be closed.
	inSet    chan struct{}
	release  chan struct{}
	notReady error
}

func newCountingSecrets() *countingSecrets {
	return &countingSecrets{stored: map[string]integration.Credential{}}
}

func (c *countingSecrets) Describe() string { return "the test's secret store" }
func (c *countingSecrets) Ready() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.notReady
}

func (c *countingSecrets) Get(_ context.Context, name string) (integration.Credential, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.notReady != nil {
		return "", c.notReady
	}
	cred, ok := c.stored[name]
	if !ok {
		return "", integration.ErrNoSecret
	}
	return cred, nil
}

func (c *countingSecrets) Set(_ context.Context, name string, cred integration.Credential) error {
	c.mu.Lock()
	inSet, release, notReady := c.inSet, c.release, c.notReady
	c.mu.Unlock()
	if notReady != nil {
		return notReady
	}
	if inSet != nil {
		inSet <- struct{}{}
		<-release
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stored[name] = cred
	return nil
}

func (c *countingSecrets) Delete(_ context.Context, name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.stored, name)
	return nil
}

func (c *countingSecrets) names() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for name := range c.stored {
		out = append(out, name)
	}
	return out
}

// integrationsOnly returns a server with the fake provider over the
// secret store and a new database: enough for connections.
func integrationsOnly(t *testing.T, secrets integration.SecretStore) (*Server, *fakeProvider) {
	t.Helper()
	p := &fakeProvider{}
	srv := New(nil)
	withIntegrations(t, p, secrets)(srv)
	if err := srv.Restore(context.Background(), filepath.Join(t.TempDir(), "mosso.db"), ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Shutdown(context.Background()) })
	return srv, p
}

// TestRevokeDuringConnectLeavesNoCredential: a connection revoked while it
// is still being made (its row is saved, its credential not yet stored)
// is revoked after it is complete, so the credential is deleted with it
// instead of being stored for a connection that no longer exists.
func TestRevokeDuringConnectLeavesNoCredential(t *testing.T) {
	secrets := newCountingSecrets()
	secrets.inSet, secrets.release = make(chan struct{}), make(chan struct{})
	srv, _ := integrationsOnly(t, secrets)
	h := srv.Handler()

	connected := make(chan int, 1)
	go func() {
		rec := do(t, h, http.MethodPost, "/integrations/connections", `{"provider":"tracker","fields":{"token":"`+testToken+`"}}`)
		connected <- rec.Code
	}()
	<-secrets.inSet // the row is saved; the credential is about to be
	list := getIntegrations(t, h).Connections
	if len(list) != 1 {
		t.Fatalf("connections while connecting = %+v", list)
	}
	revoked := make(chan int, 1)
	go func() {
		revoked <- do(t, h, http.MethodDelete, "/integrations/connections/"+sid(list[0].ID), "").Code
	}()
	// Authorizing waits too, rather than finding a connection without
	// its credential.
	authorized := make(chan error, 1)
	go func() {
		_, err := authorize(srv, "mosso-000000000000", "issues:read")
		authorized <- err
	}()
	select {
	case code := <-revoked:
		t.Fatalf("the revocation finished (status %d) while the connection was still being made", code)
	case err := <-authorized:
		t.Fatalf("Authorize finished (%v) while the connection was still being made", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(secrets.release)
	if code := <-connected; code != http.StatusCreated {
		t.Fatalf("connect: status = %d", code)
	}
	if code := <-revoked; code != http.StatusOK {
		t.Fatalf("revoke: status = %d", code)
	}
	if err := <-authorized; !errors.Is(err, integration.ErrDenied) {
		t.Fatalf("Authorize: %v", err)
	}
	if names := secrets.names(); len(names) != 0 {
		t.Fatalf("credentials left without a connection: %v", names)
	}
	if list := getIntegrations(t, h).Connections; len(list) != 0 {
		t.Fatalf("connections = %+v", list)
	}
}

// TestConcurrentConnectAndRevoke: whatever order connections are made and
// revoked in, each stored credential belongs to exactly one connection.
func TestConcurrentConnectAndRevoke(t *testing.T) {
	secrets := newCountingSecrets()
	srv, _ := integrationsOnly(t, secrets)
	h := srv.Handler()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := do(t, h, http.MethodPost, "/integrations/connections", `{"provider":"tracker","fields":{"token":"`+testToken+`"}}`)
			var conn integration.Connection
			if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &conn) != nil {
				t.Errorf("connect: status = %d: %s", rec.Code, rec.Body)
				return
			}
			// Two revocations of the same connection, and of half of them.
			if i%2 == 0 {
				var both sync.WaitGroup
				for j := 0; j < 2; j++ {
					both.Add(1)
					go func() {
						defer both.Done()
						if code := do(t, h, http.MethodDelete, "/integrations/connections/"+sid(conn.ID), "").Code; code != http.StatusOK && code != http.StatusNotFound {
							t.Errorf("revoke: status = %d", code)
						}
					}()
				}
				both.Wait()
			}
		}()
	}
	wg.Wait()
	left := getIntegrations(t, h).Connections
	want := map[string]bool{}
	for _, conn := range left {
		want[secretOf(t, srv, conn.ID)] = true
	}
	names := secrets.names()
	if len(left) != 4 || len(want) != 4 || len(names) != 4 {
		t.Fatalf("%d connections with %d distinct credentials, %d credentials stored; want 4 of each", len(left), len(want), len(names))
	}
	for _, name := range names {
		if !want[name] {
			t.Fatalf("the credential %s belongs to no connection", name)
		}
	}
}

// TestCredentialsOfTwoDatabasesDoNotCollide: two Mossos with their own
// databases and one secret store (two installations of one macOS user
// share the Keychain) give their connections the same row IDs, but store
// their credentials under names of their own.
func TestCredentialsOfTwoDatabasesDoNotCollide(t *testing.T) {
	secrets := newCountingSecrets()
	a, _ := integrationsOnly(t, secrets)
	b, _ := integrationsOnly(t, secrets)
	connA := connectTracker(t, a.Handler())
	rec := do(t, b.Handler(), http.MethodPost, "/integrations/connections", `{"provider":"tracker","fields":{"token":"tracker-token-of-the-other-one"}}`)
	var connB integration.Connection
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &connB) != nil {
		t.Fatalf("connect: status = %d: %s", rec.Code, rec.Body)
	}
	if connA.ID != connB.ID {
		t.Fatalf("the test needs the same row ID in both databases: %d and %d", connA.ID, connB.ID)
	}
	nameA, nameB := secretOf(t, a, connA.ID), secretOf(t, b, connB.ID)
	if nameA == nameB {
		t.Fatalf("both databases store their credential as %s", nameA)
	}
	ctx := context.Background()
	if cred, _ := secrets.Get(ctx, nameA); cred.Reveal() != testCredential {
		t.Fatal("the first database's credential was overwritten")
	}
	// Revoking in one leaves the other's credential alone.
	mustStatus(t, b.Handler(), http.MethodDelete, "/integrations/connections/"+sid(connB.ID), "", http.StatusOK)
	if cred, err := secrets.Get(ctx, nameA); err != nil || cred.Reveal() != testCredential {
		t.Fatalf("revoking in one database deleted the other's credential: %v", err)
	}
	if _, err := secrets.Get(ctx, nameB); !errors.Is(err, integration.ErrNoSecret) {
		t.Fatalf("the revoked credential is still stored: %v", err)
	}
}

// TestNoPlaintextFallback: without an encryption key nothing is
// connected, the provider is not even asked, and Settings is told why;
// what is already connected cannot be used but can still be revoked.
func TestNoPlaintextFallback(t *testing.T) {
	secrets := newCountingSecrets()
	srv, p := integrationsOnly(t, secrets)
	h := srv.Handler()
	conn := connectTracker(t, h)
	name := secretOf(t, srv, conn.ID)

	secrets.mu.Lock()
	secrets.notReady = integration.ErrNoKey
	secrets.mu.Unlock()
	before := len(p.connects)
	out := mustStatus(t, h, http.MethodPost, "/integrations/connections", `{"provider":"tracker","fields":{"token":"`+testToken+`"}}`, http.StatusServiceUnavailable)
	if !strings.Contains(out, integration.EnvSecretsKey) || strings.Contains(out, testToken) {
		t.Fatalf("connect without a key: %s", out)
	}
	if len(p.connects) != before {
		t.Fatal("the provider was given a credential that could not be stored")
	}
	got := getIntegrations(t, h)
	if !strings.Contains(got.StorageError, integration.EnvSecretsKey) || len(got.Connections) != 1 {
		t.Fatalf("integrations without a key = %+v", got)
	}
	mustStatus(t, h, http.MethodDelete, "/integrations/connections/"+sid(conn.ID), "", http.StatusOK)
	if _, ok := secrets.stored[name]; ok {
		t.Fatal("revoking without a key left the credential stored")
	}
}

// TestUnreadableCredentialIsRefused: a credential stored under another
// key is refused with what to do about it, never used or shown.
func TestUnreadableCredentialIsRefused(t *testing.T) {
	fake, api := newFakeVercel(t)
	fake.stdoutFor = fakeRepoSandbox()
	dir := t.TempDir()
	start := func(key string) *Server {
		secrets, err := integration.NewEncryptedFileStore(filepath.Join(dir, "secrets"), []byte(key))
		if err != nil {
			t.Fatal(err)
		}
		srv := newServerOver(t, fake, api, dir, withIntegrations(t, &fakeProvider{}, secrets))
		withToken(srv, testClaudeToken, nil)
		withGitHub(t, srv, &fakeGitHubAPI{})
		return srv
	}
	srv := start("0123456789abcdef0123456789abcdef")
	h := srv.Handler()
	conn := connectTracker(t, h)
	ws := createSectionWorkspace(t, h, `{"repo":"octo/widgets"}`)
	mustStatus(t, h, http.MethodPost, "/workspaces/"+ws.Name+"/integrations/"+sid(conn.ID), grantBody(t, "issues:read"), http.StatusOK)
	wantAllowed(t, srv, ws.Name, "issues:read", conn.ID)
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	srv = start("another-key-another-key-another!")
	wantDenied(t, srv, ws.Name, "issues:read", "cannot be decrypted")
	// It can still be revoked.
	mustStatus(t, srv.Handler(), http.MethodDelete, "/integrations/connections/"+sid(conn.ID), "", http.StatusOK)
	if entries, _ := os.ReadDir(filepath.Join(dir, "secrets")); len(entries) != 0 {
		t.Fatalf("credential files left after revoking: %v", entries)
	}
}

// TestConnectionsFromBeforeSecretIDs: a connection saved before
// credentials had identifiers of their own has no credential that can be
// found: it is refused, not looked up under its row ID, and can be
// revoked.
func TestConnectionsFromBeforeSecretIDs(t *testing.T) {
	released := migrations
	defer func() { migrations = released }()
	path := filepath.Join(t.TempDir(), "mosso.db")
	migrations = released[:5]
	st, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`INSERT INTO integration_connections (provider, label, scopes, created_at) VALUES ('tracker', 'old', '["issues:read"]', '2026-05-01T12:00:00.000000Z');
		INSERT INTO workspaces (id, repo, base, branch, sandbox_id, status, state, created_at, updated_at)
		VALUES ('mosso-0123456789ab', 'octo/widgets', 'main', 'mosso/x', 'mosso-0123456789ab', 'stopped', '{}', '2026-05-01T12:00:00.000000Z', '2026-05-01T12:00:00.000000Z');
		INSERT INTO integration_grants (connection_id, workspace_id, enabled, scopes, updated_at) VALUES (1, 'mosso-0123456789ab', 1, '["issues:read"]', '2026-05-01T12:00:00.000000Z')`); err != nil {
		t.Fatal(err)
	}
	st.close()

	migrations = released
	secrets := newCountingSecrets()
	// What the old naming would have found.
	secrets.stored["integration-1"] = "someone-elses"
	srv := New(nil)
	withIntegrations(t, &fakeProvider{}, secrets)(srv)
	if err := srv.Restore(context.Background(), path, ""); err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown(context.Background())
	wantDenied(t, srv, "mosso-0123456789ab", "issues:read", "connect the account again")
	mustStatus(t, srv.Handler(), http.MethodDelete, "/integrations/connections/1", "", http.StatusOK)
	if _, ok := secrets.stored["integration-1"]; !ok {
		t.Fatal("revoking deleted a credential named after the row ID, which is not this connection's")
	}
	// New connections in the migrated database get identifiers.
	secretOf(t, srv, connectTracker(t, srv.Handler()).ID)
}
