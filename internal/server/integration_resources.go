package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/riggleg/mosso/internal/integration"
)

// The resources of a connection: the files and spreadsheets the user
// selected for it, each read-only or read/write. They are rows in the
// database; Authorize hands them to the provider with the credential, and
// the provider refuses whatever is not among them. Only the user changes
// the selection, here; no agent tool does.

const (
	maxResourceName = 300
	maxResourceRef  = 2048
	// maxResources bounds a connection's selection.
	maxResources = 500
)

// resourceConnection returns the request's connection and its provider's
// resource side, or writes an error.
func (s *Server) resourceConnection(w http.ResponseWriter, r *http.Request) (*store, integration.Connection, integration.ResourceProvider, bool) {
	id, ok := connectionID(w, r)
	if !ok {
		return nil, integration.Connection{}, nil, false
	}
	st, _, ok := s.integrationStore(w)
	if !ok {
		return nil, integration.Connection{}, nil, false
	}
	s.mu.Lock()
	conn, err := st.connection(id)
	s.mu.Unlock()
	if err != nil {
		writeIntegrationError(w, "read the connection", err)
		return nil, conn, nil, false
	}
	rp, ok := s.providers.Provider(conn.Provider).(integration.ResourceProvider)
	if !ok {
		writeError(w, http.StatusBadRequest, "connections of this provider have no resources to select")
		return nil, conn, nil, false
	}
	return st, conn, rp, true
}

// connectionCredential reads a connection's credential for Mosso's own use
// in Settings (looking up what the user selects). Agents' actions go
// through Authorize instead.
func (s *Server) connectionCredential(ctx context.Context, st *store, id int64) (integration.Credential, error) {
	s.connMu.RLock()
	defer s.connMu.RUnlock()
	s.mu.Lock()
	secrets := s.secrets
	secretID, err := st.connectionSecret(id)
	s.mu.Unlock()
	if err != nil {
		return "", err
	}
	if secrets == nil || secretID == "" {
		return "", integration.ErrNoSecret
	}
	if err := secrets.Ready(); err != nil {
		return "", err
	}
	return secrets.Get(ctx, secretName(secretID))
}

func (s *Server) writeResources(w http.ResponseWriter, st *store, conn integration.Connection) {
	s.mu.Lock()
	list, err := st.resources(conn.ID)
	s.mu.Unlock()
	if err != nil {
		writeIntegrationError(w, "read the connection's resources", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"resources": list})
}

// listResources returns the resources selected for a connection.
func (s *Server) listResources(w http.ResponseWriter, r *http.Request) {
	st, conn, _, ok := s.resourceConnection(w, r)
	if !ok {
		return
	}
	s.writeResources(w, st, conn)
}

// providerFailure reports that the provider could not look something up.
// Its message is for the user; the credential is taken out in case.
func providerFailure(w http.ResponseWriter, conn integration.Connection, cred integration.Credential, err error) {
	msg := redact(err.Error(), []string{cred.Reveal()})
	log.Printf("integration %s: connection %d: %s", conn.Provider, conn.ID, msg)
	writeError(w, http.StatusBadGateway, msg)
}

// credentialFor reads the connection's credential or writes an error.
func (s *Server) credentialFor(w http.ResponseWriter, r *http.Request, st *store, conn integration.Connection) (integration.Credential, bool) {
	cred, err := s.connectionCredential(r.Context(), st, conn.ID)
	if err != nil {
		if errors.Is(err, errNoConnection) {
			writeIntegrationError(w, "read the connection", err)
		} else {
			writeError(w, http.StatusConflict, fmt.Sprintf("the connection's credential cannot be used (%v); revoke it and connect the account again", err))
		}
		return "", false
	}
	return cred, true
}

// cleanResource checks what a provider says about a resource before it is
// shown or saved: the service's names are untrusted.
func cleanResource(res integration.Resource) (integration.Resource, error) {
	res.Name = strings.TrimSpace(strings.Map(func(c rune) rune {
		if unicode.IsControl(c) {
			return ' '
		}
		return c
	}, strings.ToValidUTF8(res.Name, "?")))
	if utf8.RuneCountInString(res.Name) > maxResourceName {
		res.Name = string([]rune(res.Name)[:maxResourceName])
	}
	if res.Name == "" {
		res.Name = res.ID
	}
	if !integration.ValidResourceID(res.ID) {
		return res, errors.New("the service returned a resource Mosso cannot refer to")
	}
	if !strings.HasPrefix(res.URL, "https://") || len(res.URL) > maxResourceRef || strings.IndexFunc(res.URL, unicode.IsControl) >= 0 {
		res.URL = ""
	}
	if len(res.Kind) > 64 {
		res.Kind = ""
	}
	return res, nil
}

