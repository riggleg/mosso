package integration

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Grant is a section's or a workspace's setting for one connection.
type Grant struct {
	// Enabled says whether the connection may be used. A workspace's
	// grant with Enabled false switches off what its section enables.
	Enabled bool `json:"enabled"`
	// Scopes are the connection's scopes the grant gives; empty when not
	// enabled.
	Scopes []string `json:"scopes"`
}

// Where an Access comes from.
const (
	SourceWorkspace = "workspace"
	SourceSection   = "section"
	SourceNone      = "none"
)

// Access is what a workspace may do with a connection, all things
// considered.
type Access struct {
	Enabled bool     `json:"enabled"`
	Scopes  []string `json:"scopes"`
	// Source is the grant that decided: SourceWorkspace, SourceSection,
	// or SourceNone when there is neither (no access).
	Source string `json:"source"`
}

// Resolve works out a workspace's access to a connection from the
// connection's scopes, the grant of the workspace's section and the
// workspace's own grant; either grant may be nil for none.
//
// The workspace's grant, if there is one, decides alone: it can enable,
// disable or change the scopes of what the section gives. Otherwise the
// section's grant decides. Without any grant there is no access. Scopes
// the connection does not (or no longer) have are never given.
func Resolve(connectionScopes []string, section, workspace *Grant) Access {
	g, source := workspace, SourceWorkspace
	if g == nil {
		g, source = section, SourceSection
	}
	if g == nil {
		return Access{Scopes: []string{}, Source: SourceNone}
	}
	a := Access{Scopes: []string{}, Source: source}
	if g.Enabled {
		a.Scopes = intersect(connectionScopes, g.Scopes)
		a.Enabled = len(a.Scopes) > 0
	}
	return a
}

// Request asks for a connection's credential, for one use.
type Request struct {
	// Workspace is the ID of the workspace the request is made for. It
	// must come from the authenticated session the action arrived on (the
	// sandbox Mosso claimed the agent's tool call from), never from the
	// action's arguments or anything else the agent or the repository
	// can write: whoever chooses it chooses whose access is used.
	Workspace string
	// Provider is the provider's ID.
	Provider string
	// Scope is the scope the use needs; one of the provider's.
	Scope string
	// Connection picks one of the provider's connections by ID. It is
	// only needed if the workspace has several with the scope; 0 for
	// the only one.
	Connection int64
}

// Authorization is a granted Request.
type Authorization struct {
	Connection Connection
	// Scopes are all the scopes the workspace has on the connection,
	// Request.Scope among them.
	Scopes []string
	// Credential is the connection's secret. Use it for the request at
	// hand and drop it: do not keep it, log it or send it to a sandbox.
	// A later Authorize fails once access is switched off or revoked.
	Credential Credential
	// Resources are the resources the user selected for the connection,
	// if its provider limits connections to those (Info.Resources). Check
	// every resource an action touches with Resource.
	Resources []Resource
}

// Resource returns the selected resource with the ID, if the user allowed
// it for the kind of use: reading, or (write) changing. Otherwise it
// returns an error wrapping ErrDenied that is safe to show the agent.
// id is untrusted input; it is only ever compared.
func (a *Authorization) Resource(id string, write bool) (Resource, error) {
	for _, r := range a.Resources {
		if r.ID != id {
			continue
		}
		if write && r.Access != AccessWrite {
			return Resource{}, fmt.Errorf("%w: %q is read-only for Mosso: the user selected it without write access", ErrDenied, r.Name)
		}
		if r.Access != AccessRead && r.Access != AccessWrite {
			return Resource{}, fmt.Errorf("%w: %q has no usable access level", ErrDenied, r.Name)
		}
		return r, nil
	}
	return Resource{}, fmt.Errorf("%w: %q is not one of the resources the user selected for the %s connection %q in Mosso's Settings", ErrDenied, id, a.Connection.Provider, a.Connection.Label)
}

// Authorizer is the one way a provider's code gets a credential. Every
// use of a connection goes through Authorize, each time: it is what
// enforces the grants, the scopes and revocation. Mosso's server
// implements it; providers receive it and must not read credentials any
// other way.
//
// It answers whether a workspace may use an account for a kind of action.
// Which resources of the account the workspace may touch (a project, a
// channel, a folder) is for the provider to check before it acts: a scope
// is not a resource, and the account usually reaches more than the
// workspace should. See "Writing a provider" in docs/integrations.md.
type Authorizer interface {
	// Authorize returns the credential if the workspace has the scope on
	// a connection of the provider. Otherwise it returns an error that
	// wraps ErrDenied (or another error if the check itself failed); the
	// message is safe to show the agent and the user.
	Authorize(ctx context.Context, req Request) (*Authorization, error)
}

// ErrDenied is wrapped by every refusal of an Authorizer.
var ErrDenied = errors.New("integration access denied")

// Candidate is one of a provider's connections with a workspace's access
// to it.
type Candidate struct {
	Connection Connection
	Access     Access
}

// Select decides a Request from the provider's connections and the
// workspace's access to each: it returns the one to use, or an error
// wrapping ErrDenied. It is the whole authorization policy, apart from
// Resolve.
func Select(candidates []Candidate, req Request) (Candidate, error) {
	if req.Scope == "" {
		return Candidate{}, fmt.Errorf("%w: no scope was asked for", ErrDenied)
	}
	if len(candidates) == 0 {
		return Candidate{}, fmt.Errorf("%w: no %s account is connected in Mosso's Settings", ErrDenied, req.Provider)
	}
	var allowed []Candidate
	enabled, found := false, false
	for _, c := range candidates {
		if req.Connection != 0 && c.Connection.ID != req.Connection {
			continue
		}
		found = true
		if !c.Access.Enabled {
			continue
		}
		enabled = true
		if slices.Contains(c.Access.Scopes, req.Scope) {
			allowed = append(allowed, c)
		}
	}
	switch {
	case !found:
		return Candidate{}, fmt.Errorf("%w: the %s connection %d does not exist (it may have been revoked)", ErrDenied, req.Provider, req.Connection)
	case !enabled:
		return Candidate{}, fmt.Errorf("%w: %s is not enabled for this workspace or its section", ErrDenied, req.Provider)
	case len(allowed) == 0:
		return Candidate{}, fmt.Errorf("%w: this workspace's %s access does not include the scope %q", ErrDenied, req.Provider, req.Scope)
	case len(allowed) > 1:
		// Labels and IDs are not secrets, and the agent needs them to choose.
		names := make([]string, len(allowed))
		for i, c := range allowed {
			names[i] = fmt.Sprintf("%d (%s)", c.Connection.ID, c.Connection.Label)
		}
		return Candidate{}, fmt.Errorf("%w: this workspace has several %s connections with the scope %q; name one: %s", ErrDenied, req.Provider, req.Scope, strings.Join(names, ", "))
	}
	return allowed[0], nil
}
