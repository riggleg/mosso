package google

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/riggleg/mosso/internal/integration"
	"github.com/riggleg/mosso/internal/worker"
)

// The agent's Google tools. Each call names a file by ID; the ID is the
// agent's, so nothing is asked of Google before access has decided that
// this workspace may use the account for this kind of action and that the
// file is one the user allowed for this workspace, with write access if it
// is to change.
// That check is made for every call, from the database as it is then: a
// file unselected, an integration switched off or an account revoked stops
// the next call.

const (
	// maxDownloadBytes bounds a file Mosso reads for an agent.
	maxDownloadBytes = 10 << 20
	// chunkBytes is how much text one google_drive_read_file returns, and
	// maxChunkJSON what it may take once encoded (the answer to a tool
	// call is bounded: see maxAnswerBytes in internal/server/tools.go).
	chunkBytes   = 60 << 10
	maxChunkJSON = 90 << 10
	// maxUploadBytes bounds the content google_drive_update_file writes.
	maxUploadBytes = 200 << 10
	maxCells       = 50000
	maxRangeLen    = 500
)

// Tools implements integration.ToolProvider.
func (p *Provider) Tools() []string {
	return []string{
		worker.ToolGoogleListFiles, worker.ToolGoogleGetFile, worker.ToolGoogleReadFile, worker.ToolGoogleUpdateFile,
		worker.ToolGoogleSheetsGet, worker.ToolGoogleSheetsRead, worker.ToolGoogleSheetsUpdate, worker.ToolGoogleSheetsAppend,
	}
}

// toolArgs are the arguments of every tool; each uses some.
type toolArgs struct {
	Connection    int64   `json:"connection"`
	FileID        string  `json:"file_id"`
	SpreadsheetID string  `json:"spreadsheet_id"`
	Offset        int     `json:"offset"`
	Content       *string `json:"content"`
	Range         string  `json:"range"`
	Render        string  `json:"render"`
	Values        [][]any `json:"values"`
}

// access is the check every tool starts with: it returns the credential
// only if the workspace may use a Google connection for the kind of action
// (the scope its section or it was granted) and the file is one of that
// connection's that its section or it was given, read/write if write.
// workspace is the one the call came from; connection and id are the
// agent's.
func (p *Provider) access(ctx context.Context, workspace string, connection int64, id string, write bool) (*integration.Authorization, integration.Resource, error) {
	if !fileID.MatchString(id) {
		return nil, integration.Resource{}, fmt.Errorf("%q is not a Google Drive file ID; use an ID from %s", id, worker.ToolGoogleListFiles)
	}
	scope := ScopeRead
	if write {
		scope = ScopeWrite
	}
	auth, err := p.auth.Authorize(ctx, integration.Request{Workspace: workspace, Provider: ProviderID, Scope: scope, Connection: connection})
	if err != nil {
		return nil, integration.Resource{}, explain(err)
	}
	res, err := auth.Resource(id, write)
	if err != nil {
		return nil, integration.Resource{}, explain(err)
	}
	return auth, res, nil
}

// explain tells the agent what to do about a refusal: nothing but tell
// the user.
func explain(err error) error {
	if errors.Is(err, integration.ErrDenied) {
		return fmt.Errorf("%w. Nothing was done. Only the user can change this, in Mosso: do not try another way, say what you need in your reply", err)
	}
	return err
}

// CallTool implements integration.ToolProvider.
func (p *Provider) CallTool(ctx context.Context, workspace, name string, raw []byte) (any, error) {
	var a toolArgs
	if len(bytes.TrimSpace(raw)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		dec.UseNumber() // cell values keep their digits
		if err := dec.Decode(&a); err != nil {
			return nil, fmt.Errorf("invalid arguments for %s: %v", name, err)
		}
	}
	if a.Connection < 0 {
		return nil, errors.New("connection must be a connection ID")
	}
	switch name {
	case worker.ToolGoogleListFiles:
		return p.listFiles(ctx, workspace, a)
	case worker.ToolGoogleGetFile:
		return p.getFile(ctx, workspace, a)
	case worker.ToolGoogleReadFile:
		return p.readFile(ctx, workspace, a)
	case worker.ToolGoogleUpdateFile:
		return p.updateFile(ctx, workspace, a)
	case worker.ToolGoogleSheetsGet:
		return p.sheetsGet(ctx, workspace, a)
	case worker.ToolGoogleSheetsRead:
		return p.sheetsRead(ctx, workspace, a)
	case worker.ToolGoogleSheetsUpdate, worker.ToolGoogleSheetsAppend:
		return p.sheetsWrite(ctx, workspace, a, name == worker.ToolGoogleSheetsAppend)
	}
	return nil, fmt.Errorf("unknown tool %q", name)
}

