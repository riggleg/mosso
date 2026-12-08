package google

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/riggleg/mosso/internal/integration"
)

const (
	// maxJSONBytes bounds a JSON answer from Google.
	maxJSONBytes = 8 << 20
	// tokenMargin is how long before its expiry an access token is no
	// longer used.
	tokenMargin = time.Minute
)

// tokenResponse is Google's answer to a token request.
type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`

	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

// errReconnect means Google no longer accepts a connection's refresh
// token: the user revoked Mosso's access, or the token expired.
var errReconnect = errors.New("Google no longer accepts this connection (the access was removed in the Google account, or it expired). Ask the user to sign in to the Google account again in Mosso's Settings (Connect Google); its files and grants are kept")

// token asks Google's token endpoint for tokens, with the OAuth client.
// Its errors never contain a token, a code or the client secret.
func (p *Provider) token(ctx context.Context, form url.Values) (tokenResponse, error) {
	var tok tokenResponse
	id, secret := p.oauthClient()
	if id == "" || secret == "" {
		return tok, errors.New(p.notSetUp())
	}
	form.Set("client_id", id)
	form.Set("client_secret", secret)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.cfg.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return tok, errors.New("Mosso could not ask Google for a token")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := p.cfg.HTTP.Do(req)
	if err != nil {
		// A transport error names the URL, which has no secrets, but not
		// the body.
		return tok, fmt.Errorf("Mosso could not reach Google to get a token: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = json.Unmarshal(raw, &tok)
	switch {
	case tok.Error == "invalid_grant" && form.Get("grant_type") == "refresh_token":
		return tok, errReconnect
	case resp.StatusCode != http.StatusOK || tok.Error != "" || tok.AccessToken == "":
		// Google's error codes and descriptions ("invalid_client", "Bad
		// Request") say what is wrong without repeating what was sent.
		msg := strings.TrimSpace(tok.Error + " " + tok.ErrorDescription)
		if msg == "" {
			msg = resp.Status
		}
		return tokenResponse{}, fmt.Errorf("Google refused to give Mosso a token: %s", clip(msg))
	}
	return tok, nil
}

func (p *Provider) remember(refresh string, tok tokenResponse) {
	ttl := time.Duration(tok.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	p.mu.Lock()
	p.tokens[sha256.Sum256([]byte(refresh))] = accessToken{value: tok.AccessToken, expires: time.Now().Add(ttl)}
	p.mu.Unlock()
}

func (p *Provider) cached(refresh string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if t, ok := p.tokens[sha256.Sum256([]byte(refresh))]; ok && time.Until(t.expires) > tokenMargin {
		return t.value
	}
	return ""
}

// accessToken returns an access token for the connection's credential:
// the one in memory while it is valid, else a new one from the refresh
// token. stale is a token Google just refused, not to be returned again.
func (p *Provider) accessToken(ctx context.Context, cred integration.Credential, stale string) (string, credential, error) {
	c, err := parseCredential(cred)
	if err != nil {
		return "", c, err
	}
	if t := p.cached(c.RefreshToken); t != "" && t != stale {
		return t, c, nil
	}
	// One refresh at a time: calls that arrive together share its result.
	p.refreshing.Lock()
	defer p.refreshing.Unlock()
	if t := p.cached(c.RefreshToken); t != "" && t != stale {
		return t, c, nil
	}
	tok, err := p.token(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {c.RefreshToken}})
	if err != nil {
		return "", c, err
	}
	p.remember(c.RefreshToken, tok)
	return tok.AccessToken, c, nil
}

func (p *Provider) revokeToken(ctx context.Context, token string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.cfg.RevokeURL, strings.NewReader(url.Values{"token": {token}}.Encode()))
	if err != nil {
		return errors.New("Mosso could not ask Google to revoke the access")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := p.cfg.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("Mosso could not reach Google: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Google answered %s", resp.Status)
	}
	return nil
}

// clip shortens a message from Google and takes line breaks out.
func clip(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 300 {
		s = string(r[:300]) + "…"
	}
	return s
}

// apiError is a refusal by a Google API.
type apiError struct {
	Status  int
	Message string
}

func (e *apiError) Error() string {
	switch e.Status {
	case http.StatusNotFound:
		return "Google cannot find that file with this account (it may have been deleted, or the account lost access to it): " + e.Message
	case http.StatusForbidden:
		return "Google refused (the account may not have that permission on the file, or the API is not enabled for Mosso's Google Cloud project): " + e.Message
	}
	return fmt.Sprintf("Google answered %d: %s", e.Status, e.Message)
}

// do sends one request to a Google API as the connection's account. body
// may be nil. A 401 means the access token was refused: a new one is made
// and the request is tried once more. The caller closes the body of a
// 2xx answer; anything else is returned as an error, without tokens.
func (p *Provider) do(ctx context.Context, cred integration.Credential, method, rawURL, contentType string, body []byte) (*http.Response, error) {
	stale := ""
	for attempt := 0; ; attempt++ {
		token, c, err := p.accessToken(ctx, cred, stale)
		if err != nil {
			return nil, err
		}
		scrub := func(msg string) string {
			return strings.NewReplacer(token, "[REDACTED]", c.RefreshToken, "[REDACTED]").Replace(msg)
		}
		req, err := http.NewRequestWithContext(ctx, method, rawURL, bytes.NewReader(body))
		if err != nil {
			return nil, errors.New("Mosso could not build the request to Google")
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		resp, err := p.cfg.HTTP.Do(req)
		if err != nil {
			return nil, errors.New(scrub(fmt.Sprintf("Mosso could not reach Google: %v", err)))
		}
		if resp.StatusCode/100 == 2 {
			return resp, nil
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			stale = token
			continue
		}
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		msg := e.Error.Message
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		if resp.StatusCode == http.StatusUnauthorized {
			return nil, errReconnect
		}
		return nil, &apiError{Status: resp.StatusCode, Message: scrub(clip(msg))}
	}
}

// getJSON reads a JSON answer from a Google API.
func (p *Provider) getJSON(ctx context.Context, cred integration.Credential, rawURL string, v any) error {
	return p.sendJSON(ctx, cred, http.MethodGet, rawURL, nil, v)
}

// sendJSON sends in as JSON (nothing if nil) and decodes the answer.
func (p *Provider) sendJSON(ctx context.Context, cred integration.Credential, method, rawURL string, in, out any) error {
	var body []byte
	contentType := ""
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return err
		}
		contentType = "application/json"
	}
	resp, err := p.do(ctx, cred, method, rawURL, contentType, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONBytes+1))
	if err != nil {
		return errors.New("Mosso could not read Google's answer")
	}
	if len(raw) > maxJSONBytes {
		return errors.New("Google's answer is too large for Mosso; narrow the request")
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return errors.New("Mosso could not understand Google's answer")
	}
	return nil
}
