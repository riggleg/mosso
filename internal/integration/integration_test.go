package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type testProvider struct{ info Info }

func (p testProvider) Info() Info { return p.info }
func (p testProvider) Connect(context.Context, ConnectRequest) (Account, error) {
	return Account{}, errors.New("not used")
}

func TestRegistryChecksProviders(t *testing.T) {
	good := Info{ID: "tracker", Name: "Tracker", Scopes: []Scope{{ID: "issues:read", Name: "Read issues"}}, Fields: []Field{{ID: "token", Label: "Token", Secret: true}}}
	var r Registry
	if r.Provider("tracker") != nil || len(r.Infos()) != 0 {
		t.Fatal("an empty registry has providers")
	}
	if err := r.Register(testProvider{good}); err != nil {
		t.Fatal(err)
	}
	if r.Provider("tracker") == nil || r.Provider("other") != nil {
		t.Fatal("lookup by ID is wrong")
	}
	for name, edit := range map[string]func(*Info){
		"duplicate":       func(*Info) {},
		"bad ID":          func(i *Info) { i.ID = "Tracker 2" },
		"no name":         func(i *Info) { i.ID, i.Name = "other", "" },
		"no scopes":       func(i *Info) { i.ID, i.Scopes = "other", nil },
		"bad scope":       func(i *Info) { i.ID, i.Scopes = "other", []Scope{{ID: "Read Issues"}} },
		"duplicate scope": func(i *Info) { i.ID, i.Scopes = "other", []Scope{{ID: "a"}, {ID: "a"}} },
		"bad field":       func(i *Info) { i.ID, i.Fields = "other", []Field{{ID: ""}} },
	} {
		info := good
		edit(&info)
		if err := r.Register(testProvider{info}); err == nil {
			t.Errorf("%s: registered", name)
		}
	}
	if got := r.Infos(); len(got) != 1 || got[0].ID != "tracker" {
		t.Fatalf("Infos = %+v", got)
	}
}

func TestNormalizeScopes(t *testing.T) {
	allowed := []string{"read", "write", "admin"}
	got, err := NormalizeScopes([]string{"write", "read", "write"}, allowed)
	if err != nil || !reflect.DeepEqual(got, []string{"read", "write"}) {
		t.Fatalf("got %v, %v", got, err)
	}
	if _, err := NormalizeScopes([]string{"read", "delete"}, allowed); err == nil {
		t.Fatal("an unknown scope was accepted")
	}
	if got, err := NormalizeScopes(nil, allowed); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("no scopes: got %#v, %v", got, err)
	}
}

