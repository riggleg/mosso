package integration

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/riggleg/mosso/internal/keychain"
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
		if got.Resources == nil || len(got.Resources) != 0 {
			t.Errorf("%s: Resources = %#v; a grant that names none gives none, as []", tc.name, got.Resources)
		}
		tc.want.Resources = []ResourceGrant{}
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

var testKey = []byte("0123456789abcdef0123456789abcdef")

func encryptedStore(t *testing.T, dir string, key []byte) SecretStore {
	t.Helper()
	s, err := NewEncryptedFileStore(dir, key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSecretStores(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "secrets")
	for name, s := range map[string]SecretStore{"file": encryptedStore(t, dir, testKey), "memory": NewMemoryStore()} {
		ctx := context.Background()
		if err := s.Ready(); err != nil {
			t.Fatalf("%s: not ready: %v", name, err)
		}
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

// TestFileStoreIsPrivate: credential files are readable by their owner
// only, and names cannot reach outside the directory.
func TestFileStoreIsPrivate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "secrets")
	s := encryptedStore(t, dir, testKey)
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

// TestFileStoreEncrypts: credential files are encrypted and
// authenticated. Nothing of the credential is on disk in the clear, and a
// file that was changed, moved to another name, written by another key or
// not written by Mosso at all is rejected rather than misread.
func TestFileStoreEncrypts(t *testing.T) {
	dir := t.TempDir()
	s := encryptedStore(t, dir, testKey)
	ctx := context.Background()
	const secret = "s3cret-credential-value"
	read := func(name string) []byte {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if err := s.Set(ctx, "integration-a", secret); err != nil {
		t.Fatal(err)
	}
	first := read("integration-a")
	if bytes.Contains(first, []byte(secret)) || bytes.Contains(first, []byte("s3cret")) {
		t.Fatal("the credential is on disk in the clear")
	}
	// A fresh nonce every time: the same credential never encrypts to
	// the same bytes.
	if err := s.Set(ctx, "integration-a", secret); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(first, read("integration-a")) {
		t.Fatal("two writes of a credential produced the same file: the nonce is reused")
	}

	// Another key.
	other := encryptedStore(t, dir, []byte("another-key-another-key-another!"))
	if _, err := other.Get(ctx, "integration-a"); !errors.Is(err, ErrUnreadable) {
		t.Fatalf("read with another key: %v", err)
	}
	// Every byte matters: flip one anywhere and the file is rejected.
	good := read("integration-a")
	for _, i := range []int{0, len(fileMagic), len(fileMagic) + 12, len(good) - 1} {
		bad := bytes.Clone(good)
		bad[i] ^= 1
		if err := os.WriteFile(filepath.Join(dir, "integration-a"), bad, 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := s.Get(ctx, "integration-a"); !errors.Is(err, ErrUnreadable) {
			t.Fatalf("byte %d changed: got %q, %v", i, got.Reveal(), err)
		}
	}
	// A valid file under another credential's name.
	if err := os.WriteFile(filepath.Join(dir, "integration-b"), good, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, "integration-b"); !errors.Is(err, ErrUnreadable) {
		t.Fatalf("a file moved to another name: %v", err)
	}
	// Plaintext, truncated and empty files, such as an unencrypted store
	// would have left.
	for _, content := range []string{secret, fileMagic, fileMagic + "short", ""} {
		if err := os.WriteFile(filepath.Join(dir, "integration-c"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := s.Get(ctx, "integration-c"); !errors.Is(err, ErrUnreadable) {
			t.Fatalf("file %q: got %q, %v", content, got.Reveal(), err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "integration-a"), good, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Get(ctx, "integration-a"); err != nil || got != secret {
		t.Fatalf("the unchanged file: %v", err)
	}
	for _, key := range [][]byte{nil, []byte("short"), bytes.Repeat([]byte("k"), 33)} {
		if _, err := NewEncryptedFileStore(dir, key); err == nil {
			t.Errorf("a %d-byte key was accepted", len(key))
		}
	}
}

// TestNoKeyNoStorage: without a key, or with one that is not a key, the
// default store on a system without a Keychain stores and reads nothing
// (there is no unencrypted fallback) and says what to configure; deleting
// still works.
func TestNoKeyNoStorage(t *testing.T) {
	if keychain.Available() {
		t.Skip("this system keeps credentials in the Keychain")
	}
	ctx := context.Background()
	data := t.TempDir()
	valid := base64.StdEncoding.EncodeToString(testKey)
	keyFile := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(keyFile, []byte(valid+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A credential stored while there was a key.
	t.Setenv(EnvSecretsKey, valid)
	t.Setenv(EnvSecretsKeyFile, "")
	s := DefaultSecretStore(data)
	if err := s.Ready(); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(ctx, "integration-1", "tok"); err != nil {
		t.Fatal(err)
	}

	for name, env := range map[string][2]string{
		"no key":         {"", ""},
		"not base64":     {"not base64 at all!", ""},
		"too short":      {base64.StdEncoding.EncodeToString([]byte("sixteen byte key")), ""},
		"both":           {valid, keyFile},
		"missing file":   {"", filepath.Join(data, "nope")},
		"a passphrase":   {"correct horse battery staple", ""},
		"file, bad key":  {"", writeFile(t, "c2hvcnQ=")},
		"file, no key":   {"", writeFile(t, "")},
		"file, raw key":  {"", writeFile(t, string(testKey))},
		"key with space": {"  ", ""},
	} {
		t.Setenv(EnvSecretsKey, env[0])
		t.Setenv(EnvSecretsKeyFile, env[1])
		s := DefaultSecretStore(data)
		err := s.Ready()
		if err == nil {
			t.Fatalf("%s: the store is ready", name)
		}
		if name == "no key" && !errors.Is(err, ErrNoKey) {
			t.Fatalf("no key: err = %v", err)
		}
		if !strings.Contains(err.Error(), EnvSecretsKey) || (env[0] != "" && strings.TrimSpace(env[0]) != "" && strings.Contains(err.Error(), env[0])) {
			t.Fatalf("%s: err = %v; want one that names %s and not the value", name, err, EnvSecretsKey)
		}
		if err := s.Set(ctx, "integration-2", "tok"); err == nil {
			t.Fatalf("%s: stored a credential", name)
		}
		if _, err := s.Get(ctx, "integration-1"); err == nil || errors.Is(err, ErrNoSecret) {
			t.Fatalf("%s: read a credential: %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(data, "secrets", "integration-2")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: a credential file was written: %v", name, err)
		}
	}

	// The key from a file works like the one from the environment.
	t.Setenv(EnvSecretsKey, "")
	t.Setenv(EnvSecretsKeyFile, keyFile)
	s = DefaultSecretStore(data)
	if got, err := s.Get(ctx, "integration-1"); err != nil || got != "tok" {
		t.Fatalf("with the key file: %v", err)
	}
	// And without a key, what is stored can still be deleted.
	t.Setenv(EnvSecretsKeyFile, "")
	if err := DefaultSecretStore(data).Delete(ctx, "integration-1"); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(filepath.Join(data, "secrets")); len(entries) != 0 {
		t.Fatalf("files left: %v", entries)
	}
}

func writeFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestRegistryChecksOptionalInterfaces: a provider that says it connects
// with OAuth, or limits connections to selected resources, must be able to.
func TestRegistryChecksOptionalInterfaces(t *testing.T) {
	info := Info{ID: "drive", Name: "Drive", Scopes: []Scope{{ID: "files:read", Name: "Read"}}}
	for _, bad := range []Info{
		{ID: info.ID, Name: info.Name, Scopes: info.Scopes, OAuth: true},
		{ID: info.ID, Name: info.Name, Scopes: info.Scopes, Resources: true},
	} {
		var r Registry
		if err := r.Register(testProvider{bad}); err == nil {
			t.Fatalf("registered %+v, which is neither an OAuthProvider nor a ResourceProvider", bad)
		}
	}
}

// TestAuthorizationResource: only the resources selected for the
// connection pass, and only those marked read/write for writing.
func TestAuthorizationResource(t *testing.T) {
	a := &Authorization{
		Connection: Connection{ID: 3, Provider: "drive", Label: "ada@example.com"},
		Resources: []Resource{
			{ID: "sheet-1", Name: "Budget", Access: AccessRead},
			{ID: "sheet-2", Name: "Plan", Access: AccessWrite},
			{ID: "sheet-3", Name: "Odd", Access: "admin"},
		},
	}
	for _, c := range []struct {
		id    string
		write bool
		ok    bool
	}{
		{"sheet-1", false, true}, {"sheet-1", true, false},
		{"sheet-2", false, true}, {"sheet-2", true, true},
		{"sheet-3", false, false}, {"sheet-3", true, false},
		{"sheet-4", false, false}, {"", false, false}, {"SHEET-1", false, false}, {"sheet-1 ", false, false},
	} {
		r, err := a.Resource(c.id, c.write)
		if (err == nil) != c.ok || (err != nil && !errors.Is(err, ErrDenied)) || (err == nil && r.ID != c.id) {
			t.Errorf("Resource(%q, write=%t) = %+v, %v; want ok=%t", c.id, c.write, r, err, c.ok)
		}
	}
	if _, err := (&Authorization{}).Resource("sheet-1", false); !errors.Is(err, ErrDenied) {
		t.Fatalf("a connection with nothing selected: %v", err)
	}
	for id, want := range map[string]bool{"1AbC_d-9": true, "": false, "a/b": false, "a b": false, "a\nb": false, strings.Repeat("a", 257): false} {
		if ValidResourceID(id) != want {
			t.Errorf("ValidResourceID(%q) = %t", id, !want)
		}
	}
}

// TestSelectNamesTheChoices: with several connections the refusal says
// which, so the agent can name one.
func TestSelectNamesTheChoices(t *testing.T) {
	on := Access{Enabled: true, Scopes: []string{"files:read"}}
	_, err := Select([]Candidate{
		{Connection: Connection{ID: 3, Label: "ada@example.com"}, Access: on},
		{Connection: Connection{ID: 5, Label: "work@example.com"}, Access: on},
	}, Request{Provider: "drive", Scope: "files:read"})
	if !errors.Is(err, ErrDenied) || !strings.Contains(err.Error(), "3 (ada@example.com), 5 (work@example.com)") {
		t.Fatalf("err = %v", err)
	}
}

// TestGrantResources: a grant gives the resources it names, and only
// while it is the one that decides and is enabled; what they amount to
// never exceeds the connection's selection.
func TestGrantResources(t *testing.T) {
	conn := []string{"read", "write"}
	rw := func(id, access string) ResourceGrant { return ResourceGrant{ID: id, Access: access} }
	section := &Grant{Enabled: true, Scopes: conn, Resources: []ResourceGrant{rw("a", AccessWrite), rw("b", AccessRead)}}
	if got := Resolve(conn, section, nil).Resources; !reflect.DeepEqual(got, section.Resources) {
		t.Fatalf("the section's resources = %+v", got)
	}
	// The workspace's grant decides alone: its files, not the section's
	// and not both.
	own := &Grant{Enabled: true, Scopes: []string{"read"}, Resources: []ResourceGrant{rw("c", AccessRead)}}
	if got := Resolve(conn, section, own).Resources; !reflect.DeepEqual(got, own.Resources) {
		t.Fatalf("the workspace's resources = %+v", got)
	}
	if got := Resolve(conn, section, &Grant{Enabled: true, Scopes: conn}).Resources; len(got) != 0 {
		t.Fatalf("a workspace grant without resources gives %+v", got)
	}
	for name, a := range map[string]Access{
		"switched off by the workspace": Resolve(conn, section, &Grant{}),
		"a disabled grant":              Resolve(conn, &Grant{Scopes: conn, Resources: section.Resources}, nil),
		"no usable scope":               Resolve(conn, &Grant{Enabled: true, Scopes: []string{"admin"}, Resources: section.Resources}, nil),
	} {
		if a.Enabled || len(a.Resources) != 0 {
			t.Errorf("%s gives %+v", name, a)
		}
	}

	selection := []Resource{{ID: "a", Name: "A", Access: AccessRead}, {ID: "b", Name: "B", Access: AccessWrite}, {ID: "c", Name: "C", Access: AccessWrite}, {ID: "x", Name: "X", Access: "admin"}}
	got := Effective(selection, []ResourceGrant{rw("b", AccessRead), rw("a", AccessWrite), rw("gone", AccessWrite), rw("x", AccessRead), rw("c", "admin")})
	want := []Resource{{ID: "a", Name: "A", Access: AccessRead}, {ID: "b", Name: "B", Access: AccessRead}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Effective = %+v, want %+v", got, want)
	}
	if got := Effective(selection, []ResourceGrant{rw("c", AccessWrite)}); len(got) != 1 || got[0].Access != AccessWrite {
		t.Fatalf("Effective = %+v", got)
	}
	if got := Effective(selection, nil); got == nil || len(got) != 0 {
		t.Fatalf("no grant gives %#v", got)
	}
	if got := Effective(nil, []ResourceGrant{rw("a", AccessWrite)}); len(got) != 0 {
		t.Fatalf("nothing selected, but %+v is given", got)
	}

	norm, err := NormalizeResources([]ResourceGrant{rw("c", AccessWrite), rw("a", AccessRead)}, selection)
	if err != nil || !reflect.DeepEqual(norm, []ResourceGrant{rw("a", AccessRead), rw("c", AccessWrite)}) {
		t.Fatalf("NormalizeResources = %+v, %v", norm, err)
	}
	if norm, err = NormalizeResources(nil, selection); err != nil || norm == nil || len(norm) != 0 {
		t.Fatalf("NormalizeResources(nil) = %#v, %v", norm, err)
	}
	for name, bad := range map[string][]ResourceGrant{
		"more than the selection allows": {rw("a", AccessWrite)},
		"not selected":                   {rw("gone", AccessRead)},
		"named twice":                    {rw("b", AccessRead), rw("b", AccessWrite)},
		"no such access":                 {rw("b", "admin")},
		"no access":                      {rw("b", "")},
	} {
		if _, err := NormalizeResources(bad, selection); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
