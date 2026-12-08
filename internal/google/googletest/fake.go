// Package googletest is a fake Google for tests: the OAuth token and
// revocation endpoints, and the parts of the Drive and Sheets APIs Mosso
// uses, over files held in memory.
package googletest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/riggleg/mosso/internal/google"
)

// The fake's OAuth client, account and the code its consent page "gives".
const (
	ClientID     = "test.apps.googleusercontent.com"
	ClientSecret = "fake-xxxxxxxxxxxx"
	Code         = "fake-cccccccccccc"
	Email        = "ada@example.com"
)

// File is a file in the fake Drive.
type File struct {
	Name     string
	MimeType string
	Content  string
	// Cells are a spreadsheet's values, of its only sheet.
	Cells   [][]any
	Trashed bool
}

// Fake is a fake Google.
type Fake struct {
	Server *httptest.Server

	mu sync.Mutex
	// Files are the account's files, by ID: all of them, selected or not.
	Files map[string]*File
	// Granted is the scope the consent page grants; "" for what was asked.
	Granted string
	// NoRefreshToken makes the code exchange return no refresh token.
	NoRefreshToken bool
	// ExpiresIn is the lifetime of access tokens, in seconds.
	ExpiresIn int

	refresh   map[string]bool // valid refresh tokens
	access    map[string]bool // valid access tokens
	n         int
	asked     string // the scope of the last consent
	requests  []string
	refreshes int
	auth      url.Values // what the last consent URL asked
}

// New starts a fake Google with a few files.
func New(t *testing.T) *Fake {
	f := &Fake{
		ExpiresIn: 3600, refresh: map[string]bool{}, access: map[string]bool{},
		Files: map[string]*File{
			"sheet-budget-0001": {Name: "Budget", MimeType: "application/vnd.google-apps.spreadsheet", Cells: [][]any{{"Item", "Cost"}, {"Rent", "1200"}}},
			"doc-roadmap-00001": {Name: "Roadmap", MimeType: "application/vnd.google-apps.document", Content: "# Roadmap\n\nShip it.\n"},
			"file-notes-000001": {Name: "notes.txt", MimeType: "text/plain", Content: "remember the milk\n"},
			"file-secret-00001": {Name: "Salaries", MimeType: "application/vnd.google-apps.spreadsheet", Cells: [][]any{{"Ada", "1000000"}}},
			"file-photo-000001": {Name: "photo.png", MimeType: "image/png", Content: "\x89PNG\x00\x01"},
			"folder-stuff-0001": {Name: "Stuff", MimeType: "application/vnd.google-apps.folder"},
		},
	}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Server.Close)
	return f
}

// Config is the provider configuration that talks to the fake.
func (f *Fake) Config() google.Config {
	u := f.Server.URL
	return google.Config{
		ClientID: ClientID, ClientSecret: ClientSecret,
		AuthURL: u + "/auth", TokenURL: u + "/token", RevokeURL: u + "/revoke",
		DriveURL: u + "/drive/v3", UploadURL: u + "/upload/drive/v3", SheetsURL: u + "/sheets/v4",
	}
}

// Consent visits a consent URL as the user's browser would, and returns
// what it asked for. The fake then gives Code for it.
func (f *Fake) Consent(t *testing.T, authURL string) url.Values {
	t.Helper()
	resp, err := http.Get(authURL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("consent page: %s", resp.Status)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.auth
}

// Requests returns the API requests made so far ("GET
// /drive/v3/files/x?fields=..."), without the token endpoint's, and
// forgets them.
func (f *Fake) Requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.requests
	f.requests = nil
	return out
}

// Refreshes is how many access tokens were made from refresh tokens.
func (f *Fake) Refreshes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refreshes
}

// ExpireAccessTokens makes Google refuse every access token given so far.
func (f *Fake) ExpireAccessTokens() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.access = map[string]bool{}
}

// RevokeAll makes Google refuse every token, as when the user removes
// Mosso's access in their Google account.
func (f *Fake) RevokeAll() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.access, f.refresh = map[string]bool{}, map[string]bool{}
}

