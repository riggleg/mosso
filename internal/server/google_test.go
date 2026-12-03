package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/riggleg/mosso/internal/google"
	"github.com/riggleg/mosso/internal/google/googletest"
	"github.com/riggleg/mosso/internal/integration"
	"github.com/riggleg/mosso/internal/worker"
)

// withGoogle gives a server the Google provider over a fake Google, and a
// secret store in memory.
func withGoogle(t *testing.T, g *googletest.Fake) func(*Server) {
	return func(srv *Server) {
		if srv.secrets == nil {
			srv.secrets = integration.NewMemoryStore()
		}
		if err := srv.RegisterProvider(google.New(srv, g.Config())); err != nil {
			t.Fatal(err)
		}
	}
}

// googleOnly returns a server with the Google provider and a database:
// enough to connect accounts and select files.
func googleOnly(t *testing.T) (*Server, *googletest.Fake) {
	t.Helper()
	g := googletest.New(t)
	srv := New(nil)
	withGoogle(t, g)(srv)
	if err := srv.Restore(context.Background(), filepath.Join(t.TempDir(), "mosso.db"), ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Shutdown(context.Background()) })
	return srv, g
}

// startGoogle starts the sign-in and visits Google's consent page; it
// returns what the consent URL asked for.
func startGoogle(t *testing.T, h http.Handler, g *googletest.Fake, scopes ...string) url.Values {
	t.Helper()
	body := mustStatus(t, h, http.MethodPost, "/integrations/oauth/start", mustJSON(t, map[string]any{"provider": "google", "scopes": scopes}), http.StatusOK)
	var out struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil || !strings.HasPrefix(out.URL, g.Server.URL+"/auth?") {
		t.Fatalf("start: %s", body)
	}
	return g.Consent(t, out.URL)
}

// callback is Google sending the browser back; it returns where Mosso
// sends it next.
func callback(t *testing.T, h http.Handler, query url.Values) url.Values {
	t.Helper()
	rec := do(t, h, http.MethodGet, "/integrations/oauth/callback?"+query.Encode(), "")
	loc, err := url.Parse(rec.Header().Get("Location"))
	if rec.Code != http.StatusSeeOther || err != nil || loc.Path != "/" || loc.Host != "" {
		t.Fatalf("callback: status %d, Location %q", rec.Code, rec.Header().Get("Location"))
	}
	return loc.Query()
}

// connectGoogle connects the fake Google account with the scopes.
func connectGoogle(t *testing.T, h http.Handler, g *googletest.Fake, scopes ...string) integration.Connection {
	t.Helper()
	q := startGoogle(t, h, g, scopes...)
	back := callback(t, h, url.Values{"state": {q.Get("state")}, "code": {googletest.Code}})
	if back.Get("integration_connected") != "Google · "+googletest.Email {
		t.Fatalf("after the sign-in: %v", back)
	}
	conns := getIntegrations(t, h).Connections
	conn := conns[len(conns)-1]
	if back.Get("integration_connection") != sid(conn.ID) {
		t.Fatalf("after the sign-in: %v, want connection %d", back, conn.ID)
	}
	return conn
}

// noTokens fails if text contains one of the fake Google's tokens or the
// OAuth client's secret.
func noTokens(t *testing.T, g *googletest.Fake, what, text string) {
	t.Helper()
	tokens := g.Tokens()
	if len(tokens) == 0 {
		t.Fatal("no tokens to look for: the check checks nothing")
	}
	for _, tok := range append(tokens, googletest.ClientSecret, googletest.Code) {
		if strings.Contains(text, tok) {
			t.Fatalf("%s contains a credential (%.12s…)", what, tok)
		}
	}
}

