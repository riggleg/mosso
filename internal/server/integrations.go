package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/riggleg/mosso/internal/integration"
	"github.com/riggleg/mosso/internal/worker"
)

// Integrations: external accounts connected in Settings, enabled per
// section or per workspace, and the one gate (Authorize) a provider's
// code gets their credentials through. See internal/integration and
// docs/integrations.md. Connections and grants are rows in the database;
// credentials are in s.secrets, on this machine, and are never sent to a
// sandbox or returned by the API.

const (
	// maxConnectBytes bounds a POST /integrations/connections body.
	maxConnectBytes = 64 << 10
	// maxAccountLabel bounds a connection's label, in characters.
	maxAccountLabel = 120
	// providerTimeout bounds a provider's Connect and Revoke.
	providerTimeout = 30 * time.Second
)

// RegisterProvider makes an integration provider available: its accounts
// can then be connected in Settings. Call it before serving requests.
func (s *Server) RegisterProvider(p integration.Provider) error {
	if err := s.providers.Register(p); err != nil {
		return err
	}
	if tp, ok := p.(integration.ToolProvider); ok {
		if s.toolProviders == nil {
			s.toolProviders = map[string]integration.ToolProvider{}
		}
		for _, name := range tp.Tools() {
			if _, known := worker.FindTool(name); !known || s.toolProviders[name] != nil {
				return fmt.Errorf("integration provider %s: the tool %q is not one the worker lists, or another provider runs it", p.Info().ID, name)
			}
			s.toolProviders[name] = tp
		}
	}
	return nil
}

// The server is the integration.Authorizer providers are given.
var _ integration.Authorizer = (*Server)(nil)

// newSecretID returns the identifier a new connection's credential is
// stored under: 128 random bits. It is saved with the connection, so the
// name is the same after a restart, and no other connection, database or
// installation that shares the secret store has it.
func newSecretID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// secretName is the name of a credential in the secret store.
func secretName(secretID string) string { return "integration-" + secretID }

// Authorize implements integration.Authorizer: it returns a connection's
// credential if the workspace has the scope on it. The grants are read
// every time, so switching an integration off or revoking a connection
// takes effect on the next call.
func (s *Server) Authorize(ctx context.Context, req integration.Request) (*integration.Authorization, error) {
	auth, err := s.authorize(ctx, req)
	if err != nil {
		log.Printf("workspace %s: integration %s, scope %q: refused: %v", req.Workspace, req.Provider, req.Scope, err)
		return nil, err
	}
	log.Printf("workspace %s: integration %s, scope %q: allowed (connection %d)", req.Workspace, req.Provider, req.Scope, auth.Connection.ID)
	return auth, nil
}

func (s *Server) authorize(ctx context.Context, req integration.Request) (*integration.Authorization, error) {
	if s.providers.Provider(req.Provider) == nil {
		return nil, fmt.Errorf("%w: this Mosso has no %q integration", integration.ErrDenied, req.Provider)
	}
	// A connection being made or revoked meanwhile is seen before or
	// after, not in between.
	s.connMu.RLock()
	defer s.connMu.RUnlock()
	s.mu.Lock()
	ws, ok := s.workspaces[req.Workspace]
	st, secrets := s.store, s.secrets
	var candidates []integration.Candidate
	var err error
	switch {
	case !ok:
		err = fmt.Errorf("%w: unknown workspace", integration.ErrDenied)
	case ws.sandboxState == sandboxTerminated:
		err = fmt.Errorf("%w: the workspace is terminated", integration.ErrDenied)
	case st == nil || secrets == nil:
		err = fmt.Errorf("%w: integrations need Mosso's database, which is not open", integration.ErrDenied)
	default:
		candidates, err = candidatesLocked(st, req.Provider, ws.SectionID, ws.Name)
	}
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	chosen, err := integration.Select(candidates, req)
	if err != nil {
		return nil, err
	}
	if err := secrets.Ready(); err != nil {
		return nil, fmt.Errorf("%w: Mosso cannot read stored credentials: %v", integration.ErrDenied, err)
	}
	s.mu.Lock()
	secretID, err := st.connectionSecret(chosen.Connection.ID)
	var resources []integration.Resource
	if err == nil {
		// Read every time, like the grants: unselecting a file, or taking
		// it away from a section or workspace, applies to the next call.
		resources, err = st.resources(chosen.Connection.ID)
	}
	s.mu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("read the %s connection: %w", req.Provider, err)
	}
	cred, err := integration.Credential(""), integration.ErrNoSecret
	if secretID != "" {
		cred, err = secrets.Get(ctx, secretName(secretID))
	}
	switch {
	case errors.Is(err, integration.ErrNoSecret):
		return nil, fmt.Errorf("%w: the credential of the %s connection %q is missing from %s; revoke it and connect the account again in Settings",
			integration.ErrDenied, req.Provider, chosen.Connection.Label, secrets.Describe())
	case errors.Is(err, integration.ErrUnreadable):
		return nil, fmt.Errorf("%w: the credential of the %s connection %q cannot be used: %v; start Mosso with the key it was stored under, or revoke it and connect the account again in Settings",
			integration.ErrDenied, req.Provider, chosen.Connection.Label, err)
	case err != nil:
		return nil, fmt.Errorf("read the %s credential: %w", req.Provider, err)
	}
	// Of the connection's selection, what this workspace's grant gives.
	return &integration.Authorization{Connection: chosen.Connection, Scopes: chosen.Access.Scopes, Credential: cred,
		Resources: integration.Effective(resources, chosen.Access.Resources)}, nil
}