// Tokens returns every token the fake has given that is still valid, for
// tests that check none of them leaks.
func (f *Fake) Tokens() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for t := range f.refresh {
		out = append(out, t)
	}
	for t := range f.access {
		out = append(out, t)
	}
	return out
}

// File returns a copy of a file.
func (f *Fake) File(id string) File {
	f.mu.Lock()
	defer f.mu.Unlock()
	return *f.Files[id]
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func apiError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{"code": status, "message": msg}})
}

func (f *Fake) newAccess() string {
	f.n++
	t := fmt.Sprintf("fake-access-token-%04d", f.n)
	f.access[t] = true
	return t
}

func (f *Fake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/auth":
		f.auth = r.URL.Query()
		f.asked = f.auth.Get("scope")
		return
	case "/token":
		f.token(w, r)
		return
	case "/revoke":
		_ = r.ParseForm()
		tok := r.PostForm.Get("token")
		if !f.refresh[tok] && !f.access[tok] {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_token"})
			return
		}
		f.refresh, f.access = map[string]bool{}, map[string]bool{}
		writeJSON(w, http.StatusOK, map[string]any{})
		return
	}
	f.requests = append(f.requests, r.Method+" "+r.URL.RequestURI())
	if !f.access[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")] {
		apiError(w, http.StatusUnauthorized, "Invalid Credentials")
		return
	}
	switch {
	case r.URL.Path == "/drive/v3/about":
		writeJSON(w, http.StatusOK, map[string]any{"user": map[string]string{"emailAddress": Email, "displayName": "Ada"}})
	case r.URL.Path == "/drive/v3/files":
		f.list(w, r)
	case strings.HasPrefix(r.URL.Path, "/drive/v3/files/"):
		f.driveFile(w, r, strings.TrimPrefix(r.URL.Path, "/drive/v3/files/"))
	case strings.HasPrefix(r.URL.Path, "/upload/drive/v3/files/") && r.Method == http.MethodPatch:
		id := strings.TrimPrefix(r.URL.Path, "/upload/drive/v3/files/")
		file := f.Files[id]
		if file == nil {
			apiError(w, http.StatusNotFound, "File not found: "+id)
			return
		}
		b, _ := io.ReadAll(r.Body)
		file.Content = string(b)
		writeJSON(w, http.StatusOK, f.meta(id))
	case strings.HasPrefix(r.URL.Path, "/sheets/v4/spreadsheets/"):
		f.sheets(w, r, strings.TrimPrefix(r.URL.Path, "/sheets/v4/spreadsheets/"))
	default:
		apiError(w, http.StatusNotFound, "no such endpoint")
	}
}

func (f *Fake) token(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	form := r.PostForm
	if form.Get("client_id") != ClientID || form.Get("client_secret") != ClientSecret {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client", "error_description": "Unauthorized"})
		return
	}
	switch form.Get("grant_type") {
	case "authorization_code":
		if form.Get("code") != Code || form.Get("code_verifier") == "" || form.Get("redirect_uri") == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant", "error_description": "Bad Request"})
			return
		}
		scope := f.Granted
		if scope == "" {
			scope = f.asked
		}
		out := map[string]any{"access_token": f.newAccess(), "expires_in": f.ExpiresIn, "scope": scope, "token_type": "Bearer"}
		if !f.NoRefreshToken {
			f.n++
			rt := fmt.Sprintf("fake-refresh-token-%04d", f.n)
			f.refresh[rt] = true
			out["refresh_token"] = rt
		}
		writeJSON(w, http.StatusOK, out)
	case "refresh_token":
		if !f.refresh[form.Get("refresh_token")] {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant", "error_description": "Token has been expired or revoked."})
			return
		}
		f.refreshes++
		writeJSON(w, http.StatusOK, map[string]any{"access_token": f.newAccess(), "expires_in": f.ExpiresIn, "token_type": "Bearer"})
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported_grant_type"})
	}
}

