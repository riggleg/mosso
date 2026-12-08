package server

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/riggleg/mosso/internal/integration"
)

// OAuth clients entered in Settings (integration.OAuthClientConfigurer).
// A self-hosted Mosso signs in to a service such as Google with an OAuth
// client of the user's own. It can come from the environment (headless
// deployments; that takes precedence) or be entered in Settings: then it
// is kept in the secret store, client ID and secret together, so it
// survives restarts and a half-saved client cannot exist, and handed to
// the provider at once and on every start. The API and the logs never
// show the secret, only whether there is one.

// maxOAuthClientBytes bounds a PUT …/oauth-client body.
const maxOAuthClientBytes = 4 << 10

// oauthClientSecret is the name the provider's OAuth client is stored
// under in the secret store.
func oauthClientSecret(provider string) string {
	name := []byte("oauth-client-" + provider)
	for i, c := range name {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			name[i] = '-'
		}
	}
	return string(name[:min(len(name), 64)])
}

// storedOAuthClient is how an OAuth client is kept in the secret store.
type storedOAuthClient struct {
	ID     string `json:"client_id"`
	Secret string `json:"client_secret"`
}

// loadOAuthClients hands the providers the OAuth clients saved in
// Settings. Restore calls it once the secret store is known; a client
// that cannot be read is skipped, with the reason logged (never the
// value): the provider then says it is not set up.
func (s *Server) loadOAuthClients(ctx context.Context, secrets integration.SecretStore) {
	for _, info := range s.providers.Infos() {
		p, ok := s.providers.Provider(info.ID).(integration.OAuthClientConfigurer)
		if !ok || info.OAuthClient == nil || info.OAuthClient.Source == integration.OAuthClientFromEnv {
			continue
		}
		cred, err := secrets.Get(ctx, oauthClientSecret(info.ID))
		if errors.Is(err, integration.ErrNoSecret) {
			continue
		}
		var stored storedOAuthClient
		if err == nil && json.Unmarshal([]byte(cred.Reveal()), &stored) != nil {
			err = errors.New("it is not in the expected form")
		}
		c := integration.OAuthClient{ID: stored.ID, Secret: integration.Credential(stored.Secret)}
		if err == nil {
			err = p.CheckOAuthClient(c)
		}
		if err != nil {
			log.Printf("integration %s: the OAuth client saved in Settings cannot be used, enter it again: %v", info.ID, err)
			continue
		}
		p.SetOAuthClient(c)
		log.Printf("integration %s: using the OAuth client saved in Settings (client ID %s)", info.ID, c.ID)
	}
}

// oauthClientProvider returns the provider the request names if its OAuth
// client can be configured, or writes an error.
func (s *Server) oauthClientProvider(w http.ResponseWriter, r *http.Request) (integration.OAuthClientConfigurer, integration.SecretStore, bool) {
	p, ok := s.providers.Provider(r.PathValue("provider")).(integration.OAuthClientConfigurer)
	if !ok {
		writeError(w, http.StatusNotFound, "no integration provider with an OAuth client that can be configured has that ID")
		return nil, nil, false
	}
	if c := p.Info().OAuthClient; c != nil && c.Source == integration.OAuthClientFromEnv {
		writeError(w, http.StatusConflict, p.Info().Name+"'s OAuth client is configured with "+c.EnvClientID+" and "+c.EnvClientSecret+", which take precedence: unset them and restart Mosso to configure it here")
		return nil, nil, false
	}
	s.mu.Lock()
	secrets := s.secrets
	s.mu.Unlock()
	if secrets == nil {
		writeError(w, http.StatusServiceUnavailable, "integrations need Mosso's database, which is not open")
		return nil, nil, false
	}
	return p, secrets, true
}

// setOAuthClient saves a provider's OAuth client, entered in Settings, and
// starts using it. Body: {"client_id", "client_secret"}; without a secret
// the saved one is kept, if the client ID is the same. It returns the
// provider, as GET /integrations lists it.
func (s *Server) setOAuthClient(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxOAuthClientBytes)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	p, secrets, ok := s.oauthClientProvider(w, r)
	if !ok {
		return
	}
	// Without somewhere safe to keep the secret, nothing is saved. There
	// is no unencrypted fallback.
	if err := secrets.Ready(); err != nil {
		writeError(w, http.StatusServiceUnavailable, "the OAuth client cannot be saved: "+err.Error())
		return
	}
	info := p.Info()
	// One change at a time, so the provider ends up with what was saved.
	s.oauthClientMu.Lock()
	defer s.oauthClientMu.Unlock()
	c := integration.OAuthClient{ID: strings.TrimSpace(body.ClientID), Secret: integration.Credential(strings.TrimSpace(body.ClientSecret))}
	if c.Secret == "" && c.ID != "" {
		// Keep the saved secret, for the same client only.
		cred, err := secrets.Get(r.Context(), oauthClientSecret(info.ID))
		var stored storedOAuthClient
		if err == nil && json.Unmarshal([]byte(cred.Reveal()), &stored) == nil && stored.ID == c.ID {
			c.Secret = integration.Credential(stored.Secret)
		}
	}
	if err := p.CheckOAuthClient(c); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	raw, _ := json.Marshal(storedOAuthClient{ID: c.ID, Secret: c.Secret.Reveal()})
	if err := secrets.Set(r.Context(), oauthClientSecret(info.ID), integration.Credential(raw)); err != nil {
		// The store's errors never contain the value.
		log.Printf("integration %s: save the OAuth client: %v", info.ID, err)
		writeError(w, http.StatusInternalServerError, "the OAuth client could not be saved: "+err.Error())
		return
	}
	p.SetOAuthClient(c)
	log.Printf("integration %s: OAuth client set in Settings (client ID %s)", info.ID, c.ID)
	writeJSON(w, http.StatusOK, p.Info())
}

// deleteOAuthClient removes a provider's OAuth client saved in Settings.
// Connected accounts are kept, but nothing can be signed in to, and their
// access tokens cannot be renewed, until a client is configured again.
func (s *Server) deleteOAuthClient(w http.ResponseWriter, r *http.Request) {
	p, secrets, ok := s.oauthClientProvider(w, r)
	if !ok {
		return
	}
	info := p.Info()
	s.oauthClientMu.Lock()
	defer s.oauthClientMu.Unlock()
	if err := secrets.Delete(r.Context(), oauthClientSecret(info.ID)); err != nil {
		log.Printf("integration %s: delete the OAuth client: %v", info.ID, err)
		writeError(w, http.StatusInternalServerError, "the OAuth client could not be removed: "+err.Error())
		return
	}
	p.SetOAuthClient(integration.OAuthClient{})
	log.Printf("integration %s: OAuth client removed from Settings", info.ID)
	writeJSON(w, http.StatusOK, p.Info())
}
