package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/riggleg/mosso/internal/integration"
)

// Connecting an account with OAuth (integration.OAuthProvider). The web UI
// asks for the provider's consent URL (startOAuth) and sends the browser
// there; the service sends it back to finishOAuth with a code, which the
// provider exchanges for the account. The state ties the two together: it
// is random, known only to the browser that started the flow, used once
// and short-lived, so a callback nobody here asked for connects nothing.

const (
	// oauthFlowTTL is how long the user has to give consent.
	oauthFlowTTL = 10 * time.Minute
	// maxOAuthFlows bounds the round trips in progress.
	maxOAuthFlows = 20
	oauthCallback = "/integrations/oauth/callback"
)

// oauthFlow is a round trip in progress.
type oauthFlow struct {
	provider string
	req      integration.OAuthRequest
	expires  time.Time
}

func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// startOAuth begins connecting an account of an OAuth provider: it returns
// the URL to send the browser to. Body: {"provider", "scopes"}.
func (s *Server) startOAuth(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Provider string    `json:"provider"`
		Scopes   *[]string `json:"scopes"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxConnectBytes)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	p, ok := s.providers.Provider(body.Provider).(integration.OAuthProvider)
	if !ok {
		writeError(w, http.StatusBadRequest, "provider must be one of the providers GET /integrations lists with oauth")
		return
	}
	info := p.Info()
	if info.Unavailable != "" {
		writeError(w, http.StatusServiceUnavailable, info.Unavailable)
		return
	}
	scopes := info.ScopeIDs()
	if body.Scopes != nil {
		var err error
		if scopes, err = integration.NormalizeScopes(*body.Scopes, scopes); err != nil {
			writeError(w, http.StatusBadRequest, "scopes: "+err.Error())
			return
		}
	}
	if len(scopes) == 0 {
		writeError(w, http.StatusBadRequest, "scopes: choose at least one")
		return
	}
	_, secrets, ok := s.integrationStore(w)
	if !ok {
		return
	}
	// Before the user is sent away: without somewhere safe to keep the
	// credential, nothing can be connected.
	if err := secrets.Ready(); err != nil {
		writeError(w, http.StatusServiceUnavailable, "accounts cannot be connected: "+err.Error())
		return
	}
	state, err := randomToken()
	verifier, err2 := randomToken()
	if err != nil || err2 != nil {
		writeError(w, http.StatusInternalServerError, "could not start the sign-in")
		return
	}
	challenge := sha256.Sum256([]byte(verifier))
	// The callback is on the address this browser reaches Mosso at, which
	// localOnly has checked is loopback.
	req := integration.OAuthRequest{
		State: state, Scopes: scopes, Verifier: verifier,
		Challenge:   base64.RawURLEncoding.EncodeToString(challenge[:]),
		RedirectURI: "http://" + r.Host + oauthCallback,
	}
	authURL, err := p.AuthURL(req)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	now := time.Now()
	s.mu.Lock()
	if s.oauth == nil {
		s.oauth = map[string]oauthFlow{}
	}
	oldest := ""
	for k, f := range s.oauth {
		if now.After(f.expires) {
			delete(s.oauth, k)
		} else if oldest == "" || f.expires.Before(s.oauth[oldest].expires) {
			oldest = k
		}
	}
	if len(s.oauth) >= maxOAuthFlows {
		delete(s.oauth, oldest)
	}
	s.oauth[state] = oauthFlow{provider: info.ID, req: req, expires: now.Add(oauthFlowTTL)}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]string{"url": authURL, "redirect_uri": req.RedirectURI})
}

// finishOAuth is the callback the service sends the browser back to. It
// connects the account and returns the browser to the web UI, with the
// outcome in the URL for Settings to show.
func (s *Server) finishOAuth(w http.ResponseWriter, r *http.Request) {
	back := func(key, msg string, more ...string) {
		q := url.Values{key: {msg}}
		for i := 0; i+1 < len(more); i += 2 {
			q.Set(more[i], more[i+1])
		}
		http.Redirect(w, r, "/?"+q.Encode(), http.StatusSeeOther)
	}
	q := r.URL.Query()
	state := q.Get("state")
	s.mu.Lock()
	flow, ok := s.oauth[state]
	delete(s.oauth, state) // once
	st, secrets := s.store, s.secrets
	s.mu.Unlock()
	if !ok || state == "" || time.Now().After(flow.expires) {
		back("integration_error", "That sign-in was not started from this Mosso, or it took too long. Nothing was connected; try again.")
		return
	}
	p, _ := s.providers.Provider(flow.provider).(integration.OAuthProvider)
	if p == nil || st == nil || secrets == nil {
		back("integration_error", "Mosso cannot connect accounts at the moment.")
		return
	}
	info := p.Info()
	if e := q.Get("error"); e != "" || q.Get("code") == "" {
		msg := info.Name + " did not give Mosso access, so nothing was connected."
		if e != "" && e != "access_denied" && len(e) < 100 {
			msg += " (" + e + ")"
		}
		back("integration_error", msg)
		return
	}
	code := q.Get("code")
	ctx, cancel := context.WithTimeout(r.Context(), providerTimeout)
	defer cancel()
	account, err := p.Exchange(ctx, flow.req, code)
	conn, cerr := s.finishConnect(r.Context(), st, secrets, info, flow.req.Scopes, []string{code, flow.req.Verifier}, account, err)
	if cerr != nil {
		// The service gave a credential that Mosso does not keep: have the
		// service forget it too, as far as it can.
		if rev, ok := p.(integration.Revoker); ok && err == nil && account.Credential != "" {
			rctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), providerTimeout)
			if rerr := rev.Revoke(rctx, account.Credential); rerr != nil {
				log.Printf("integration %s: revoke the credential of a sign-in that was not saved: %s", info.ID, redact(rerr.Error(), []string{account.Credential.Reveal()}))
			}
			cancel()
		}
		log.Printf("integration %s: OAuth sign-in failed: %s", info.ID, cerr.msg)
		back("integration_error", info.Name+": "+cerr.msg)
		return
	}
	back("integration_connected", info.Name+" · "+conn.Label, "integration_connection", strconv.FormatInt(conn.ID, 10))
}