// candidatesLocked returns a provider's connections ("" for every
// provider's) with the access a workspace in the section has to each.
// workspace may be "" for the section alone, sectionID 0 for no section.
// Call with s.mu held.
func candidatesLocked(st *store, provider string, sectionID int64, workspace string) ([]integration.Candidate, error) {
	rows, err := accessRowsLocked(st, provider, sectionID, workspace)
	out := make([]integration.Candidate, len(rows))
	for i, r := range rows {
		out[i] = integration.Candidate{Connection: r.Connection, Access: r.Access}
	}
	return out, err
}

// integrationAccess is one connection with a section's and a workspace's
// grants of it, as the API returns them.
type integrationAccess struct {
	Connection integration.Connection `json:"connection"`
	// Section is the section's grant; null if it has none.
	Section *integration.Grant `json:"section"`
	// Workspace is the workspace's own grant, which overrides the
	// section's; null if it has none. Absent for a section.
	Workspace *integration.Grant `json:"workspace"`
	// Access is the result: what the workspace (or a workspace of the
	// section without a grant of its own) may do. Its resources are the
	// ones it really reaches, with the access it really has.
	Access integration.Access `json:"access"`
	// Resources are the resources selected for the connection: what a
	// grant can choose from.
	Resources []integration.Resource `json:"resources"`
}

func accessRowsLocked(st *store, provider string, sectionID int64, workspace string) ([]integrationAccess, error) {
	conns, err := st.connections(provider)
	if err != nil {
		return nil, err
	}
	bySection, byWorkspace, err := st.grants(sectionID, workspace)
	if err != nil {
		return nil, err
	}
	out := make([]integrationAccess, len(conns))
	for i, c := range conns {
		row := integrationAccess{Connection: c}
		if g, ok := bySection[c.ID]; ok {
			row.Section = &g
		}
		if g, ok := byWorkspace[c.ID]; ok {
			row.Workspace = &g
		}
		row.Access = integration.Resolve(c.Scopes, row.Section, row.Workspace)
		if row.Resources, err = st.resources(c.ID); err != nil {
			return nil, err
		}
		reach := []integration.ResourceGrant{}
		for _, r := range integration.Effective(row.Resources, row.Access.Resources) {
			reach = append(reach, integration.ResourceGrant{ID: r.ID, Access: r.Access})
		}
		row.Access.Resources = reach
		out[i] = row
	}
	return out, nil
}

// integrationStore returns the database and the secret store, or writes
// an error and returns false: integrations only exist with the database.
func (s *Server) integrationStore(w http.ResponseWriter) (*store, integration.SecretStore, bool) {
	s.mu.Lock()
	st, secrets := s.store, s.secrets
	s.mu.Unlock()
	if st == nil || secrets == nil {
		writeError(w, http.StatusServiceUnavailable, "integrations need Mosso's database, which is not open")
		return nil, nil, false
	}
	return st, secrets, true
}