func (f *Fake) meta(id string) map[string]any {
	file := f.Files[id]
	return map[string]any{
		"id": id, "name": file.Name, "mimeType": file.MimeType, "trashed": file.Trashed,
		"webViewLink": "https://docs.google.com/file/d/" + id + "/view", "modifiedTime": "2026-05-01T12:00:00.000Z",
	}
}

func (f *Fake) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	want := ""
	if _, after, ok := strings.Cut(q, "name contains '"); ok {
		want = strings.NewReplacer(`\'`, `'`, `\\`, `\`).Replace(strings.TrimSuffix(after, "'"))
	}
	files := []map[string]any{}
	for id, file := range f.Files {
		if strings.HasSuffix(file.MimeType, ".folder") || file.Trashed || !strings.Contains(strings.ToLower(file.Name), strings.ToLower(want)) {
			continue
		}
		files = append(files, f.meta(id))
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": files})
}

func (f *Fake) driveFile(w http.ResponseWriter, r *http.Request, rest string) {
	id, export, _ := strings.Cut(rest, "/")
	file := f.Files[id]
	if file == nil {
		apiError(w, http.StatusNotFound, "File not found: "+id+".")
		return
	}
	switch {
	case export == "export":
		if !strings.HasPrefix(file.MimeType, "application/vnd.google-apps.") {
			apiError(w, http.StatusForbidden, "Export only supports Docs Editors files.")
			return
		}
		if file.Cells != nil {
			for _, row := range file.Cells {
				cells := make([]string, len(row))
				for i, c := range row {
					cells[i] = fmt.Sprint(c)
				}
				fmt.Fprintln(w, strings.Join(cells, ","))
			}
			return
		}
		_, _ = io.WriteString(w, file.Content)
	case r.URL.Query().Get("alt") == "media":
		_, _ = io.WriteString(w, file.Content)
	default:
		writeJSON(w, http.StatusOK, f.meta(id))
	}
}

func (f *Fake) sheets(w http.ResponseWriter, r *http.Request, rest string) {
	id, values, _ := strings.Cut(rest, "/values/")
	file := f.Files[id]
	if file == nil {
		apiError(w, http.StatusNotFound, "Requested entity was not found.")
		return
	}
	if file.Cells == nil {
		apiError(w, http.StatusBadRequest, "This operation is not supported for this document")
		return
	}
	var body struct {
		Values [][]any `json:"values"`
	}
	switch {
	case values == "":
		writeJSON(w, http.StatusOK, map[string]any{
			"properties": map[string]string{"title": file.Name},
			"sheets":     []any{map[string]any{"properties": map[string]any{"sheetId": 0, "title": "Sheet1", "index": 0, "gridProperties": map[string]int{"rowCount": 1000, "columnCount": 26}}}},
		})
	case r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"range": values, "majorDimension": "ROWS", "values": file.Cells})
	case r.Method == http.MethodPut:
		_ = json.NewDecoder(r.Body).Decode(&body)
		// The fake has no notion of ranges: an update replaces the sheet.
		file.Cells = body.Values
		writeJSON(w, http.StatusOK, map[string]any{"updatedRange": values, "updatedRows": len(body.Values), "updatedColumns": len(body.Values[0]), "updatedCells": len(body.Values) * len(body.Values[0]), "valueInputOption": r.URL.Query().Get("valueInputOption")})
	case r.Method == http.MethodPost && strings.HasSuffix(values, ":append"):
		_ = json.NewDecoder(r.Body).Decode(&body)
		file.Cells = append(file.Cells, body.Values...)
		writeJSON(w, http.StatusOK, map[string]any{"updates": map[string]any{"updatedRange": strings.TrimSuffix(values, ":append"), "updatedRows": len(body.Values), "updatedColumns": len(body.Values[0]), "updatedCells": len(body.Values) * len(body.Values[0])}})
	default:
		apiError(w, http.StatusNotFound, "no such endpoint")
	}
}