// listFiles returns what this workspace may use, and how: the files its
// grant gives, not the connection's whole selection.
// It asks Google nothing.
func (p *Provider) listFiles(ctx context.Context, workspace string, a toolArgs) (any, error) {
	req := integration.Request{Workspace: workspace, Provider: ProviderID, Scope: ScopeRead, Connection: a.Connection}
	auth, err := p.auth.Authorize(ctx, req)
	if err != nil {
		// A workspace that may only write still sees what it may write.
		req.Scope = ScopeWrite
		var werr error
		if auth, werr = p.auth.Authorize(ctx, req); werr != nil {
			return nil, explain(err)
		}
	}
	canRead, canWrite := slices.Contains(auth.Scopes, ScopeRead), slices.Contains(auth.Scopes, ScopeWrite)
	files := []map[string]any{}
	for _, r := range auth.Resources {
		// What this workspace can do with the file: its own scopes and
		// the file's setting both count.
		var can []string
		if canRead {
			can = append(can, "read")
		}
		if canWrite && r.Access == integration.AccessWrite {
			can = append(can, "write")
		}
		if len(can) == 0 {
			continue
		}
		files = append(files, map[string]any{"id": r.ID, "name": r.Name, "kind": r.Kind, "url": r.URL, "access": can})
	}
	out := map[string]any{"connection": map[string]any{"id": auth.Connection.ID, "account": auth.Connection.Label}, "files": files}
	if len(files) == 0 {
		out["note"] = "The user has not allowed this workspace to use any file. They choose the files for a section or a workspace in Mosso."
	}
	return out, nil
}

func (p *Provider) getFile(ctx context.Context, workspace string, a toolArgs) (any, error) {
	auth, res, err := p.access(ctx, workspace, a.Connection, a.FileID, false)
	if err != nil {
		return nil, err
	}
	f, err := p.file(ctx, auth.Credential, res.ID)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"id": f.ID, "name": f.Name, "mime_type": f.MimeType, "kind": kind(f.MimeType), "size": f.Size,
		"modified_time": f.Modified, "url": f.Link, "trashed": f.Trashed, "access": res.Access,
	}, nil
}

func (p *Provider) readFile(ctx context.Context, workspace string, a toolArgs) (any, error) {
	if a.Offset < 0 {
		return nil, errors.New("offset must not be negative")
	}
	auth, res, err := p.access(ctx, workspace, a.Connection, a.FileID, false)
	if err != nil {
		return nil, err
	}
	f, err := p.file(ctx, auth.Credential, res.ID)
	if err != nil {
		return nil, err
	}
	base := p.cfg.DriveURL + "/files/" + res.ID
	var u, as string
	switch {
	case f.MimeType == mimeDoc:
		u, as = base+"/export?mimeType="+url.QueryEscape("text/markdown"), "text/markdown"
	case f.MimeType == mimeSheet:
		u, as = base+"/export?mimeType="+url.QueryEscape("text/csv"), "text/csv"
	case f.MimeType == mimeSlides:
		u, as = base+"/export?mimeType="+url.QueryEscape("text/plain"), "text/plain"
	case strings.HasPrefix(f.MimeType, googleApps):
		return nil, fmt.Errorf("%q is a %s, which Mosso cannot read as text", f.Name, f.MimeType)
	default:
		u, as = base+"?alt=media&supportsAllDrives=true", f.MimeType
	}
	resp, err := p.do(ctx, auth.Credential, http.MethodGet, u, "", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxDownloadBytes+1))
	switch {
	case err != nil:
		return nil, errors.New("Mosso could not read the file from Google")
	case len(raw) > maxDownloadBytes:
		return nil, fmt.Errorf("%q is larger than %d MB, which is more than Mosso reads", f.Name, maxDownloadBytes>>20)
	case !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0:
		return nil, fmt.Errorf("%q (%s) is not text; Mosso only returns text", f.Name, f.MimeType)
	}
	text := string(raw)
	start := min(a.Offset, len(text))
	for start < len(text) && !utf8.RuneStart(text[start]) {
		start++
	}
	// As much as fits in one answer: encoding can lengthen it.
	n := min(chunkBytes, len(text)-start)
	for {
		for n > 0 && start+n < len(text) && !utf8.RuneStart(text[start+n]) {
			n--
		}
		if enc, _ := json.Marshal(text[start : start+n]); len(enc) <= maxChunkJSON || n == 0 {
			break
		}
		n /= 2
	}
	out := map[string]any{
		"id": f.ID, "name": f.Name, "mime_type": f.MimeType, "content_type": as,
		"content": text[start : start+n], "offset": start, "total_bytes": len(text),
	}
	if start+n < len(text) {
		out["next_offset"] = start + n
		out["note"] = "There is more: call again with offset set to next_offset."
	}
	return out, nil
}