// TestGoogleOAuth: a Google account is connected by a browser round trip.
// Only a callback this Mosso started, once, in time, connects anything;
// what is stored is the refresh token, in the secret store only.
func TestGoogleOAuth(t *testing.T) {
	srv, g := googleOnly(t)
	h := srv.Handler()

	got := getIntegrations(t, h)
	if len(got.Providers) != 1 || !got.Providers[0].OAuth || !got.Providers[0].Resources || got.Providers[0].Unavailable != "" {
		t.Fatalf("providers = %+v", got.Providers)
	}
	// Not with pasted fields, and only with scopes it has.
	mustStatus(t, h, http.MethodPost, "/integrations/connections", `{"provider":"google","fields":{}}`, http.StatusBadRequest)
	mustStatus(t, h, http.MethodPost, "/integrations/oauth/start", `{"provider":"google","scopes":["admin"]}`, http.StatusBadRequest)
	mustStatus(t, h, http.MethodPost, "/integrations/oauth/start", `{"provider":"google","scopes":[]}`, http.StatusBadRequest)
	mustStatus(t, h, http.MethodPost, "/integrations/oauth/start", `{"provider":"tracker"}`, http.StatusBadRequest)

	q := startGoogle(t, h, g, google.ScopeRead)
	if q.Get("redirect_uri") != "http://127.0.0.1:8080/integrations/oauth/callback" || q.Get("scope") != "https://www.googleapis.com/auth/drive.readonly" || len(q.Get("state")) < 40 || len(q.Get("code_challenge")) < 40 {
		t.Fatalf("consent URL asks for %v", q)
	}
	state := q.Get("state")

	// A callback with a state this Mosso did not make connects nothing,
	// and neither does a refusal on Google's page.
	for _, bad := range []url.Values{
		{"state": {"made-up"}, "code": {googletest.Code}},
		{"code": {googletest.Code}},
		{},
	} {
		if back := callback(t, h, bad); !strings.Contains(back.Get("integration_error"), "not started from this Mosso") {
			t.Fatalf("callback %v: %v", bad, back)
		}
	}
	denied := startGoogle(t, h, g, google.ScopeRead)
	if back := callback(t, h, url.Values{"state": {denied.Get("state")}, "error": {"access_denied"}}); !strings.Contains(back.Get("integration_error"), "did not give Mosso access") {
		t.Fatalf("after a refusal: %v", back)
	}
	// The refusal used its state up.
	if back := callback(t, h, url.Values{"state": {denied.Get("state")}, "code": {googletest.Code}}); back.Get("integration_error") == "" {
		t.Fatalf("a state was accepted twice: %v", back)
	}
	// A wrong code: Google refuses, and the message repeats no secret.
	wrong := startGoogle(t, h, g, google.ScopeRead)
	back := callback(t, h, url.Values{"state": {wrong.Get("state")}, "code": {"wrong-code-12345"}})
	if msg := back.Get("integration_error"); !strings.Contains(msg, "could not connect") || strings.Contains(msg, "wrong-code-12345") {
		t.Fatalf("a wrong code: %v", back)
	}
	// Too late.
	late := startGoogle(t, h, g, google.ScopeRead)
	srv.mu.Lock()
	flow := srv.oauth[late.Get("state")]
	flow.expires = time.Now().Add(-time.Second)
	srv.oauth[late.Get("state")] = flow
	srv.mu.Unlock()
	if back := callback(t, h, url.Values{"state": {late.Get("state")}, "code": {googletest.Code}}); !strings.Contains(back.Get("integration_error"), "took too long") {
		t.Fatalf("an expired sign-in: %v", back)
	}
	if n := len(getIntegrations(t, h).Connections); n != 0 {
		t.Fatalf("%d connections after callbacks that must connect nothing", n)
	}

	// The real one, started first and still valid.
	rec := do(t, h, http.MethodGet, "/integrations/oauth/callback?"+url.Values{"state": {state}, "code": {googletest.Code}}.Encode(), "")
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "integration_connected=") {
		t.Fatalf("callback: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	noTokens(t, g, "the callback's answer", rec.Header().Get("Location")+rec.Body.String())
	conns := getIntegrations(t, h).Connections
	if len(conns) != 1 || conns[0].Provider != "google" || conns[0].Label != googletest.Email || strings.Join(conns[0].Scopes, ",") != google.ScopeRead {
		t.Fatalf("connections = %+v", conns)
	}
	// Once.
	if back := callback(t, h, url.Values{"state": {state}, "code": {googletest.Code}}); back.Get("integration_error") == "" || len(getIntegrations(t, h).Connections) != 1 {
		t.Fatalf("the callback connected twice: %v", back)
	}
	// The refresh token is in the secret store, and nowhere in the API.
	cred, err := srv.secrets.Get(context.Background(), secretOf(t, srv, conns[0].ID))
	if err != nil || !strings.Contains(cred.Reveal(), "refresh-token") {
		t.Fatalf("stored credential: %v", err)
	}
	noTokens(t, g, "GET /integrations", do(t, h, http.MethodGet, "/integrations", "").Body.String())

	// Asking for write access, when Google only grants reading, gives a
	// read-only connection.
	g.Granted = "https://www.googleapis.com/auth/drive.readonly"
	if c := connectGoogle(t, h, g, google.ScopeRead, google.ScopeWrite); strings.Join(c.Scopes, ",") != google.ScopeRead {
		t.Fatalf("scopes = %v", c.Scopes)
	}
	g.Granted = ""

	// Revoking tells Google.
	for _, c := range getIntegrations(t, h).Connections {
		mustStatus(t, h, http.MethodDelete, "/integrations/connections/"+sid(c.ID), "", http.StatusOK)
	}
	if n := len(g.Tokens()); n != 0 {
		t.Fatalf("%d of Google's tokens are still valid after revoking", n)
	}

	// Without an OAuth client the provider says what is missing.
	bare := New(nil)
	bare.secrets = integration.NewMemoryStore()
	if err := bare.RegisterProvider(google.New(bare, google.Config{})); err != nil {
		t.Fatal(err)
	}
	if err := bare.Restore(context.Background(), filepath.Join(t.TempDir(), "mosso.db"), ""); err != nil {
		t.Fatal(err)
	}
	defer bare.Shutdown(context.Background())
	if p := getIntegrations(t, bare.Handler()).Providers[0]; !strings.Contains(p.Unavailable, google.EnvClientID) {
		t.Fatalf("unconfigured provider = %+v", p)
	}
	mustStatus(t, bare.Handler(), http.MethodPost, "/integrations/oauth/start", `{"provider":"google"}`, http.StatusServiceUnavailable)
}

// TestOAuthNeedsStorage: nobody is sent to Google while credentials
// cannot be stored.
func TestOAuthNeedsStorage(t *testing.T) {
	g := googletest.New(t)
	secrets := newCountingSecrets()
	secrets.notReady = integration.ErrNoKey
	srv := New(nil)
	srv.secrets = secrets
	withGoogle(t, g)(srv)
	if err := srv.Restore(context.Background(), filepath.Join(t.TempDir(), "mosso.db"), ""); err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown(context.Background())
	if out := mustStatus(t, srv.Handler(), http.MethodPost, "/integrations/oauth/start", `{"provider":"google"}`, http.StatusServiceUnavailable); !strings.Contains(out, integration.EnvSecretsKey) {
		t.Fatalf("start without a key: %s", out)
	}
}

// filesGrant is the body of a grant with the scopes (reading, and writing
// too if write) and the files given: pairs of a file ID and its access.
func filesGrant(t *testing.T, write bool, files ...string) string {
	t.Helper()
	scopes := []string{google.ScopeRead}
	if write {
		scopes = append(scopes, google.ScopeWrite)
	}
	res := []integration.ResourceGrant{}
	for i := 0; i+1 < len(files); i += 2 {
		res = append(res, integration.ResourceGrant{ID: files[i], Access: files[i+1]})
	}
	return mustJSON(t, map[string]any{"enabled": true, "scopes": scopes, "resources": res})
}

type testResources struct {
	Resources []integration.Resource `json:"resources"`
	Results   []integration.Resource `json:"results"`
}

func resourcesOf(t *testing.T, body string) []integration.Resource {
	t.Helper()
	var out testResources
	if err := json.Unmarshal([]byte(body), &out); err != nil || out.Resources == nil {
		t.Fatalf("resources: %s", body)
	}
	return out.Resources
}

// selectFile selects a file for a connection.
func selectFile(t *testing.T, h http.Handler, conn integration.Connection, ref, access string) []integration.Resource {
	t.Helper()
	return resourcesOf(t, mustStatus(t, h, http.MethodPost, "/integrations/connections/"+sid(conn.ID)+"/resources", mustJSON(t, map[string]string{"ref": ref, "access": access}), http.StatusOK))
}

// TestConnectionResources: the user selects the files of a connection,
// read-only or read/write; Authorize hands exactly those to the provider.
func TestConnectionResources(t *testing.T) {
	g := googletest.New(t)
	fakeV, api := newFakeVercel(t)
	tracker := &fakeProvider{}
	dir := t.TempDir()
	srv := newServerOver(t, fakeV, api, dir, withIntegrations(t, tracker, nil), withGoogle(t, g))
	withToken(srv, testClaudeToken, nil)
	withGitHub(t, srv, &fakeGitHubAPI{})
	fakeV.stdoutFor = fakeRepoSandbox()
	h := srv.Handler()
	conn := connectGoogle(t, h, g, google.ScopeRead, google.ScopeWrite)
	base := "/integrations/connections/" + sid(conn.ID) + "/resources"

	if list := resourcesOf(t, mustStatus(t, h, http.MethodGet, base, "", http.StatusOK)); len(list) != 0 {
		t.Fatalf("a new connection has resources: %+v", list)
	}
	// Searching selects nothing.
	var found testResources
	_ = json.Unmarshal([]byte(mustStatus(t, h, http.MethodGet, base+"/search?q=budget", "", http.StatusOK)), &found)
	if len(found.Results) != 1 || found.Results[0].ID != "sheet-budget-0001" || found.Results[0].Name != "Budget" || found.Results[0].Access != "" {
		t.Fatalf("search = %+v", found.Results)
	}
	if list := resourcesOf(t, mustStatus(t, h, http.MethodGet, base, "", http.StatusOK)); len(list) != 0 {
		t.Fatalf("searching selected %+v", list)
	}

	// By link, read-only unless said otherwise.
	list := selectFile(t, h, conn, "https://docs.google.com/spreadsheets/d/sheet-budget-0001/edit#gid=0", "")
	if len(list) != 1 || list[0].ID != "sheet-budget-0001" || list[0].Name != "Budget" || list[0].Kind != "spreadsheet" || list[0].Access != integration.AccessRead {
		t.Fatalf("resources = %+v", list)
	}
	list = selectFile(t, h, conn, "file-notes-000001", integration.AccessWrite)
	if len(list) != 2 || list[1].Name != "notes.txt" || list[1].Access != integration.AccessWrite {
		t.Fatalf("resources = %+v", list)
	}
	// Selecting again only changes the access; so does PATCH.
	if list = selectFile(t, h, conn, "sheet-budget-0001", integration.AccessWrite); len(list) != 2 || list[0].Access != integration.AccessWrite {
		t.Fatalf("resources = %+v", list)
	}
	list = resourcesOf(t, mustStatus(t, h, http.MethodPatch, base+"/sheet-budget-0001", `{"access":"read"}`, http.StatusOK))
	if list[0].Access != integration.AccessRead {
		t.Fatalf("resources = %+v", list)
	}

	// What cannot be selected.
	mustStatus(t, h, http.MethodPost, base, `{"ref":"","access":"read"}`, http.StatusBadRequest)
	mustStatus(t, h, http.MethodPost, base, `{"ref":"sheet-budget-0001","access":"admin"}`, http.StatusBadRequest)
	mustStatus(t, h, http.MethodPost, base, `{"ref":"https://evil.example/d/sheet-budget-0001"}`, http.StatusBadGateway)
	if body := mustStatus(t, h, http.MethodPost, base, `{"ref":"https://drive.google.com/drive/folders/folder-stuff-0001"}`, http.StatusBadGateway); !strings.Contains(body, "folder") {
		t.Fatalf("selecting a folder: %s", body)
	}
	mustStatus(t, h, http.MethodPost, base, `{"ref":"does-not-exist-01"}`, http.StatusBadGateway)
	mustStatus(t, h, http.MethodPatch, base+"/file-secret-00001", `{"access":"write"}`, http.StatusNotFound)
	mustStatus(t, h, http.MethodPatch, base+"/sheet-budget-0001", `{"access":"all"}`, http.StatusBadRequest)
	mustStatus(t, h, http.MethodDelete, base+"/file-secret-00001", "", http.StatusNotFound)
	mustStatus(t, h, http.MethodGet, "/integrations/connections/999/resources", "", http.StatusNotFound)
	other := connectTracker(t, h)
	mustStatus(t, h, http.MethodGet, "/integrations/connections/"+sid(other.ID)+"/resources", "", http.StatusBadRequest)
	mustStatus(t, h, http.MethodPost, "/integrations/connections/"+sid(other.ID)+"/resources", `{"ref":"sheet-budget-0001"}`, http.StatusBadRequest)
	if list = resourcesOf(t, mustStatus(t, h, http.MethodGet, base, "", http.StatusOK)); len(list) != 2 {
		t.Fatalf("resources after refused requests = %+v", list)
	}
	noTokens(t, g, "the resources API", mustStatus(t, h, http.MethodGet, base, "", http.StatusOK)+mustStatus(t, h, http.MethodGet, base+"/search", "", http.StatusOK))

	// Selecting a file gives it to nobody: a grant without files reaches
	// none, and a grant gives only what it names, within the selection.
	ws := createTestWorkspace(t, srv)
	wsGrant := "/workspaces/" + ws.Name + "/integrations/" + sid(conn.ID)
	authz := func() *integration.Authorization {
		t.Helper()
		a, err := srv.Authorize(context.Background(), integration.Request{Workspace: ws.Name, Provider: "google", Scope: google.ScopeRead})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	mustStatus(t, h, http.MethodPost, wsGrant, grantBody(t, google.ScopeRead, google.ScopeWrite), http.StatusOK)
	if a := authz(); len(a.Resources) != 0 {
		t.Fatalf("a grant that names no file gives %+v", a.Resources)
	}
	row := access(t, h, "/workspaces/"+ws.Name, conn.ID)
	if len(row.Resources) != 2 || len(row.Access.Resources) != 0 || row.Workspace.Resources == nil {
		t.Fatalf("row = %+v", row)
	}
	// Not more than the connection has: Budget is read-only there, and
	// Salaries is not selected at all.
	for _, bad := range []string{
		filesGrant(t, true, "sheet-budget-0001", "write"),
		filesGrant(t, true, "file-secret-00001", "read"),
		filesGrant(t, true, "file-notes-000001", "admin"),
		filesGrant(t, true, "file-notes-000001", "read", "file-notes-000001", "write"),
	} {
		mustStatus(t, h, http.MethodPost, wsGrant, bad, http.StatusBadRequest)
	}
	if a := authz(); len(a.Resources) != 0 {
		t.Fatalf("refused grants gave %+v", a.Resources)
	}
	mustStatus(t, h, http.MethodPost, wsGrant, filesGrant(t, true, "sheet-budget-0001", "read", "file-notes-000001", "write"), http.StatusOK)
	a := authz()
	if len(a.Resources) != 2 {
		t.Fatalf("authorized resources = %+v", a.Resources)
	}
	if _, err := a.Resource("sheet-budget-0001", false); err != nil {
		t.Fatal(err)
	}
	for id, write := range map[string]bool{"sheet-budget-0001": true, "file-secret-00001": false, "": false} {
		if _, err := a.Resource(id, write); !errors.Is(err, integration.ErrDenied) {
			t.Fatalf("Resource(%q, %t) = %v, want a denial", id, write, err)
		}
	}
	if _, err := a.Resource("file-notes-000001", true); err != nil {
		t.Fatal(err)
	}
	row = access(t, h, "/workspaces/"+ws.Name, conn.ID)
	if len(row.Access.Resources) != 2 || row.Access.Resources[0] != (integration.ResourceGrant{ID: "sheet-budget-0001", Access: "read"}) || row.Access.Resources[1].Access != "write" {
		t.Fatalf("access = %+v", row.Access)
	}
	// A provider without resources has none to give.
	mustStatus(t, h, http.MethodPost, "/workspaces/"+ws.Name+"/integrations/"+sid(other.ID), mustJSON(t, map[string]any{"enabled": true, "scopes": []string{"issues:read"}, "resources": []integration.ResourceGrant{{ID: "sheet-budget-0001", Access: "read"}}}), http.StatusBadRequest)
	// The tracker connection has none of them.
	mustStatus(t, h, http.MethodPost, "/workspaces/"+ws.Name+"/integrations/"+sid(other.ID), grantBody(t, "issues:read"), http.StatusOK)
	if ta, err := srv.Authorize(context.Background(), integration.Request{Workspace: ws.Name, Provider: "tracker", Scope: "issues:read"}); err != nil || len(ta.Resources) != 0 {
		t.Fatalf("another connection's resources = %+v, %v", ta, err)
	}
	list = resourcesOf(t, mustStatus(t, h, http.MethodDelete, base+"/file-notes-000001", "", http.StatusOK))
	if len(list) != 1 || len(authz().Resources) != 1 {
		t.Fatalf("after unselecting: %+v", list)
	}

	// The selection survives a restart, and goes with the connection.
	srv.Shutdown(context.Background())
	srv2 := newServerOver(t, fakeV, api, dir, withIntegrations(t, &fakeProvider{}, srv.secrets), withGoogle(t, g))
	if list = resourcesOf(t, mustStatus(t, srv2.Handler(), http.MethodGet, base, "", http.StatusOK)); len(list) != 1 || list[0].ID != "sheet-budget-0001" {
		t.Fatalf("resources after a restart = %+v", list)
	}
	mustStatus(t, srv2.Handler(), http.MethodDelete, "/integrations/connections/"+sid(conn.ID), "", http.StatusOK)
	mustStatus(t, srv2.Handler(), http.MethodGet, base, "", http.StatusNotFound)
	var n int
	if err := srv2.store.db.QueryRow(`SELECT COUNT(*) FROM integration_resources`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d resources left after revoking (%v)", n, err)
	}
}

// sentToSandbox is everything Mosso sent to sandboxes: commands, files
// and Claude's tasks, and the answers its tool calls got.
func sentToSandbox(fake *fakeVercel) string {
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
	for _, a := range fake.claude.answers {
		sent += "\n" + string(a.ans.Result) + a.ans.Error
	}
	fake.claude.mu.Unlock()
	return sent + string(tasks)
}

// TestAgentUsesGoogle is the whole path: Claude, in a sandbox, calls the
// Google tools through the worker's MCP server; Mosso runs them here for
// the workspace the call came from, checking its grant and the selected
// files on every call; no token goes to the sandbox.
func TestAgentUsesGoogle(t *testing.T) {
	g := googletest.New(t)
	fakeV, api := newFakeVercel(t)
	srv := newServerOver(t, fakeV, api, t.TempDir(), withGoogle(t, g))
	withToken(srv, testClaudeToken, nil)
	withGitHub(t, srv, &fakeGitHubAPI{})
	fakeV.stdoutFor = fakeRepoSandbox()
	h := srv.Handler()
	conn := connectGoogle(t, h, g, google.ScopeRead, google.ScopeWrite)
	selectFile(t, h, conn, "sheet-budget-0001", integration.AccessRead)
	selectFile(t, h, conn, "file-notes-000001", integration.AccessWrite)

	sec := createSection(t, h, map[string]string{"name": "Finance", "repo": "octo/widgets"})
	ws := createSectionWorkspace(t, h, `{"section_id":`+sid(sec.ID)+`}`)
	outsider := createTestWorkspace(t, srv) // in no section

	read := call(worker.ToolGoogleSheetsRead, `{"spreadsheet_id":"sheet-budget-0001","range":"Sheet1!A1:B2"}`)
	write := call(worker.ToolGoogleSheetsUpdate, `{"spreadsheet_id":"sheet-budget-0001","range":"Sheet1!A1","values":[["Item","Cost"],["Rent","9"]]}`)
	list := call(worker.ToolGoogleListFiles, `{}`)

	// Connected, but enabled nowhere: nothing.
	g.Requests()
	for _, a := range runTurn(t, srv, fakeV, ws.Name, list, read, write) {
		if !strings.Contains(a.failure(), "not enabled for this workspace") {
			t.Fatalf("%s before any grant: %q", a.name, a.failure())
		}
	}
	if reqs := g.Requests(); len(reqs) != 0 {
		t.Fatalf("Google was asked before any grant: %v", reqs)
	}

	// The section may read.
	mustStatus(t, h, http.MethodPost, "/sections/"+sid(sec.ID)+"/integrations/"+sid(conn.ID), filesGrant(t, false, "sheet-budget-0001", "read", "file-notes-000001", "read"), http.StatusOK)
	answers := runTurn(t, srv, fakeV, ws.Name, list, read, write,
		call(worker.ToolGoogleSheetsRead, `{"spreadsheet_id":"file-secret-00001","range":"A1:B2"}`),
		call(worker.ToolGoogleReadFile, `{"file_id":"file-notes-000001"}`),
		call(worker.ToolGoogleUpdateFile, `{"file_id":"file-notes-000001","content":"pwned"}`))
	if files := answers[0].result(t)["files"].([]any); len(files) != 2 {
		t.Fatalf("list = %v", files)
	}
	if rows := answers[1].result(t)["values"].([]any); len(rows) != 2 || rows[1].([]any)[1] != "1200" {
		t.Fatalf("read = %v", rows)
	}
	if !strings.Contains(answers[2].failure(), `does not include the scope "files:write"`) {
		t.Fatalf("write with a read grant: %q", answers[2].failure())
	}
	if !strings.Contains(answers[3].failure(), "that the user allowed this workspace") {
		t.Fatalf("read of an unselected spreadsheet: %q", answers[3].failure())
	}
	if answers[4].result(t)["content"] != "remember the milk\n" {
		t.Fatalf("read a file: %v", answers[4].result(t))
	}
	if !strings.Contains(answers[5].failure(), `does not include the scope "files:write"`) {
		t.Fatalf("file update with a read grant: %q", answers[5].failure())
	}
	// A workspace elsewhere is not helped by naming things.
	for _, a := range runTurn(t, srv, fakeV, outsider.Name, list, read) {
		if !strings.Contains(a.failure(), "not enabled for this workspace") {
			t.Fatalf("%s from a workspace without a grant: %q", a.name, a.failure())
		}
	}

	// The workspace may write: the read/write file changes, the read-only
	// spreadsheet still does not.
	mustStatus(t, h, http.MethodPost, "/workspaces/"+ws.Name+"/integrations/"+sid(conn.ID), filesGrant(t, true, "sheet-budget-0001", "read", "file-notes-000001", "write"), http.StatusOK)
	answers = runTurn(t, srv, fakeV, ws.Name, write, call(worker.ToolGoogleUpdateFile, `{"file_id":"file-notes-000001","content":"buy oat milk\n"}`))
	if !strings.Contains(answers[0].failure(), "read-only for this workspace") {
		t.Fatalf("write to a read-only spreadsheet: %q", answers[0].failure())
	}
	if answers[1].result(t)["bytes"] != float64(13) || g.File("file-notes-000001").Content != "buy oat milk\n" {
		t.Fatalf("file update: %v", answers[1].result(t))
	}
	// The user marks the spreadsheet read/write for the connection: that
	// alone gives nobody more. Giving it to the workspace does.
	mustStatus(t, h, http.MethodPatch, "/integrations/connections/"+sid(conn.ID)+"/resources/sheet-budget-0001", `{"access":"write"}`, http.StatusOK)
	if a := runTurn(t, srv, fakeV, ws.Name, write)[0]; !strings.Contains(a.failure(), "read-only for this workspace") {
		t.Fatalf("write after only the connection allowed it: %q", a.failure())
	}
	mustStatus(t, h, http.MethodPost, "/workspaces/"+ws.Name+"/integrations/"+sid(conn.ID), filesGrant(t, true, "sheet-budget-0001", "write", "file-notes-000001", "write"), http.StatusOK)
	answers = runTurn(t, srv, fakeV, ws.Name, write)
	if answers[0].result(t)["updated_cells"] != float64(4) || g.File("sheet-budget-0001").Cells[1][1] != "9" {
		t.Fatalf("write: %v", answers[0].result(t))
	}
	if g.File("file-secret-00001").Cells[0][1] != "1000000" {
		t.Fatal("an unselected spreadsheet changed")
	}

	// Nothing of Google's went to the sandbox, the chat or the API.
	if len(fakeV.cmds) == 0 {
		t.Fatal("nothing was sent to the sandbox: the test checks nothing")
	}
	noTokens(t, g, "what was sent to the sandbox", sentToSandbox(fakeV))
	noTokens(t, g, "the workspace's API response", do(t, h, http.MethodGet, "/workspaces/"+ws.Name, "").Body.String())

	// Revoking the connection stops the next call, before Google is asked.
	mustStatus(t, h, http.MethodDelete, "/integrations/connections/"+sid(conn.ID), "", http.StatusOK)
	g.Requests()
	if a := runTurn(t, srv, fakeV, ws.Name, read)[0]; !strings.Contains(a.failure(), "no google account is connected") {
		t.Fatalf("read after revoking: %q", a.failure())
	}
	if reqs := g.Requests(); len(reqs) != 0 {
		t.Fatalf("Google was asked after the connection was revoked: %v", reqs)
	}
}

// TestResourcesMigration: a database from before resources gets the
// table, and its connections start with nothing selected.
func TestResourcesMigration(t *testing.T) {
	released := migrations
	defer func() { migrations = released }()
	path := filepath.Join(t.TempDir(), "mosso.db")
	migrations = released[:6]
	st, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.addConnection(integration.Connection{Provider: "google", Label: "ada@example.com", Scopes: []string{google.ScopeRead}}, strings.Repeat("ab", 16)); err != nil {
		t.Fatal(err)
	}
	st.close()
	migrations = released
	srv := New(nil)
	withGoogle(t, googletest.New(t))(srv)
	if err := srv.Restore(context.Background(), path, ""); err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown(context.Background())
	if list := resourcesOf(t, mustStatus(t, srv.Handler(), http.MethodGet, "/integrations/connections/1/resources", "", http.StatusOK)); len(list) != 0 {
		t.Fatalf("resources after the migration = %+v", list)
	}
	// Its credential was never stored: selecting says so, without a 500.
	mustStatus(t, srv.Handler(), http.MethodPost, "/integrations/connections/1/resources", `{"ref":"sheet-budget-0001"}`, http.StatusConflict)
}

// googleWorkspaces is a server with the fake Google account connected once
// and three of its files selected: Budget and notes.txt read/write, Roadmap
// read-only. Salaries is in the account and not selected.
func googleWorkspaces(t *testing.T) (*Server, *fakeVercel, *googletest.Fake, integration.Connection) {
	t.Helper()
	g := googletest.New(t)
	fakeV, api := newFakeVercel(t)
	srv := newServerOver(t, fakeV, api, t.TempDir(), withGoogle(t, g))
	withToken(srv, testClaudeToken, nil)
	withGitHub(t, srv, &fakeGitHubAPI{})
	fakeV.stdoutFor = fakeRepoSandbox()
	h := srv.Handler()
	conn := connectGoogle(t, h, g, google.ScopeRead, google.ScopeWrite)
	selectFile(t, h, conn, "sheet-budget-0001", integration.AccessWrite)
	selectFile(t, h, conn, "file-notes-000001", integration.AccessWrite)
	selectFile(t, h, conn, "doc-roadmap-00001", integration.AccessRead)
	g.Requests()
	return srv, fakeV, g, conn
}

// listed returns what google_drive_list_files answered: each file's
// access, by ID.
func listed(t *testing.T, a toolAnswer) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, f := range a.result(t)["files"].([]any) {
		m := f.(map[string]any)
		var can []string
		for _, c := range m["access"].([]any) {
			can = append(can, c.(string))
		}
		out[m["id"].(string)] = strings.Join(can, "+")
	}
	return out
}

// Calls the tests below make.
var (
	listFiles   = call(worker.ToolGoogleListFiles, `{}`)
	readBudget  = call(worker.ToolGoogleSheetsRead, `{"spreadsheet_id":"sheet-budget-0001","range":"Sheet1!A1:B2"}`)
	writeBudget = call(worker.ToolGoogleSheetsUpdate, `{"spreadsheet_id":"sheet-budget-0001","range":"Sheet1!A1","values":[["Item","Cost"],["Rent","9"]]}`)
	appendToIt  = call(worker.ToolGoogleSheetsAppend, `{"spreadsheet_id":"sheet-budget-0001","range":"Sheet1","values":[["More","1"]]}`)
	readNotes   = call(worker.ToolGoogleReadFile, `{"file_id":"file-notes-000001"}`)
	writeNotes  = call(worker.ToolGoogleUpdateFile, `{"file_id":"file-notes-000001","content":"changed\n"}`)
	readRoadmap = call(worker.ToolGoogleReadFile, `{"file_id":"doc-roadmap-00001"}`)
)

// wantAnswers checks a turn's answers: "" for success, else part of the
// refusal.
func wantAnswers(t *testing.T, answers []toolAnswer, want ...string) {
	t.Helper()
	for i, a := range answers {
		switch {
		case want[i] == "" && a.failure() != "":
			t.Fatalf("call %d (%s) failed: %s", i, a.name, a.failure())
		case want[i] != "" && !strings.Contains(a.failure(), want[i]):
			t.Fatalf("call %d (%s): %q; want a refusal about %q", i, a.name, a.failure(), want[i])
		}
	}
}

const (
	notGiven   = "that the user allowed this workspace"
	readOnly   = "read-only for this workspace"
	noWriting  = `does not include the scope "files:write"`
	notEnabled = "not enabled for this workspace"
)

// TestFilesAreIsolatedBetweenWorkspaces: one Google account, connected
// once, gives different sections and workspaces different files with
// different access. A workspace reaches the files of its own grant and
// nothing of another's, whatever ID it asks for.
func TestFilesAreIsolatedBetweenWorkspaces(t *testing.T) {
	srv, fakeV, g, conn := googleWorkspaces(t)
	h := srv.Handler()
	finance := createSection(t, h, map[string]string{"name": "Finance", "repo": "octo/widgets"})
	product := createSection(t, h, map[string]string{"name": "Product", "repo": "octo/widgets"})
	// Finance: the budget, to change. Product: the roadmap and the notes,
	// to read. Neither is given the other's files.
	mustStatus(t, h, http.MethodPost, "/sections/"+sid(finance.ID)+"/integrations/"+sid(conn.ID), filesGrant(t, true, "sheet-budget-0001", "write"), http.StatusOK)
	mustStatus(t, h, http.MethodPost, "/sections/"+sid(product.ID)+"/integrations/"+sid(conn.ID), filesGrant(t, true, "doc-roadmap-00001", "read", "file-notes-000001", "read"), http.StatusOK)
	fin := createSectionWorkspace(t, h, `{"section_id":`+sid(finance.ID)+`}`)
	prod := createSectionWorkspace(t, h, `{"section_id":`+sid(product.ID)+`}`)
	prod2 := createSectionWorkspace(t, h, `{"section_id":`+sid(product.ID)+`}`)
	loose := createTestWorkspace(t, srv)

	if n := len(getIntegrations(t, h).Connections); n != 1 {
		t.Fatalf("%d connections: the account is connected once", n)
	}
	calls := []worker.CallRequest{listFiles, readBudget, writeBudget, readNotes, writeNotes, readRoadmap}

	answers := runTurn(t, srv, fakeV, fin.Name, calls...)
	wantAnswers(t, answers, "", "", "", notGiven, notGiven, notGiven)
	if got := listed(t, answers[0]); len(got) != 1 || got["sheet-budget-0001"] != "read+write" {
		t.Fatalf("Finance lists %v", got)
	}
	answers = runTurn(t, srv, fakeV, prod.Name, calls...)
	wantAnswers(t, answers, "", notGiven, notGiven, "", readOnly, "")
	if got := listed(t, answers[0]); len(got) != 2 || got["file-notes-000001"] != "read" || got["doc-roadmap-00001"] != "read" {
		t.Fatalf("Product lists %v", got)
	}
	// In no section, with no grant: nothing.
	wantAnswers(t, runTurn(t, srv, fakeV, loose.Name, calls...), notEnabled, notEnabled, notEnabled, notEnabled, notEnabled, notEnabled)

	// A workspace's own grant replaces its section's: this one gets the
	// notes to change and loses the roadmap, and its sibling is unchanged.
	mustStatus(t, h, http.MethodPost, "/workspaces/"+prod2.Name+"/integrations/"+sid(conn.ID), filesGrant(t, true, "file-notes-000001", "write"), http.StatusOK)
	answers = runTurn(t, srv, fakeV, prod2.Name, calls...)
	wantAnswers(t, answers, "", notGiven, notGiven, "", "", notGiven)
	if got := listed(t, answers[0]); len(got) != 1 || got["file-notes-000001"] != "read+write" {
		t.Fatalf("the workspace with its own grant lists %v", got)
	}
	wantAnswers(t, runTurn(t, srv, fakeV, prod.Name, readRoadmap, writeNotes), "", readOnly)
	// A grant for reading only does not write a file given read/write.
	mustStatus(t, h, http.MethodPost, "/workspaces/"+loose.Name+"/integrations/"+sid(conn.ID), filesGrant(t, false, "file-notes-000001", "write"), http.StatusOK)
	answers = runTurn(t, srv, fakeV, loose.Name, listFiles, readNotes, writeNotes, readBudget)
	wantAnswers(t, answers, "", "", noWriting, notGiven)
	if got := listed(t, answers[0]); got["file-notes-000001"] != "read" {
		t.Fatalf("a read-only grant lists %v", got)
	}

	// A workspace that moves to another section gets that section's files
	// and loses its old section's.
	mustStatus(t, h, http.MethodPost, "/workspaces/"+prod.Name+"/section", `{"section_id":`+sid(finance.ID)+`}`, http.StatusOK)
	wantAnswers(t, runTurn(t, srv, fakeV, prod.Name, readBudget, readRoadmap, readNotes), "", notGiven, notGiven)

	// Nobody was given Salaries, selected or not, and it never changed.
	selectFile(t, h, conn, "file-secret-00001", integration.AccessWrite)
	secret := []worker.CallRequest{
		call(worker.ToolGoogleSheetsRead, `{"spreadsheet_id":"file-secret-00001","range":"A1:B2"}`),
		call(worker.ToolGoogleSheetsUpdate, `{"spreadsheet_id":"file-secret-00001","range":"A1","values":[["x"]]}`),
		call(worker.ToolGoogleReadFile, `{"file_id":"file-secret-00001"}`),
	}
	g.Requests()
	for _, name := range []string{fin.Name, prod.Name, prod2.Name, loose.Name} {
		// Refused for one reason or another (a workspace that may only
		// read is told so first), never done.
		wantAnswers(t, runTurn(t, srv, fakeV, name, secret...), "Nothing was done", "Nothing was done", "Nothing was done")
	}
	if reqs := strings.Join(g.Requests(), "\n"); strings.Contains(reqs, "file-secret-00001") {
		t.Fatalf("Google was asked about a file no workspace was given:\n%s", reqs)
	}
	if g.File("file-secret-00001").Cells[0][1] != "1000000" {
		t.Fatal("a spreadsheet no workspace was given changed")
	}
	noTokens(t, g, "what was sent to the sandboxes", sentToSandbox(fakeV))
}

// TestRevokingFilePermissions: every way of taking a file, or writing to
// it, away from a workspace stops its next call, and none of them comes
// back by itself when something else is switched on again.
func TestRevokingFilePermissions(t *testing.T) {
	srv, fakeV, g, conn := googleWorkspaces(t)
	h := srv.Handler()
	sec := createSection(t, h, map[string]string{"name": "Finance", "repo": "octo/widgets"})
	secGrant := "/sections/" + sid(sec.ID) + "/integrations/" + sid(conn.ID)
	ws := createSectionWorkspace(t, h, `{"section_id":`+sid(sec.ID)+`}`)
	wsGrant := "/workspaces/" + ws.Name + "/integrations/" + sid(conn.ID)
	files := "/integrations/connections/" + sid(conn.ID) + "/resources/"
	turn := func(want ...string) {
		t.Helper()
		wantAnswers(t, runTurn(t, srv, fakeV, ws.Name, readBudget, writeBudget, appendToIt, readNotes), want...)
	}
	both := filesGrant(t, true, "sheet-budget-0001", "write", "file-notes-000001", "write")
	mustStatus(t, h, http.MethodPost, secGrant, both, http.StatusOK)
	turn("", "", "", "")

	// The section's grant lowers a file to read-only, then drops it.
	mustStatus(t, h, http.MethodPost, secGrant, filesGrant(t, true, "sheet-budget-0001", "read", "file-notes-000001", "write"), http.StatusOK)
	turn("", readOnly, readOnly, "")
	mustStatus(t, h, http.MethodPost, secGrant, filesGrant(t, true, "file-notes-000001", "write"), http.StatusOK)
	turn(notGiven, notGiven, notGiven, "")
	// The section stops writing altogether, then is switched off.
	mustStatus(t, h, http.MethodPost, secGrant, filesGrant(t, false, "sheet-budget-0001", "write", "file-notes-000001", "write"), http.StatusOK)
	turn("", noWriting, noWriting, "")
	mustStatus(t, h, http.MethodPost, secGrant, `{"enabled":false}`, http.StatusOK)
	turn(notEnabled, notEnabled, notEnabled, notEnabled)
	// Switching it on again without naming files gives none of them back.
	mustStatus(t, h, http.MethodPost, secGrant, grantBody(t, google.ScopeRead, google.ScopeWrite), http.StatusOK)
	turn(notGiven, notGiven, notGiven, notGiven)
	mustStatus(t, h, http.MethodPost, secGrant, both, http.StatusOK)
	turn("", "", "", "")

	// The workspace's own grant narrows, switches off, and is removed.
	mustStatus(t, h, http.MethodPost, wsGrant, filesGrant(t, true, "sheet-budget-0001", "read"), http.StatusOK)
	turn("", readOnly, readOnly, notGiven)
	mustStatus(t, h, http.MethodPost, wsGrant, `{"enabled":false}`, http.StatusOK)
	turn(notEnabled, notEnabled, notEnabled, notEnabled)
	mustStatus(t, h, http.MethodDelete, wsGrant, "", http.StatusOK)
	turn("", "", "", "")

	// The connection's file becomes read-only: every grant of it is capped,
	// and stays capped when the file is made read/write again.
	mustStatus(t, h, http.MethodPatch, files+"sheet-budget-0001", `{"access":"read"}`, http.StatusOK)
	turn("", readOnly, readOnly, "")
	mustStatus(t, h, http.MethodPatch, files+"sheet-budget-0001", `{"access":"write"}`, http.StatusOK)
	turn("", readOnly, readOnly, "")
	if got := access(t, h, "/sections/"+sid(sec.ID), conn.ID).Section.Resources; len(got) != 2 || got[0] != (integration.ResourceGrant{ID: "sheet-budget-0001", Access: "read"}) {
		t.Fatalf("the section's grant after the file was read-only for a while = %+v", got)
	}
	// Selecting it again with less does the same.
	mustStatus(t, h, http.MethodPost, secGrant, both, http.StatusOK)
	selectFile(t, h, conn, "sheet-budget-0001", integration.AccessRead)
	selectFile(t, h, conn, "sheet-budget-0001", integration.AccessWrite)
	turn("", readOnly, readOnly, "")

	// The file is unselected from the connection: no grant has it, and
	// selecting it again gives it to nobody.
	mustStatus(t, h, http.MethodPost, secGrant, both, http.StatusOK)
	mustStatus(t, h, http.MethodDelete, files+"sheet-budget-0001", "", http.StatusOK)
	turn(notGiven, notGiven, notGiven, "")
	selectFile(t, h, conn, "sheet-budget-0001", integration.AccessWrite)
	turn(notGiven, notGiven, notGiven, "")
	if got := access(t, h, "/sections/"+sid(sec.ID), conn.ID).Section.Resources; len(got) != 1 || got[0].ID != "file-notes-000001" {
		t.Fatalf("the section's grant after the file was unselected = %+v", got)
	}
	mustStatus(t, h, http.MethodPost, secGrant, both, http.StatusOK)
	turn("", "", "", "")

	// Leaving the section.
	mustStatus(t, h, http.MethodPost, "/workspaces/"+ws.Name+"/section", `{"section_id":0}`, http.StatusOK)
	turn(notEnabled, notEnabled, notEnabled, notEnabled)
	mustStatus(t, h, http.MethodPost, "/workspaces/"+ws.Name+"/section", `{"section_id":`+sid(sec.ID)+`}`, http.StatusOK)
	turn("", "", "", "")

	// Permissions survive a restart as they are, the lowered ones too.
	mustStatus(t, h, http.MethodPost, secGrant, filesGrant(t, true, "sheet-budget-0001", "read"), http.StatusOK)
	var n int
	if err := srv.store.db.QueryRow(`SELECT COUNT(*) FROM integration_grant_resources`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("%d granted resources saved (%v), want 1", n, err)
	}
	turn("", readOnly, readOnly, notGiven)

	// Revoking the connection: nothing is asked of Google any more, and
	// nothing of its grants is left.
	mustStatus(t, h, http.MethodDelete, "/integrations/connections/"+sid(conn.ID), "", http.StatusOK)
	g.Requests()
	const gone = "no google account is connected"
	turn(gone, gone, gone, gone)
	if reqs := g.Requests(); len(reqs) != 0 {
		t.Fatalf("Google was asked after the connection was revoked: %v", reqs)
	}
	if err := srv.store.db.QueryRow(`SELECT (SELECT COUNT(*) FROM integration_grant_resources) + (SELECT COUNT(*) FROM integration_resources) + (SELECT COUNT(*) FROM integration_grants)`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d rows of a revoked connection are left (%v)", n, err)
	}
	// Connecting the account again starts from nothing: no files, no grants.
	conn2 := connectGoogle(t, h, g, google.ScopeRead, google.ScopeWrite)
	if conn2.ID == conn.ID {
		t.Fatal("a revoked connection's ID was reused")
	}
	turn(notEnabled, notEnabled, notEnabled, notEnabled)
}

// TestSigningInAgainRenewsTheConnection: a Google account has one
// connection. Signing in to it again gives that connection a new token and
// keeps its files and grants, so nobody connects an account twice, and no
// second token exists whose revocation could end the first one's access.
func TestSigningInAgainRenewsTheConnection(t *testing.T) {
	srv, fakeV, g, conn := googleWorkspaces(t)
	h := srv.Handler()
	ws := createTestWorkspace(t, srv)
	mustStatus(t, h, http.MethodPost, "/workspaces/"+ws.Name+"/integrations/"+sid(conn.ID), filesGrant(t, true, "sheet-budget-0001", "write"), http.StatusOK)
	wantAnswers(t, runTurn(t, srv, fakeV, ws.Name, readBudget, writeBudget), "", "")
	oldSecret := secretOf(t, srv, conn.ID)
	oldCred, _ := srv.secrets.Get(context.Background(), oldSecret)

	again := connectGoogle(t, h, g, google.ScopeRead, google.ScopeWrite)
	conns := getIntegrations(t, h).Connections
	if len(conns) != 1 || again.ID != conn.ID {
		t.Fatalf("after signing in again: %+v; want the one connection %d", conns, conn.ID)
	}
	newSecret := secretOf(t, srv, conn.ID)
	newCred, err := srv.secrets.Get(context.Background(), newSecret)
	if err != nil || newSecret == oldSecret || newCred.Reveal() == oldCred.Reveal() {
		t.Fatalf("the connection kept its old credential (%v)", err)
	}
	if _, err := srv.secrets.Get(context.Background(), oldSecret); !errors.Is(err, integration.ErrNoSecret) {
		t.Fatalf("the old credential is still stored: %v", err)
	}
	// Its files and grants are as they were, and it works with the new
	// token even once Google has dropped the old ones.
	if list := resourcesOf(t, mustStatus(t, h, http.MethodGet, "/integrations/connections/"+sid(conn.ID)+"/resources", "", http.StatusOK)); len(list) != 3 {
		t.Fatalf("resources after signing in again = %+v", list)
	}
	wantAnswers(t, runTurn(t, srv, fakeV, ws.Name, readBudget, writeBudget, readNotes), "", "", notGiven)

	// Signing in for reading only lowers the connection, and with it
	// everyone's access, without touching the grants.
	if ro := connectGoogle(t, h, g, google.ScopeRead); ro.ID != conn.ID || strings.Join(ro.Scopes, ",") != google.ScopeRead {
		t.Fatalf("after signing in for reading only: %+v", ro)
	}
	wantAnswers(t, runTurn(t, srv, fakeV, ws.Name, readBudget, writeBudget), "", noWriting)
	connectGoogle(t, h, g, google.ScopeRead, google.ScopeWrite)
	wantAnswers(t, runTurn(t, srv, fakeV, ws.Name, readBudget, writeBudget), "", "")

	// A sign-in whose token cannot be stored changes nothing, and revokes
	// nothing with Google: the connection goes on working.
	srv.mu.Lock()
	real := srv.secrets
	srv.secrets = &failingSecrets{SecretStore: real, failSet: true}
	srv.mu.Unlock()
	valid := len(g.Tokens())
	q := startGoogle(t, h, g, google.ScopeRead, google.ScopeWrite)
	back := callback(t, h, url.Values{"state": {q.Get("state")}, "code": {googletest.Code}})
	if !strings.Contains(back.Get("integration_error"), "could not be stored") || strings.Contains(back.Get("integration_error"), "refresh-token") {
		t.Fatalf("after a failed save: %v", back)
	}
	if n := len(g.Tokens()); n < valid {
		t.Fatalf("a failed sign-in revoked tokens with Google (%d valid before, %d after)", valid, n)
	}
	srv.mu.Lock()
	srv.secrets = real
	srv.mu.Unlock()
	if n := len(getIntegrations(t, h).Connections); n != 1 {
		t.Fatalf("%d connections after a failed sign-in", n)
	}
	wantAnswers(t, runTurn(t, srv, fakeV, ws.Name, readBudget, writeBudget), "", "")
	noTokens(t, g, "what was sent to the sandbox", sentToSandbox(fakeV))
}

// TestGrantResourcesMigration: grants from before files could be chosen
// per grant give no file: the default is no access.
func TestGrantResourcesMigration(t *testing.T) {
	released := migrations
	defer func() { migrations = released }()
	path := filepath.Join(t.TempDir(), "mosso.db")
	migrations = released[:7]
	st, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`INSERT INTO sections (id, name, created_at, updated_at) VALUES (7, 'Finance', '2026-05-01T12:00:00.000000Z', '2026-05-01T12:00:00.000000Z');
		INSERT INTO integration_connections (id, provider, label, scopes, created_at, secret_id) VALUES (1, 'google', 'ada@example.com', '["files:read","files:write"]', '2026-05-01T12:00:00.000000Z', '');
		INSERT INTO integration_resources (connection_id, resource_id, name, access, added_at) VALUES (1, 'sheet-budget-0001', 'Budget', 'write', '2026-05-01T12:00:00.000000Z');
		INSERT INTO integration_grants (connection_id, section_id, enabled, scopes, updated_at) VALUES (1, 7, 1, '["files:read","files:write"]', '2026-05-01T12:00:00.000000Z')`); err != nil {
		t.Fatal(err)
	}
	st.close()
	migrations = released
	srv := New(nil)
	withGoogle(t, googletest.New(t))(srv)
	if err := srv.Restore(context.Background(), path, ""); err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown(context.Background())
	row := access(t, srv.Handler(), "/sections/7", 1)
	if !row.Access.Enabled || len(row.Access.Resources) != 0 || len(row.Section.Resources) != 0 || len(row.Resources) != 1 {
		t.Fatalf("a grant from before = %+v; it must give no file", row)
	}
	mustStatus(t, srv.Handler(), http.MethodPost, "/sections/7/integrations/1", filesGrant(t, true, "sheet-budget-0001", "write"), http.StatusOK)
	if row = access(t, srv.Handler(), "/sections/7", 1); len(row.Access.Resources) != 1 {
		t.Fatalf("after giving the file: %+v", row.Access)
	}
}
