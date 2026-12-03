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

	// Authorize hands the provider the selection as it is now.
	ws := createTestWorkspace(t, srv)
	mustStatus(t, h, http.MethodPost, "/workspaces/"+ws.Name+"/integrations/"+sid(conn.ID), grantBody(t, google.ScopeRead), http.StatusOK)
	authz := func() *integration.Authorization {
		t.Helper()
		a, err := srv.Authorize(context.Background(), integration.Request{Workspace: ws.Name, Provider: "google", Scope: google.ScopeRead})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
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
	mustStatus(t, h, http.MethodPost, "/sections/"+sid(sec.ID)+"/integrations/"+sid(conn.ID), grantBody(t, google.ScopeRead), http.StatusOK)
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
	if !strings.Contains(answers[3].failure(), "not one of the resources the user selected") {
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
	mustStatus(t, h, http.MethodPost, "/workspaces/"+ws.Name+"/integrations/"+sid(conn.ID), grantBody(t, google.ScopeRead, google.ScopeWrite), http.StatusOK)
	answers = runTurn(t, srv, fakeV, ws.Name, write, call(worker.ToolGoogleUpdateFile, `{"file_id":"file-notes-000001","content":"buy oat milk\n"}`))
	if !strings.Contains(answers[0].failure(), "read-only for Mosso") {
		t.Fatalf("write to a read-only spreadsheet: %q", answers[0].failure())
	}
	if answers[1].result(t)["bytes"] != float64(13) || g.File("file-notes-000001").Content != "buy oat milk\n" {
		t.Fatalf("file update: %v", answers[1].result(t))
	}
	// The user marks the spreadsheet read/write: the next call writes.
	mustStatus(t, h, http.MethodPatch, "/integrations/connections/"+sid(conn.ID)+"/resources/sheet-budget-0001", `{"access":"write"}`, http.StatusOK)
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

	// Unselecting, switching off and revoking each stop the next call.
	mustStatus(t, h, http.MethodDelete, "/integrations/connections/"+sid(conn.ID)+"/resources/sheet-budget-0001", "", http.StatusOK)
	if a := runTurn(t, srv, fakeV, ws.Name, read)[0]; !strings.Contains(a.failure(), "not one of the resources the user selected") {
		t.Fatalf("read after unselecting: %q", a.failure())
	}
	selectFile(t, h, conn, "sheet-budget-0001", integration.AccessRead)
	runTurn(t, srv, fakeV, ws.Name, read)[0].result(t)
	mustStatus(t, h, http.MethodPost, "/workspaces/"+ws.Name+"/integrations/"+sid(conn.ID), `{"enabled":false}`, http.StatusOK)
	if a := runTurn(t, srv, fakeV, ws.Name, read)[0]; !strings.Contains(a.failure(), "not enabled for this workspace") {
		t.Fatalf("read after switching off: %q", a.failure())
	}
	mustStatus(t, h, http.MethodDelete, "/workspaces/"+ws.Name+"/integrations/"+sid(conn.ID), "", http.StatusOK)
	runTurn(t, srv, fakeV, ws.Name, read)[0].result(t)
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

// TestOAuthCredentialNotKeptIsRevoked: if Google gives a token and Mosso
// then cannot store it, nothing is connected and Google is told to forget
// the token.
func TestOAuthCredentialNotKeptIsRevoked(t *testing.T) {
	g := googletest.New(t)
	secrets := &failingSecrets{SecretStore: integration.NewMemoryStore(), failSet: true}
	srv := New(nil)
	srv.secrets = secrets
	withGoogle(t, g)(srv)
	if err := srv.Restore(context.Background(), filepath.Join(t.TempDir(), "mosso.db"), ""); err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown(context.Background())
	h := srv.Handler()
	q := startGoogle(t, h, g, google.ScopeRead)
	back := callback(t, h, url.Values{"state": {q.Get("state")}, "code": {googletest.Code}})
	if !strings.Contains(back.Get("integration_error"), "could not be stored") || strings.Contains(back.Get("integration_error"), "refresh-token") {
		t.Fatalf("after a failed save: %v", back)
	}
	if n := len(getIntegrations(t, h).Connections); n != 0 {
		t.Fatalf("%d connections after a failed save", n)
	}
	if n := len(g.Tokens()); n != 0 {
		t.Fatalf("%d of Google's tokens are still valid, though Mosso kept none", n)
	}
}