func (p *Provider) updateFile(ctx context.Context, workspace string, a toolArgs) (any, error) {
	switch {
	case a.Content == nil:
		return nil, errors.New("content is required")
	case len(*a.Content) > maxUploadBytes:
		return nil, fmt.Errorf("content must be at most %d bytes", maxUploadBytes)
	case !utf8.ValidString(*a.Content):
		return nil, errors.New("content must be text")
	}
	auth, res, err := p.access(ctx, workspace, a.Connection, a.FileID, true)
	if err != nil {
		return nil, err
	}
	f, err := p.file(ctx, auth.Credential, res.ID)
	switch {
	case err != nil:
		return nil, err
	case f.MimeType == mimeSheet:
		return nil, fmt.Errorf("%q is a Google spreadsheet: change it with %s or %s", f.Name, worker.ToolGoogleSheetsUpdate, worker.ToolGoogleSheetsAppend)
	case strings.HasPrefix(f.MimeType, googleApps):
		return nil, fmt.Errorf("%q is a %s; Mosso only replaces the content of plain files, not of Google Docs or Slides", f.Name, f.MimeType)
	case f.Trashed:
		return nil, fmt.Errorf("%q is in the trash", f.Name)
	}
	// The file keeps its type.
	mime := f.MimeType
	if mime == "" {
		mime = "text/plain"
	}
	var updated driveFile
	resp, err := p.do(ctx, auth.Credential, http.MethodPatch,
		p.cfg.UploadURL+"/files/"+res.ID+"?uploadType=media&supportsAllDrives=true&fields="+url.QueryEscape(fileFields), mime, []byte(*a.Content))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&updated)
	return map[string]any{"id": res.ID, "name": f.Name, "bytes": len(*a.Content), "modified_time": updated.Modified, "url": f.Link}, nil
}

// sheetURL is the Sheets API URL of a spreadsheet. id is a selected
// resource's ID, which matched fileID.
func (p *Provider) sheetURL(id string) string { return p.cfg.SheetsURL + "/spreadsheets/" + id }

// checkRange checks a range in A1 notation enough to put it in a URL
// path; Google checks the rest. A range names cells of the spreadsheet the
// URL names, never of another one.
func checkRange(r string) (string, error) {
	r = strings.TrimSpace(r)
	if r == "" || len(r) > maxRangeLen || strings.IndexFunc(r, unicode.IsControl) >= 0 {
		return "", errors.New("range must be in A1 notation, for example Sheet1!A1:D20")
	}
	// A sheet's name may contain a slash, which is escaped below; a name
	// that would read as a path going up is refused all the same, in case
	// anything between Mosso and the API unescapes it.
	for _, seg := range strings.FieldsFunc(r, func(c rune) bool { return c == '/' || c == '\\' }) {
		if seg == "." || seg == ".." {
			return "", errors.New("range must be in A1 notation, for example Sheet1!A1:D20")
		}
	}
	return url.PathEscape(r), nil
}

func (p *Provider) sheetsGet(ctx context.Context, workspace string, a toolArgs) (any, error) {
	auth, res, err := p.access(ctx, workspace, a.Connection, a.SpreadsheetID, false)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Properties struct {
			Title string `json:"title"`
		} `json:"properties"`
		Sheets []struct {
			Properties struct {
				ID    int64  `json:"sheetId"`
				Title string `json:"title"`
				Index int    `json:"index"`
				Grid  struct {
					Rows    int `json:"rowCount"`
					Columns int `json:"columnCount"`
				} `json:"gridProperties"`
			} `json:"properties"`
		} `json:"sheets"`
	}
	fields := "properties.title,sheets.properties(sheetId,title,index,gridProperties(rowCount,columnCount))"
	if err := p.getJSON(ctx, auth.Credential, p.sheetURL(res.ID)+"?fields="+url.QueryEscape(fields), &doc); err != nil {
		return nil, notASheet(err, res)
	}
	sheets := []map[string]any{}
	for _, s := range doc.Sheets {
		sheets = append(sheets, map[string]any{"title": s.Properties.Title, "sheet_id": s.Properties.ID, "index": s.Properties.Index, "rows": s.Properties.Grid.Rows, "columns": s.Properties.Grid.Columns})
	}
	return map[string]any{"spreadsheet_id": res.ID, "title": doc.Properties.Title, "sheets": sheets, "url": res.URL, "access": res.Access}, nil
}

