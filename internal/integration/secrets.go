package integration

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"

	"github.com/riggleg/mosso/internal/keychain"
)

// SecretStore keeps connections' credentials on the Mosso host, by name.
// Only Mosso's server uses it (to save a credential on connect, read it
// for an Authorizer and delete it on revoke); providers never do.
type SecretStore interface {
	// Get returns the credential, or ErrNoSecret.
	Get(ctx context.Context, name string) (Credential, error)
	// Set saves the credential, replacing any under the name.
	Set(ctx context.Context, name string, cred Credential) error
	// Delete removes the credential; deleting a missing one is not an
	// error.
	Delete(ctx context.Context, name string) error
	// Describe says where the credentials are kept, for the user.
	Describe() string
}

// ErrNoSecret means no credential is stored under a name.
var ErrNoSecret = errors.New("no stored credential")

// MaxCredentialBytes bounds a credential.
const MaxCredentialBytes = 16 << 10

// secretName is the form of the names Mosso uses; it keeps them safe as
// file names and Keychain accounts.
var secretName = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)

func checkSecret(name string, cred *Credential) error {
	if !secretName.MatchString(name) {
		return fmt.Errorf("invalid secret name %q", name)
	}
	if cred != nil && (len(*cred) == 0 || len(*cred) > MaxCredentialBytes) {
		return fmt.Errorf("a credential must be between 1 and %d bytes", MaxCredentialBytes)
	}
	return nil
}

// DefaultSecretStore is where a Mosso server keeps credentials: the macOS
// login Keychain where there is one, otherwise files only their owner can
// read in dataDir/secrets (see NewFileStore).
func DefaultSecretStore(dataDir string) SecretStore {
	if keychain.Available() {
		return keychainStore{}
	}
	return NewFileStore(filepath.Join(dataDir, "secrets"))
}

// keychainStore keeps each credential as a generic password of the
// "mosso" service in the login Keychain, which encrypts it at rest.
type keychainStore struct{}

func (keychainStore) Describe() string {
	return "the macOS Keychain (service " + keychain.Service + ")"
}

func (keychainStore) Get(ctx context.Context, name string) (Credential, error) {
	if err := checkSecret(name, nil); err != nil {
		return "", err
	}
	v, err := keychain.Read(ctx, name)
	if err != nil {
		return "", err
	}
	if v == "" {
		return "", ErrNoSecret
	}
	// Stored encoded: see Set.
	raw, err := base64.RawURLEncoding.DecodeString(v)
	if err != nil {
		return "", errors.New("the stored credential cannot be read")
	}
	return Credential(raw), nil
}

func (keychainStore) Set(ctx context.Context, name string, cred Credential) error {
	if err := checkSecret(name, &cred); err != nil {
		return err
	}
	// keychain.Write does not take spaces, quotes or line breaks, which a
	// credential may contain; base64url has none.
	return keychain.Write(ctx, name, "Mosso integration credential", base64.RawURLEncoding.EncodeToString([]byte(cred.Reveal())))
}

func (keychainStore) Delete(ctx context.Context, name string) error {
	if err := checkSecret(name, nil); err != nil {
		return err
	}
	return keychain.Delete(ctx, name)
}

// NewFileStore keeps each credential in a file in dir. The directory and
// the files are readable by their owner only (0700 and 0600), like Mosso's
// database; the files are not encrypted, so the directory must be on the
// Mosso host's own disk or a private volume.
func NewFileStore(dir string) SecretStore { return fileStore{dir} }

type fileStore struct{ dir string }

func (s fileStore) Describe() string { return "files only your user can read, in " + s.dir }

func (s fileStore) Get(_ context.Context, name string) (Credential, error) {
	if err := checkSecret(name, nil); err != nil {
		return "", err
	}
	b, err := os.ReadFile(filepath.Join(s.dir, name))
	if errors.Is(err, os.ErrNotExist) || (err == nil && len(b) == 0) {
		return "", ErrNoSecret
	}
	if err != nil {
		return "", fmt.Errorf("read the stored credential: %w", err)
	}
	return Credential(b), nil
}

func (s fileStore) Set(_ context.Context, name string, cred Credential) error {
	if err := checkSecret(name, &cred); err != nil {
		return err
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("store the credential: %w", err)
	}
	// Written under another name first, so a failure cannot leave half a
	// credential under this one. CreateTemp makes the file 0600.
	f, err := os.CreateTemp(s.dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("store the credential: %w", err)
	}
	_, err = f.WriteString(cred.Reveal())
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), filepath.Join(s.dir, name))
	}
	if err != nil {
		os.Remove(f.Name())
		return fmt.Errorf("store the credential: %w", err)
	}
	return nil
}

func (s fileStore) Delete(_ context.Context, name string) error {
	if err := checkSecret(name, nil); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(s.dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("delete the stored credential: %w", err)
	}
	return nil
}

// NewMemoryStore keeps credentials in memory until the process ends. It is
// for tests.
func NewMemoryStore() SecretStore { return &memoryStore{m: map[string]Credential{}} }

type memoryStore struct {
	mu sync.Mutex
	m  map[string]Credential
}

func (*memoryStore) Describe() string { return "memory, until Mosso stops" }

func (s *memoryStore) Get(_ context.Context, name string) (Credential, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.m[name]
	if !ok {
		return "", ErrNoSecret
	}
	return c, nil
}

func (s *memoryStore) Set(_ context.Context, name string, cred Credential) error {
	if err := checkSecret(name, &cred); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[name] = cred
	return nil
}

func (s *memoryStore) Delete(_ context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, name)
	return nil
}