// writeIntegrationError reports a failed integration request.
func writeIntegrationError(w http.ResponseWriter, op string, err error) {
	switch {
	case errors.Is(err, errNoConnection):
		writeError(w, http.StatusNotFound, "unknown connection")
	case errors.Is(err, errNoResource):
		writeError(w, http.StatusNotFound, "that resource is not selected for the connection")
	case errors.Is(err, errNoSection):
		writeError(w, http.StatusNotFound, "unknown section")
	default:
		log.Printf("%s: %v", op, err)
		writeError(w, http.StatusInternalServerError, op+": "+err.Error())
	}
}

// listIntegrations returns the providers this Mosso offers and the
// connected accounts. It never returns credentials.
func (s *Server) listIntegrations(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	st, secrets := s.store, s.secrets
	conns := []integration.Connection{}
	var err error
	if st != nil {
		conns, err = st.connections("")
	}
	s.mu.Unlock()
	if err != nil {
		writeIntegrationError(w, "list the connections", err)
		return
	}
	// storage_error says why credentials cannot be stored, if they
	// cannot: accounts can then be revoked but not connected or used.
	storage, storageErr := "", ""
	if secrets != nil {
		storage = secrets.Describe()
		if err := secrets.Ready(); err != nil {
			storageErr = err.Error()
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"providers": s.providers.Infos(), "connections": conns, "storage": storage, "storage_error": storageErr})
}

