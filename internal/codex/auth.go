package codex

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
)

// SecretName is the name of Mosso's Codex login in the host's secret store
// (the macOS Keychain, or encrypted files; see integration.SecretStore).
const SecretName = "codex-auth"

// MaxAuthBytes bounds an auth.json. It is the secret store's limit too.
const MaxAuthBytes = 16 << 10

// ErrNoAuth means Mosso has no Codex login.
var ErrNoAuth = errors.New("no Codex login configured: sign in with ChatGPT in Settings, or run `mosso auth codex`")

// Auth is the content of the auth.json that `codex login` writes for a
// ChatGPT sign-in: an access token, an ID token and a refresh token. Codex
// refreshes them about every 8 days and writes the new ones back to the
// file; the refresh token is then replaced, so the newest copy must be
// kept (see docs/codex.md). It formats as "[REDACTED]" so it cannot leak
// through fmt, logs or JSON by accident; call Reveal only where the file
// must be written for Codex.
type Auth string

func (Auth) String() string               { return "[REDACTED]" }
func (Auth) GoString() string             { return "[REDACTED]" }
func (Auth) MarshalJSON() ([]byte, error) { return []byte(`"[REDACTED]"`), nil }
func (Auth) MarshalText() ([]byte, error) { return []byte("[REDACTED]"), nil }
func (a Auth) Reveal() string             { return string(a) }

// authFile is the part of auth.json Mosso reads.
type authFile struct {
	// AuthMode is "chatgpt" or "apikey" (older versions of Codex did not
	// write it).
	AuthMode string  `json:"auth_mode"`
	APIKey   *string `json:"OPENAI_API_KEY"`
	Tokens   *struct {
		IDToken      string `json:"id_token"`
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		AccountID    string `json:"account_id"`
	} `json:"tokens"`
	LastRefresh time.Time `json:"last_refresh"`
}

// ParseAuth checks that raw is the auth.json of a ChatGPT sign-in and
// returns it. Its error never contains the content.
func ParseAuth(raw string) (Auth, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", ErrNoAuth
	}
	if len(raw) > MaxAuthBytes {
		return "", errors.New("the Codex auth.json is too large")
	}
	var f authFile
	if err := json.Unmarshal([]byte(raw), &f); err != nil {
		return "", errors.New("the Codex auth.json is not valid JSON")
	}
	if f.AuthMode == "apikey" || f.Tokens == nil || f.Tokens.RefreshToken == "" || f.Tokens.AccessToken == "" {
		if f.AuthMode == "apikey" || (f.APIKey != nil && *f.APIKey != "") {
			return "", errors.New("this Codex login uses an OpenAI API key; Mosso uses a ChatGPT sign-in, so subscription use is not billed per token: sign in with ChatGPT in Settings, or run `mosso auth codex`")
		}
		return "", errors.New("the Codex auth.json has no ChatGPT tokens: sign in again in Settings, or with `mosso auth codex`")
	}
	return Auth(raw), nil
}

func (a Auth) file() authFile {
	var f authFile
	_ = json.Unmarshal([]byte(a), &f)
	return f
}

// LastRefresh is when Codex last refreshed the tokens; zero if unknown.
func (a Auth) LastRefresh() time.Time { return a.file().LastRefresh }

// NewerThan reports whether a was refreshed after b, so it should replace
// b. A login without a refresh time is never newer.
func (a Auth) NewerThan(b Auth) bool { return a.LastRefresh().After(b.LastRefresh()) }

// Hash identifies a login without revealing it: the SHA-256 of its
// content, in hex. The server acknowledges a refreshed login with it.
func (a Auth) Hash() string {
	sum := sha256.Sum256([]byte(a))
	return hex.EncodeToString(sum[:])
}

// authFailure matches the errors Codex reports when its login does not
// work, for example "Your access token could not be refreshed. Please log
// out and sign in again." after another machine used the refresh token.
var authFailure = regexp.MustCompile(`(?i)could not be refreshed|refresh token|sign in again|log ?in again|not logged in|\b401\b|unauthori[sz]ed`)

// IsAuthFailure reports whether a Codex error message says its login did
// not work.
func IsAuthFailure(msg string) bool { return authFailure.MatchString(msg) }

// secrets are the values Redact removes: the tokens, and the file itself.
func (a Auth) secrets() []string {
	out := []string{string(a)}
	if t := a.file().Tokens; t != nil {
		for _, v := range []string{t.AccessToken, t.RefreshToken, t.IDToken} {
			if len(v) >= 8 {
				out = append(out, v)
			}
		}
	}
	return out
}

// Redact replaces every occurrence of the tokens in s with "[REDACTED]".
func (a Auth) Redact(s string) string {
	if a == "" {
		return s
	}
	for _, v := range a.secrets() {
		s = strings.ReplaceAll(s, v, "[REDACTED]")
	}
	return s
}
