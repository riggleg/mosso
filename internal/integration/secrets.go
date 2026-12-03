package integration

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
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
	// Ready returns nil if credentials can be stored and read, or the
	// reason they cannot (for the user: what to configure). Delete works
	// either way.
	Ready() error
}

// ErrNoSecret means no credential is stored under a name.
var ErrNoSecret = errors.New("no stored credential")

// ErrUnreadable means a stored credential cannot be decrypted: it was
// written under another key, or it was modified.
var ErrUnreadable = errors.New("the stored credential cannot be decrypted: it was stored under a different encryption key, or it was changed")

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

// The encryption key of the credential files, where there is no Keychain.
// Mosso never creates or saves it: whoever runs Mosso supplies it, from a
// secrets manager, a systemd credential, a container secret or the like.
const (
	// EnvSecretsKey holds the key itself: 32 random bytes in base64, for
	// example from `openssl rand -base64 32`.
	EnvSecretsKey = "MOSSO_SECRETS_KEY"
	// EnvSecretsKeyFile names a file that holds the key in the same form.
	EnvSecretsKeyFile = "MOSSO_SECRETS_KEY_FILE"
)

// ErrNoKey means no encryption key is configured, so credentials can
// neither be stored nor read.
var ErrNoKey = errors.New("no encryption key for credentials is configured: set " + EnvSecretsKey + " (or " + EnvSecretsKeyFile +
	") to 32 random bytes in base64, kept outside Mosso's data directory, and restart Mosso")

// KeyFromEnv reads the encryption key from the environment. It returns
// ErrNoKey if none is configured, and another error if what is configured
// is not a key; the error never contains the value.
func KeyFromEnv() ([]byte, error) {
	v, file := os.Getenv(EnvSecretsKey), os.Getenv(EnvSecretsKeyFile)
	switch {
	case v != "" && file != "":
		return nil, fmt.Errorf("set %s or %s, not both", EnvSecretsKey, EnvSecretsKeyFile)
	case file != "":
		b, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("read the encryption key for credentials (%s): %w", EnvSecretsKeyFile, err)
		}
		v = string(b)
	case v == "":
		return nil, ErrNoKey
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(v))
	if err != nil || len(key) != keyBytes {
		return nil, fmt.Errorf("the encryption key for credentials (%s or %s) must be %d random bytes in base64, for example from `openssl rand -base64 %d`",
			EnvSecretsKey, EnvSecretsKeyFile, keyBytes, keyBytes)
	}
	return key, nil
}

// DefaultSecretStore is where a Mosso server keeps credentials: the macOS
// login Keychain where there is one, otherwise encrypted files in
// dataDir/secrets under the key from the environment (see
// NewEncryptedFileStore). Without a usable key the store it returns is
// not Ready: nothing is ever stored unencrypted instead.
func DefaultSecretStore(dataDir string) SecretStore {
	if keychain.Available() {
		return keychainStore{}
	}
	dir := filepath.Join(dataDir, "secrets")
	key, err := KeyFromEnv()
	if err != nil {
		return &fileStore{dir: dir, keyErr: err}
	}
	s, err := NewEncryptedFileStore(dir, key)
	if err != nil {
		return &fileStore{dir: dir, keyErr: err}
	}
	return s
}

// keychainStore keeps each credential as a generic password of the
// "mosso" service in the login Keychain, which encrypts it at rest.
type keychainStore struct{}

func (keychainStore) Ready() error { return nil }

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

const (
	// keyBytes is the size of the encryption key: AES-256.
	keyBytes = 32
	// fileMagic starts every credential file and names its format:
	// the magic, a random nonce, then the AES-256-GCM ciphertext and tag.
	fileMagic = "mosso-secret-v1\n"
)

// NewEncryptedFileStore keeps each credential in a file in dir, encrypted
// and authenticated with AES-256-GCM under key (32 bytes), with a fresh
// random nonce for every write. The credential's name is authenticated
// with it, so a file renamed or copied over another's is rejected like a
// modified one. The files and the directory are also readable by their
// owner only (0600 and 0700).
//
// The key is not kept in dir: without it the files are useless, and with a
// different key they are rejected, never misread.
func NewEncryptedFileStore(dir string, key []byte) (SecretStore, error) {
	if len(key) != keyBytes {
		return nil, fmt.Errorf("the encryption key for credentials must be %d bytes", keyBytes)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &fileStore{dir: dir, aead: aead}, nil
}

// fileStore is the encrypted file store. Without a key (aead nil) it
// stores and reads nothing, and says why (keyErr); deleting still works,
// so a connection can be revoked even when its key is lost.
type fileStore struct {
	dir    string
	aead   cipher.AEAD
	keyErr error
}

func (s *fileStore) Describe() string {
	return "files encrypted with AES-256-GCM, under the key Mosso is started with, in " + s.dir
}

func (s *fileStore) Ready() error {
	if s.aead == nil {
		return s.keyErr
	}
	return nil
}

func (s *fileStore) Get(_ context.Context, name string) (Credential, error) {
	if err := checkSecret(name, nil); err != nil {
		return "", err
	}
	if err := s.Ready(); err != nil {
		return "", err
	}
	b, err := os.ReadFile(filepath.Join(s.dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return "", ErrNoSecret
	}
	if err != nil {
		return "", fmt.Errorf("read the stored credential: %w", err)
	}
	nonce := s.aead.NonceSize()
	if len(b) < len(fileMagic)+nonce || string(b[:len(fileMagic)]) != fileMagic {
		return "", ErrUnreadable
	}
	b = b[len(fileMagic):]
	plain, err := s.aead.Open(nil, b[:nonce], b[nonce:], []byte(name))
	if err != nil || len(plain) == 0 {
		return "", ErrUnreadable
	}
	return Credential(plain), nil
}

func (s *fileStore) Set(_ context.Context, name string, cred Credential) error {
	if err := checkSecret(name, &cred); err != nil {
		return err
	}
	if err := s.Ready(); err != nil {
		return err
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return fmt.Errorf("store the credential: %w", err)
	}
	out := append([]byte(fileMagic), nonce...)
	out = s.aead.Seal(out, nonce, []byte(cred.Reveal()), []byte(name))
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("store the credential: %w", err)
	}
	// Written under another name first, so a failure cannot leave half a
	// credential under this one. CreateTemp makes the file 0600.
	f, err := os.CreateTemp(s.dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("store the credential: %w", err)
	}
	_, err = f.Write(out)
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

func (s *fileStore) Delete(_ context.Context, name string) error {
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
func (*memoryStore) Ready() error     { return nil }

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