// connectIntegration connects an account: the provider checks what the
// user entered, the credential it returns goes to the secret store and
// the connection to the database. A new connection is not enabled
// anywhere.
func (s *Server) connectIntegration(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Provider string            `json:"provider"`
		Fields   map[string]string `json:"fields"`
		// Scopes are the scopes the connection may have; all of the
		// provider's if absent.
		Scopes *[]string `json:"scopes"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxConnectBytes)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	p := s.providers.Provider(req.Provider)
	if p == nil {
		writeError(w, http.StatusBadRequest, "provider must be one of the providers GET /integrations lists")
		return
	}
	info := p.Info()
	scopes := info.ScopeIDs()
	if req.Scopes != nil {
		var err error
		if scopes, err = integration.NormalizeScopes(*req.Scopes, scopes); err != nil {
			writeError(w, http.StatusBadRequest, "scopes: "+err.Error())
			return
		}
	}
	if len(scopes) == 0 {
		writeError(w, http.StatusBadRequest, "scopes: choose at least one")
		return
	}
	// Only the fields the provider asked for reach it.
	fields := map[string]string{}
	var secrets []string
	for _, f := range info.Fields {
		fields[f.ID] = req.Fields[f.ID]
		if f.Secret {
			secrets = append(secrets, req.Fields[f.ID])
		}
	}
	st, secretStore, ok := s.integrationStore(w)
	if !ok {
		return
	}
	// Before the provider is asked: without somewhere safe to keep the
	// credential, nothing is connected. There is no unencrypted fallback.
	if err := secretStore.Ready(); err != nil {
		writeError(w, http.StatusServiceUnavailable, "accounts cannot be connected: "+err.Error())
		return
	}

	if info.OAuth {
		writeError(w, http.StatusBadRequest, info.Name+" accounts are connected in the browser: use POST /integrations/oauth/start")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), providerTimeout)
	defer cancel()
	account, err := p.Connect(ctx, integration.ConnectRequest{Fields: fields, Scopes: scopes})
	conn, cerr := s.finishConnect(r.Context(), st, secretStore, info, scopes, secrets, account, err)
	if cerr != nil {
		writeError(w, cerr.status, cerr.msg)
		return
	}
	writeJSON(w, http.StatusCreated, conn)
}

// connectError is why an account was not connected: an HTTP status and a
// message for the user, without secrets.
type connectError struct {
	status int
	msg    string
}

// finishConnect checks the account a provider returned (from Connect, or
// from an OAuth exchange) and saves the connection and its credential.
// secrets are what the user entered that must not be repeated; err is the
// provider's error, if it failed.
func (s *Server) finishConnect(ctx context.Context, st *store, secretStore integration.SecretStore, info integration.Info, scopes, secrets []string, account integration.Account, err error) (integration.Connection, *connectError) {
	secrets = append(secrets, account.Credential.Reveal())
	if err != nil {
		// The provider's message is for the user, but make sure it does
		// not repeat a secret they entered.
		return integration.Connection{}, &connectError{http.StatusBadRequest, "could not connect: " + redact(err.Error(), secrets)}
	}
	label := strings.TrimSpace(account.Label)
	switch {
	case label == "" || utf8.RuneCountInString(label) > maxAccountLabel || strings.IndexFunc(label, unicode.IsControl) >= 0 || !utf8.ValidString(label):
		err = errors.New("it did not name the account")
	case redact(label, secrets) != label:
		err = errors.New("it named the account after its credential")
	case account.Credential == "" || len(account.Credential) > integration.MaxCredentialBytes:
		err = errors.New("it returned no usable credential")
	}
	if err != nil {
		log.Printf("integration %s: connect: %v", info.ID, err)
		return integration.Connection{}, &connectError{http.StatusBadGateway, "the " + info.Name + " integration failed: " + err.Error()}
	}
	if account.Scopes != nil {
		// What the credential really has, of what was asked for.
		if scopes = intersection(scopes, account.Scopes); len(scopes) == 0 {
			return integration.Connection{}, &connectError{http.StatusBadRequest, "could not connect: the account has none of the scopes asked for"}
		}
	}

	var conn integration.Connection
	if info.OneConnectionPerAccount {
		// The account's connection, if it has one, gets the new credential
		// instead of a second connection being made.
		conn, err = s.reconnectAccount(ctx, st, secretStore, integration.Connection{Provider: info.ID, Label: label, Scopes: scopes}, account.Credential)
	} else {
		conn, err = s.saveConnection(ctx, st, secretStore, integration.Connection{Provider: info.ID, Label: label, Scopes: scopes}, account.Credential)
	}
	var stored *credentialError
	if errors.As(err, &stored) {
		log.Printf("integration %s: store the credential: %v", info.ID, redact(err.Error(), secrets))
		return conn, &connectError{http.StatusInternalServerError, "the credential could not be stored in " + secretStore.Describe() + ", so the account was not connected: " + redact(err.Error(), secrets)}
	}
	if err != nil {
		log.Printf("save the connection: %v", err)
		return conn, &connectError{http.StatusInternalServerError, "save the connection: " + err.Error()}
	}
	log.Printf("integration %s: connected %q as connection %d (scopes: %s)", info.ID, conn.Label, conn.ID, strings.Join(conn.Scopes, ", "))
	return conn, nil
}

// credentialError is a failure of the secret store, as opposed to the
// database.
type credentialError struct{ err error }

func (e *credentialError) Error() string { return e.err.Error() }
func (e *credentialError) Unwrap() error { return e.err }

// saveConnection saves a new connection and stores its credential, as one
// step as far as revoking and authorizing are concerned (connMu). The row
// comes first and the credential second, and revoking deletes them in the
// opposite order, so at no point, even if Mosso stops in between, is there
// a stored credential that no connection names. If the credential cannot
// be stored, the connection is not kept.
func (s *Server) saveConnection(ctx context.Context, st *store, secrets integration.SecretStore, conn integration.Connection, cred integration.Credential) (integration.Connection, error) {
	// Finish what is started even if the request goes away meanwhile.
	ctx = context.WithoutCancel(ctx)
	secretID, err := newSecretID()
	if err != nil {
		return conn, err
	}
	s.connMu.Lock()
	defer s.connMu.Unlock()
	s.mu.Lock()
	conn, err = st.addConnection(conn, secretID)
	s.mu.Unlock()
	if err != nil {
		return conn, err
	}
	if err := secrets.Set(ctx, secretName(secretID), cred); err != nil {
		// Whatever part of it was written must not stay behind.
		if delErr := secrets.Delete(ctx, secretName(secretID)); delErr != nil {
			log.Printf("integration %s: remove the credential that could not be stored: %v", conn.Provider, delErr)
		}
		s.mu.Lock()
		delErr := st.deleteConnection(conn.ID)
		s.mu.Unlock()
		if delErr != nil {
			log.Printf("integration %s: remove connection %d after its credential could not be stored: %v", conn.Provider, conn.ID, delErr)
		}
		return conn, &credentialError{err}
	}
	return conn, nil
}

// reconnectAccount saves a connection of a provider whose accounts have one
// connection each. If the account is connected already, that connection
// gets the new credential and the scopes it has, and keeps its ID, its
// selected resources and its grants: there are never two credentials of
// one account, of which revoking one could invalidate the other. The
// credential is stored under a new identifier before the connection points
// to it, and the old one is deleted last, so a failure leaves the
// connection as it was. Otherwise it is saveConnection.
func (s *Server) reconnectAccount(ctx context.Context, st *store, secrets integration.SecretStore, conn integration.Connection, cred integration.Credential) (integration.Connection, error) {
	ctx = context.WithoutCancel(ctx)
	s.connMu.Lock()
	s.mu.Lock()
	existing, err := st.connectionByLabel(conn.Provider, conn.Label)
	oldSecret := ""
	if err == nil {
		oldSecret, err = st.connectionSecret(existing.ID)
	}
	s.mu.Unlock()
	if errors.Is(err, errNoConnection) {
		s.connMu.Unlock()
		return s.saveConnection(ctx, st, secrets, conn, cred)
	}
	defer s.connMu.Unlock()
	if err != nil {
		return conn, err
	}
	secretID, err := newSecretID()
	if err != nil {
		return conn, err
	}
	if err := secrets.Set(ctx, secretName(secretID), cred); err != nil {
		_ = secrets.Delete(ctx, secretName(secretID))
		return conn, &credentialError{err}
	}
	s.mu.Lock()
	err = st.reconnect(existing.ID, conn.Scopes, secretID)
	s.mu.Unlock()
	if err != nil {
		_ = secrets.Delete(ctx, secretName(secretID))
		return conn, err
	}
	if oldSecret != "" {
		if err := secrets.Delete(ctx, secretName(oldSecret)); err != nil {
			log.Printf("integration %s: connection %d: delete the credential it had before it was connected again: %v", conn.Provider, existing.ID, err)
		}
	}
	existing.Scopes = conn.Scopes
	log.Printf("integration %s: %q was connected again: connection %d has a new credential", conn.Provider, existing.Label, existing.ID)
	return existing, nil
}

// intersection returns the elements of a that are in b.
func intersection(a, b []string) []string {
	var out []string
	for _, x := range a {
		for _, y := range b {
			if x == y {
				out = append(out, x)
				break
			}
		}
	}
	return out
}

// redact removes secrets from a message.
func redact(msg string, secrets []string) string {
	for _, sec := range secrets {
		if sec != "" {
			msg = strings.ReplaceAll(msg, sec, "[REDACTED]")
		}
	}
	return msg
}

// connectionID reads the {connection} path value or writes an error.
func connectionID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("connection"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusNotFound, "unknown connection")
		return 0, false
	}
	return id, true
}

// revokeIntegration revokes a connection: its credential is deleted from
// the secret store, then the connection and every grant of it from the
// database, so no workspace can use it any more. If the credential cannot
// be deleted nothing changes, and the request can be tried again. Last,
// the provider is asked to invalidate the credential with the service, if
// it can; a failure there is reported as a warning.
func (s *Server) revokeIntegration(w http.ResponseWriter, r *http.Request) {
	id, ok := connectionID(w, r)
	if !ok {
		return
	}
	st, secrets, ok := s.integrationStore(w)
	if !ok {
		return
	}
	conn, cred, err := s.removeConnection(r.Context(), st, secrets, id)
	var stored *credentialError
	if errors.As(err, &stored) {
		log.Printf("integration %s: connection %d: delete the credential: %v", conn.Provider, id, err)
		writeError(w, http.StatusInternalServerError, "the credential could not be deleted from "+secrets.Describe()+", so the connection was not revoked: "+err.Error())
		return
	}
	if err != nil {
		writeIntegrationError(w, "revoke the connection", err)
		return
	}
	log.Printf("integration %s: connection %d (%q) revoked", conn.Provider, id, conn.Label)
	out := map[string]any{"revoked": true}
	if rev, ok := s.providers.Provider(conn.Provider).(integration.Revoker); ok && cred != "" {
		ctx, cancel := context.WithTimeout(r.Context(), providerTimeout)
		defer cancel()
		if err := rev.Revoke(ctx, cred); err != nil {
			msg := redact(err.Error(), []string{cred.Reveal()})
			log.Printf("integration %s: connection %d: revoke with the service: %v", conn.Provider, id, msg)
			out["warning"] = "Mosso deleted its copy of the credential, but the service did not confirm that it is revoked there (" + msg + "). Revoke it in the service's own settings too."
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// removeConnection deletes a connection's credential and then the
// connection with its grants, as one step as far as connecting and
// authorizing are concerned (connMu): a revocation cannot run in the
// middle of the connection's creation and leave its credential behind. It
// returns the connection and the credential it had ("" if it could not be
// read), to tell the service. If the credential cannot be deleted, the
// connection stays (a credentialError); if only the row cannot be, the
// credential is gone, the connection is useless and revoking again
// removes it.
func (s *Server) removeConnection(ctx context.Context, st *store, secrets integration.SecretStore, id int64) (integration.Connection, integration.Credential, error) {
	ctx = context.WithoutCancel(ctx)
	s.connMu.Lock()
	defer s.connMu.Unlock()
	s.mu.Lock()
	conn, err := st.connection(id)
	secretID := ""
	if err == nil {
		secretID, err = st.connectionSecret(id)
	}
	s.mu.Unlock()
	if err != nil {
		return conn, "", err
	}
	var cred integration.Credential
	if secretID != "" {
		// Kept only to tell the service; one that cannot be read is fine.
		cred, _ = secrets.Get(ctx, secretName(secretID))
		if err := secrets.Delete(ctx, secretName(secretID)); err != nil {
			return conn, "", &credentialError{err}
		}
	}
	s.mu.Lock()
	err = st.deleteConnection(id)
	s.mu.Unlock()
	if err != nil {
		return conn, "", fmt.Errorf("the credential was deleted, but the connection could not be removed; revoke it again: %w", err)
	}
	return conn, cred, nil
}

// grantRequest is the body that sets a grant.
type grantRequest struct {
	Enabled *bool    `json:"enabled"`
	Scopes  []string `json:"scopes"`
	// Resources are the selected resources of the connection the grant
	// gives; none if absent.
	Resources []integration.ResourceGrant `json:"resources"`
}

// decodeGrant reads a grant for the connection or writes an error. An
// enabled grant needs at least one of the connection's scopes; one that
// is not enabled has none. The resources it gives must be in selection,
// the connection's, with no more access than there.
func decodeGrant(w http.ResponseWriter, r *http.Request, conn integration.Connection, selection []integration.Resource) (integration.Grant, bool) {
	var req grantRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return integration.Grant{}, false
	}
	if req.Enabled == nil {
		writeError(w, http.StatusBadRequest, "enabled is required")
		return integration.Grant{}, false
	}
	g := integration.Grant{Enabled: *req.Enabled, Scopes: []string{}, Resources: []integration.ResourceGrant{}}
	if g.Enabled {
		var err error
		if g.Scopes, err = integration.NormalizeScopes(req.Scopes, conn.Scopes); err != nil {
			writeError(w, http.StatusBadRequest, "scopes: "+err.Error()+"; the connection has: "+strings.Join(conn.Scopes, ", "))
			return g, false
		}
		if len(g.Scopes) == 0 {
			writeError(w, http.StatusBadRequest, "scopes: choose at least one to enable the integration")
			return g, false
		}
		if g.Resources, err = integration.NormalizeResources(req.Resources, selection); err != nil {
			writeError(w, http.StatusBadRequest, "resources: "+err.Error())
			return g, false
		}
	}
	return g, true
}

// sectionIntegrations returns every connection with the section's grant
// of it, which workspaces in the section have unless they override it.
func (s *Server) sectionIntegrations(w http.ResponseWriter, r *http.Request) {
	id, ok := sectionID(w, r)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.sectionStoreLocked(w)
	if st == nil {
		return
	}
	s.writeSectionIntegrationsLocked(w, st, id)
}

func (s *Server) writeSectionIntegrationsLocked(w http.ResponseWriter, st *store, id int64) {
	_, err := st.section(id)
	var rows []integrationAccess
	if err == nil {
		rows, err = accessRowsLocked(st, "", id, "")
	}
	if err != nil {
		writeIntegrationError(w, "read the section's integrations", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"integrations": rows})
}

// setSectionIntegration enables a connection for a section, with the
// scopes given, or disables it ({"enabled": false}). It applies at once
// to the section's workspaces, existing ones included, except those with
// a grant of their own.
func (s *Server) setSectionIntegration(w http.ResponseWriter, r *http.Request) {
	id, ok := sectionID(w, r)
	if !ok {
		return
	}
	connID, ok := connectionID(w, r)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.sectionStoreLocked(w)
	if st == nil {
		return
	}
	_, err := st.section(id)
	var conn integration.Connection
	if err == nil {
		conn, err = st.connection(connID)
	}
	var selection []integration.Resource
	if err == nil {
		selection, err = st.resources(connID)
	}
	if err != nil {
		writeIntegrationError(w, "read the section's integrations", err)
		return
	}
	g, ok := decodeGrant(w, r, conn, selection)
	if !ok {
		return
	}
	// A section has nothing to override: not enabled is no grant.
	grant := &g
	if !g.Enabled {
		grant = nil
	}
	if err := st.setGrant(connID, id, "", grant); err != nil {
		writeIntegrationError(w, "save the section's integrations", err)
		return
	}
	log.Printf("section %d: integration %s (connection %d): enabled=%t scopes=%s resources=%d", id, conn.Provider, connID, g.Enabled, strings.Join(g.Scopes, ","), len(g.Resources))
	s.writeSectionIntegrationsLocked(w, st, id)
}

// workspaceIntegrations returns every connection with the grant of the
// workspace's section, the workspace's own grant and the resulting access.
func (s *Server) workspaceIntegrations(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ws, st := s.integrationWorkspaceLocked(w, r)
	if ws == nil {
		return
	}
	s.writeWorkspaceIntegrationsLocked(w, st, ws)
}

// integrationWorkspaceLocked returns the request's workspace and the
// database, or writes an error and returns nil. Call with s.mu held.
func (s *Server) integrationWorkspaceLocked(w http.ResponseWriter, r *http.Request) (*workspace, *store) {
	ws, ok := s.workspaces[r.PathValue("name")]
	if !ok {
		writeError(w, http.StatusNotFound, "unknown workspace")
		return nil, nil
	}
	st := s.store
	if st == nil {
		writeError(w, http.StatusServiceUnavailable, "integrations need Mosso's database, which is not open")
		return nil, nil
	}
	return ws, st
}

func (s *Server) writeWorkspaceIntegrationsLocked(w http.ResponseWriter, st *store, ws *workspace) {
	rows, err := accessRowsLocked(st, "", ws.SectionID, ws.Name)
	if err != nil {
		writeIntegrationError(w, "read the workspace's integrations", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"section_id": ws.SectionID, "integrations": rows})
}

// setWorkspaceIntegration gives a workspace its own grant of a
// connection, overriding its section's: enabled with scopes, or not
// enabled, which switches off what the section enables.
func (s *Server) setWorkspaceIntegration(w http.ResponseWriter, r *http.Request) {
	s.changeWorkspaceIntegration(w, r, true)
}

// resetWorkspaceIntegration removes a workspace's own grant of a
// connection, so its section's applies again.
func (s *Server) resetWorkspaceIntegration(w http.ResponseWriter, r *http.Request) {
	s.changeWorkspaceIntegration(w, r, false)
}

func (s *Server) changeWorkspaceIntegration(w http.ResponseWriter, r *http.Request, set bool) {
	connID, ok := connectionID(w, r)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ws, st := s.integrationWorkspaceLocked(w, r)
	if ws == nil {
		return
	}
	conn, err := st.connection(connID)
	if err != nil {
		writeIntegrationError(w, "read the connection", err)
		return
	}
	var grant *integration.Grant
	if set {
		selection, err := st.resources(connID)
		if err != nil {
			writeIntegrationError(w, "read the connection", err)
			return
		}
		g, ok := decodeGrant(w, r, conn, selection)
		if !ok {
			return
		}
		grant = &g
	}
	// The grant refers to the workspace's row, which a workspace still
	// being set up does not have yet.
	if saved, err := st.exists(ws.Name); err != nil {
		writeIntegrationError(w, "read the workspace", err)
		return
	} else if !saved {
		writeError(w, http.StatusConflict, "the workspace is not saved yet; try again when it is set up")
		return
	}
	if err := st.setGrant(connID, 0, ws.Name, grant); err != nil {
		writeIntegrationError(w, "save the workspace's integrations", err)
		return
	}
	if grant == nil {
		log.Printf("workspace %s: integration %s (connection %d): follows its section again", ws.Name, conn.Provider, connID)
	} else {
		log.Printf("workspace %s: integration %s (connection %d): enabled=%t scopes=%s resources=%d", ws.Name, conn.Provider, connID, grant.Enabled, strings.Join(grant.Scopes, ","), len(grant.Resources))
	}
	s.writeWorkspaceIntegrationsLocked(w, st, ws)
}
