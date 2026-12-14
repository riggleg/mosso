package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/riggleg/mosso/internal/codex"
	"github.com/riggleg/mosso/internal/integration"
)

// Signing in to Codex from the web UI: Settings starts the official
// `codex login --device-auth` on this machine (codex.Login, as `mosso auth
// codex --device-auth` does), shows the verification URL and one-time code
// it prints, and stores the login once the user has entered the code. The
// page polls GET /codex/auth until then. See docs/codex.md.

// codexLoginTimeout bounds a sign-in; Codex's device codes expire after 15
// minutes.
const codexLoginTimeout = 16 * time.Minute

// codexLoginWait is how long POST /codex/auth/login waits for Codex to
// print the code before answering; the page polls after that.
var codexLoginWait = 30 * time.Second

// codexSignIn is a sign-in in progress, or one that failed. Its fields are
// guarded by Server.mu.
type codexSignIn struct {
	cancel    context.CancelFunc
	ready     chan struct{} // closed when the code is known or the login ended
	readyOnce sync.Once
	code      codex.DeviceCode
	expiresAt time.Time
	err       string // set when it failed
}

func (l *codexSignIn) markReady() { l.readyOnce.Do(func() { close(l.ready) }) }

// view is the login as GET /codex/auth reports it.
func (l *codexSignIn) view() map[string]any {
	switch {
	case l.err != "":
		return map[string]any{"state": "failed", "error": l.err}
	case l.code.Code == "":
		return map[string]any{"state": "starting"}
	}
	return map[string]any{"state": "waiting", "url": l.code.URL, "code": l.code.Code, "expires_at": l.expiresAt}
}

// deviceOutput collects what `codex login --device-auth` prints and calls
// found once with the URL and code.
type deviceOutput struct {
	mu    sync.Mutex
	buf   strings.Builder
	done  bool
	found func(codex.DeviceCode)
}

func (o *deviceOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.buf.Len() < 64<<10 {
		o.buf.Write(p)
	}
	if !o.done {
		if dc, ok := codex.ParseDeviceCode(o.buf.String()); ok {
			o.done = true
			o.found(dc)
		}
	}
	return len(p), nil
}

// lastLine is the last line Codex printed, for an error message.
func (o *deviceOutput) lastLine() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	lines := strings.Split(codex.StripANSI(o.buf.String()), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			return l
		}
	}
	return ""
}

// startCodexLogin starts a sign-in (POST /codex/auth/login), or returns the
// one in progress, with its URL and code once Codex printed them.
func (s *Server) startCodexLogin(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	secrets := s.secrets
	l := s.codexSignIn
	if l == nil || l.err != "" {
		if secrets == nil {
			s.mu.Unlock()
			writeError(w, http.StatusServiceUnavailable, "Mosso keeps the Codex login next to its database, which is not open")
			return
		}
		if err := secrets.Ready(); err != nil {
			s.mu.Unlock()
			writeError(w, http.StatusServiceUnavailable, "Mosso cannot store the Codex login: "+err.Error())
			return
		}
		ctx, cancel := context.WithTimeout(s.ctx, codexLoginTimeout)
		l = &codexSignIn{cancel: cancel, ready: make(chan struct{})}
		s.codexSignIn = l
		go s.runCodexLogin(ctx, l)
	}
	s.mu.Unlock()

	t := time.NewTimer(codexLoginWait)
	defer t.Stop()
	select {
	case <-l.ready:
	case <-t.C:
	case <-r.Context().Done():
		return
	}
	s.mu.Lock()
	v := l.view()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, v)
}

// runCodexLogin runs Codex's device code sign-in and stores the login.
func (s *Server) runCodexLogin(ctx context.Context, l *codexSignIn) {
	defer l.cancel()
	out := &deviceOutput{found: func(dc codex.DeviceCode) {
		s.mu.Lock()
		l.code, l.expiresAt = dc, time.Now().Add(dc.Expires)
		s.mu.Unlock()
		l.markReady()
	}}
	auth, err := codex.Login(ctx, true, nil, out)
	if err == nil {
		s.mu.Lock()
		current := s.codexSignIn == l
		s.mu.Unlock()
		if current {
			err = s.storeCodexLogin(auth)
		} else {
			err = context.Canceled
		}
	} else if last := out.lastLine(); last != "" && !errors.Is(err, codex.ErrNotInstalled) && ctx.Err() == nil {
		err = fmt.Errorf("%w: %s", err, last)
	}
	s.mu.Lock()
	switch {
	case s.codexSignIn != l:
		// Cancelled, or replaced.
	case err == nil:
		s.codexSignIn = nil
	case errors.Is(err, context.DeadlineExceeded):
		l.err = "the sign-in timed out: the code expired before it was entered"
	default:
		l.err = err.Error()
	}
	s.mu.Unlock()
	l.markReady()
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("Codex sign-in: %v", err)
	}
}

// storeCodexLogin replaces the stored Codex login with a new sign-in.
func (s *Server) storeCodexLogin(auth codex.Auth) error {
	s.codexAuthMu.Lock()
	defer s.codexAuthMu.Unlock()
	s.mu.Lock()
	secrets := s.secrets
	s.mu.Unlock()
	if err := secrets.Set(s.ctx, codex.SecretName, integration.Credential(auth.Reveal())); err != nil {
		return fmt.Errorf("store the Codex login: %w", err)
	}
	log.Printf("Codex login stored in %s", secrets.Describe())
	return nil
}

// cancelCodexLogin stops a sign-in in progress, or forgets one that failed
// (DELETE /codex/auth/login).
func (s *Server) cancelCodexLogin(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	if l := s.codexSignIn; l != nil {
		l.cancel()
		s.codexSignIn = nil
	}
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// disconnectCodex deletes the stored Codex login (DELETE /codex/auth).
// Turns already running keep theirs until they end; a login their sandbox
// refreshes is then dropped, not stored (see saveRefreshedCodexAuthLocked).
func (s *Server) disconnectCodex(w http.ResponseWriter, r *http.Request) {
	s.codexAuthMu.Lock()
	defer s.codexAuthMu.Unlock()
	s.mu.Lock()
	secrets := s.secrets
	s.mu.Unlock()
	if secrets == nil {
		writeError(w, http.StatusServiceUnavailable, "Mosso keeps the Codex login next to its database, which is not open")
		return
	}
	if err := secrets.Delete(r.Context(), codex.SecretName); err != nil {
		writeError(w, http.StatusInternalServerError, "delete the Codex login: "+err.Error())
		return
	}
	log.Print("Codex login deleted")
	w.WriteHeader(http.StatusNoContent)
}