// searchResources lists resources of the account for the user to pick
// from (?q=). Nothing is selected by searching.
func (s *Server) searchResources(w http.ResponseWriter, r *http.Request) {
	st, conn, rp, ok := s.resourceConnection(w, r)
	if !ok {
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if len(query) > 200 {
		writeError(w, http.StatusBadRequest, "q is too long")
		return
	}
	cred, ok := s.credentialFor(w, r, st, conn)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), providerTimeout)
	defer cancel()
	found, err := rp.SearchResources(ctx, cred, query)
	if err != nil {
		providerFailure(w, conn, cred, err)
		return
	}
	out := []integration.Resource{}
	for _, res := range found {
		if res, err := cleanResource(res); err == nil {
			res.Access = ""
			out = append(out, res)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": out})
}

func validAccess(a string) bool { return a == integration.AccessRead || a == integration.AccessWrite }

// addResource selects a resource for a connection. Body: {"ref": an ID or
// a URL, "access": "read" or "write" (default read)}. The provider looks
// the reference up with the account, so only something that exists and
// that the account can see is selected.
func (s *Server) addResource(w http.ResponseWriter, r *http.Request) {
	st, conn, rp, ok := s.resourceConnection(w, r)
	if !ok {
		return
	}
	var body struct {
		Ref    string `json:"ref"`
		Access string `json:"access"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	body.Ref = strings.TrimSpace(body.Ref)
	if body.Access == "" {
		body.Access = integration.AccessRead
	}
	switch {
	case body.Ref == "" || len(body.Ref) > maxResourceRef:
		writeError(w, http.StatusBadRequest, "ref: give the link or the ID of what to select")
		return
	case !validAccess(body.Access):
		writeError(w, http.StatusBadRequest, `access must be "read" or "write"`)
		return
	}
	cred, ok := s.credentialFor(w, r, st, conn)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), providerTimeout)
	defer cancel()
	res, err := rp.LookupResource(ctx, cred, body.Ref)
	if err == nil {
		res, err = cleanResource(res)
	}
	if err != nil {
		providerFailure(w, conn, cred, err)
		return
	}
	res.Access = body.Access
	s.mu.Lock()
	list, err := st.resources(conn.ID)
	if err == nil && len(list) >= maxResources {
		s.mu.Unlock()
		writeError(w, http.StatusBadRequest, fmt.Sprintf("a connection can have at most %d selected resources", maxResources))
		return
	}
	if err == nil {
		// The connection may have been revoked meanwhile: the row's
		// foreign key refuses then.
		err = st.setResource(conn.ID, res)
	}
	s.mu.Unlock()
	if err != nil {
		writeIntegrationError(w, "save the selection", err)
		return
	}
	log.Printf("integration %s: connection %d: selected %q (%s) with %s access", conn.Provider, conn.ID, res.Name, res.ID, res.Access)
	s.writeResources(w, st, conn)
}

// setResourceAccess changes a selected resource between read-only and
// read/write. Body: {"access": "read" or "write"}.
func (s *Server) setResourceAccess(w http.ResponseWriter, r *http.Request) {
	st, conn, _, ok := s.resourceConnection(w, r)
	if !ok {
		return
	}
	var body struct {
		Access string `json:"access"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&body); err != nil || !validAccess(body.Access) {
		writeError(w, http.StatusBadRequest, `the body must be {"access": "read"} or {"access": "write"}`)
		return
	}
	id := r.PathValue("resource")
	s.mu.Lock()
	err := st.setResourceAccess(conn.ID, id, body.Access)
	s.mu.Unlock()
	if err != nil {
		writeIntegrationError(w, "save the selection", err)
		return
	}
	log.Printf("integration %s: connection %d: %s now has %s access", conn.Provider, conn.ID, id, body.Access)
	s.writeResources(w, st, conn)
}

// removeResource takes a resource out of a connection's selection: no
// workspace can use it afterwards.
func (s *Server) removeResource(w http.ResponseWriter, r *http.Request) {
	st, conn, _, ok := s.resourceConnection(w, r)
	if !ok {
		return
	}
	id := r.PathValue("resource")
	s.mu.Lock()
	err := st.deleteResource(conn.ID, id)
	s.mu.Unlock()
	if err != nil {
		writeIntegrationError(w, "save the selection", err)
		return
	}
	log.Printf("integration %s: connection %d: unselected %s", conn.Provider, conn.ID, id)
	s.writeResources(w, st, conn)
}