// notASheet explains the Sheets API's answer for a file that is not a
// Google spreadsheet.
func notASheet(err error, res integration.Resource) error {
	var api *apiError
	if errors.As(err, &api) && res.Kind != "spreadsheet" && (api.Status == http.StatusBadRequest || api.Status == http.StatusNotFound) {
		return fmt.Errorf("%q is not a Google spreadsheet (it is a %s); read it with %s: %w", res.Name, res.Kind, worker.ToolGoogleReadFile, err)
	}
	return err
}

func (p *Provider) sheetsRead(ctx context.Context, workspace string, a toolArgs) (any, error) {
	rng, err := checkRange(a.Range)
	if err != nil {
		return nil, err
	}
	render, ok := map[string]string{"": "FORMATTED_VALUE", "formatted": "FORMATTED_VALUE", "unformatted": "UNFORMATTED_VALUE", "formula": "FORMULA"}[a.Render]
	if !ok {
		return nil, errors.New(`render must be "formatted", "unformatted" or "formula"`)
	}
	auth, res, err := p.access(ctx, workspace, a.Connection, a.SpreadsheetID, false)
	if err != nil {
		return nil, err
	}
	var got struct {
		Range  string  `json:"range"`
		Values [][]any `json:"values"`
	}
	if err := p.getJSON(ctx, auth.Credential, p.sheetURL(res.ID)+"/values/"+rng+"?valueRenderOption="+render, &got); err != nil {
		return nil, notASheet(err, res)
	}
	if got.Values == nil {
		got.Values = [][]any{}
	}
	return map[string]any{"spreadsheet_id": res.ID, "range": got.Range, "values": got.Values, "rows": len(got.Values)}, nil
}

func (p *Provider) sheetsWrite(ctx context.Context, workspace string, a toolArgs, appendRows bool) (any, error) {
	rng, err := checkRange(a.Range)
	if err != nil {
		return nil, err
	}
	cells := 0
	for _, row := range a.Values {
		cells += len(row)
		for _, v := range row {
			switch v.(type) {
			case nil, string, bool, json.Number:
			default:
				return nil, errors.New("values must be rows of strings, numbers, booleans or null")
			}
		}
	}
	switch {
	case cells == 0:
		return nil, errors.New("values is empty: give the rows to write")
	case cells > maxCells:
		return nil, fmt.Errorf("values has more than %d cells; write in several calls", maxCells)
	}
	auth, res, err := p.access(ctx, workspace, a.Connection, a.SpreadsheetID, true)
	if err != nil {
		return nil, err
	}
	// Always as given, never parsed: a string that starts with "=" is
	// stored as text, not as a formula. A formula would be evaluated by
	// Google with the spreadsheet's own reach (other spreadsheets linked to
	// it, the web), which no grant here could bound, so the agent is given
	// no way to have one evaluated.
	const input = "RAW"
	type updated struct {
		Range   string `json:"updatedRange"`
		Rows    int    `json:"updatedRows"`
		Columns int    `json:"updatedColumns"`
		Cells   int    `json:"updatedCells"`
	}
	body := map[string]any{"values": a.Values}
	var u updated
	if appendRows {
		var got struct {
			Updates updated `json:"updates"`
		}
		err = p.sendJSON(ctx, auth.Credential, http.MethodPost, p.sheetURL(res.ID)+"/values/"+rng+":append?insertDataOption=INSERT_ROWS&valueInputOption="+input, body, &got)
		u = got.Updates
	} else {
		err = p.sendJSON(ctx, auth.Credential, http.MethodPut, p.sheetURL(res.ID)+"/values/"+rng+"?valueInputOption="+input, body, &u)
	}
	if err != nil {
		return nil, notASheet(err, res)
	}
	return map[string]any{"spreadsheet_id": res.ID, "updated_range": u.Range, "updated_rows": u.Rows, "updated_columns": u.Columns, "updated_cells": u.Cells, "url": res.URL}, nil
}