// TestResolve: a workspace's grant decides alone, else its section's,
// else there is no access; scopes never exceed the connection's.
func TestResolve(t *testing.T) {
	conn := []string{"read", "write"}
	on := func(scopes ...string) *Grant { return &Grant{Enabled: true, Scopes: scopes} }
	off := &Grant{}
	for _, tc := range []struct {
		name               string
		section, workspace *Grant
		want               Access
	}{
		{"no grants", nil, nil, Access{Source: SourceNone}},
		{"section only", on("read"), nil, Access{Enabled: true, Scopes: []string{"read"}, Source: SourceSection}},
		{"workspace only", nil, on("write"), Access{Enabled: true, Scopes: []string{"write"}, Source: SourceWorkspace}},
		{"workspace switches the section's off", on("read", "write"), off, Access{Source: SourceWorkspace}},
		{"workspace narrows the section's", on("read", "write"), on("read"), Access{Enabled: true, Scopes: []string{"read"}, Source: SourceWorkspace}},
		{"workspace widens the section's", on("read"), on("read", "write"), Access{Enabled: true, Scopes: []string{"read", "write"}, Source: SourceWorkspace}},
		{"scopes the connection lacks are dropped", on("read", "admin"), nil, Access{Enabled: true, Scopes: []string{"read"}, Source: SourceSection}},
		{"none of the connection's scopes is no access", on("admin"), nil, Access{Source: SourceSection}},
		{"a disabled grant gives no scopes", &Grant{Enabled: false, Scopes: []string{"read"}}, nil, Access{Source: SourceSection}},
	} {
		got := Resolve(conn, tc.section, tc.workspace)
		if got.Scopes == nil {
			t.Errorf("%s: Scopes is nil; it must encode as []", tc.name)
		}
		if tc.want.Scopes == nil {
			tc.want.Scopes = []string{}
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestSelect(t *testing.T) {
	cand := func(id int64, enabled bool, scopes ...string) Candidate {
		return Candidate{Connection: Connection{ID: id, Provider: "tracker"}, Access: Access{Enabled: enabled, Scopes: scopes}}
	}
	req := Request{Workspace: "w", Provider: "tracker", Scope: "read"}
	for _, tc := range []struct {
		name       string
		candidates []Candidate
		req        Request
		want       int64  // the connection chosen, 0 for denied
		why        string // part of the refusal
	}{
		{"nothing connected", nil, req, 0, "no tracker account is connected"},
		{"not enabled", []Candidate{cand(1, false)}, req, 0, "not enabled"},
		{"enabled without the scope", []Candidate{cand(1, true, "write")}, req, 0, `does not include the scope "read"`},
		{"enabled with the scope", []Candidate{cand(1, true, "read", "write")}, req, 1, ""},
		{"the one with the scope", []Candidate{cand(1, true, "write"), cand(2, true, "read"), cand(3, false)}, req, 2, ""},
		{"several with the scope", []Candidate{cand(1, true, "read"), cand(2, true, "read")}, req, 0, "several"},
		{"several, one named", []Candidate{cand(1, true, "read"), cand(2, true, "read")}, Request{Provider: "tracker", Scope: "read", Connection: 2}, 2, ""},
		{"named but not enabled", []Candidate{cand(1, true, "read"), cand(2, false)}, Request{Provider: "tracker", Scope: "read", Connection: 2}, 0, "not enabled"},
		{"named but unknown", []Candidate{cand(1, true, "read")}, Request{Provider: "tracker", Scope: "read", Connection: 9}, 0, "does not exist"},
		{"no scope asked for", []Candidate{cand(1, true, "read")}, Request{Provider: "tracker"}, 0, "no scope"},
	} {
		got, err := Select(tc.candidates, tc.req)
		switch {
		case tc.want != 0 && (err != nil || got.Connection.ID != tc.want):
			t.Errorf("%s: got connection %d, %v; want %d", tc.name, got.Connection.ID, err, tc.want)
		case tc.want == 0 && (!errors.Is(err, ErrDenied) || !strings.Contains(err.Error(), tc.why)):
			t.Errorf("%s: err = %v; want a denial mentioning %q", tc.name, err, tc.why)
		}
	}
}

func TestCredentialDoesNotLeak(t *testing.T) {
	c := Credential("s3cret-value")
	b, _ := json.Marshal(struct{ C Credential }{c})
	for _, s := range []string{fmt.Sprint(c), fmt.Sprintf("%v %s %q %#v %+v", c, c, c, c, struct{ C Credential }{c}), string(b)} {
		if strings.Contains(s, "s3cret") {
			t.Fatalf("the credential leaked: %s", s)
		}
	}
	if c.Reveal() != "s3cret-value" {
		t.Fatal("Reveal lost the value")
	}
}

func TestSecretStores(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "secrets")
	for name, s := range map[string]SecretStore{"file": NewFileStore(dir), "memory": NewMemoryStore()} {
		ctx := context.Background()
		if _, err := s.Get(ctx, "integration-1"); !errors.Is(err, ErrNoSecret) {
			t.Fatalf("%s: missing secret: err = %v", name, err)
		}
		cred := Credential("tok en\n\"with\" 'odd' \\ characters")
		if err := s.Set(ctx, "integration-1", cred); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := s.Set(ctx, "integration-2", "other"); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got, err := s.Get(ctx, "integration-1"); err != nil || got != cred {
			t.Fatalf("%s: got %q, %v", name, got.Reveal(), err)
		}
		if err := s.Set(ctx, "integration-1", "replaced"); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got, _ := s.Get(ctx, "integration-1"); got != "replaced" {
			t.Fatalf("%s: not replaced: %q", name, got.Reveal())
		}
		if err := s.Set(ctx, "integration-3", ""); err == nil {
			t.Fatalf("%s: stored an empty credential", name)
		}
		if err := s.Set(ctx, "integration-3", Credential(strings.Repeat("x", MaxCredentialBytes+1))); err == nil {
			t.Fatalf("%s: stored an oversized credential", name)
		}
		if err := s.Delete(ctx, "integration-1"); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := s.Delete(ctx, "integration-1"); err != nil {
			t.Fatalf("%s: deleting a missing secret: %v", name, err)
		}
		if _, err := s.Get(ctx, "integration-1"); !errors.Is(err, ErrNoSecret) {
			t.Fatalf("%s: still there after delete: %v", name, err)
		}
		if got, _ := s.Get(ctx, "integration-2"); got != "other" {
			t.Fatalf("%s: deleting one secret touched another", name)
		}
		if s.Describe() == "" {
			t.Fatalf("%s: no description", name)
		}
	}
}

// TestFileStoreIsPrivate: credentials are files only their owner can
// read, and names cannot reach outside the directory.
func TestFileStoreIsPrivate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "secrets")
	s := NewFileStore(dir)
	ctx := context.Background()
	if err := s.Set(ctx, "integration-1", "tok"); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("directory mode = %v, %v", fi.Mode().Perm(), err)
	}
	if fi, err := os.Stat(filepath.Join(dir, "integration-1")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("file mode = %v, %v", fi.Mode().Perm(), err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatalf("leftover files: %v", entries)
	}
	for _, name := range []string{"", "../x", "a/b", ".tmp-1", "UPPER", strings.Repeat("a", 65)} {
		if err := s.Set(ctx, name, "tok"); err == nil {
			t.Errorf("Set accepted the name %q", name)
		}
		if _, err := s.Get(ctx, name); err == nil || errors.Is(err, ErrNoSecret) {
			t.Errorf("Get accepted the name %q: %v", name, err)
		}
		if err := s.Delete(ctx, name); err == nil {
			t.Errorf("Delete accepted the name %q", name)
		}
	}
}
