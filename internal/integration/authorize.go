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
	// Resources are the resources of the connection the grant gives, and
	// how, for a provider that limits connections to selected resources.
	// They are chosen from the connection's selection and never give more
	// than it does. Empty gives none: a grant reaches no resource until
	// some are named.
	Resources []ResourceGrant `json:"resources"`
}

// ResourceGrant gives one resource of a connection, for reading
// (AccessRead) or for reading and writing (AccessWrite).
type ResourceGrant struct {
	ID     string `json:"id"`
	Access string `json:"access"`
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
	// Resources are the resources the deciding grant gives, as it names
	// them. What they amount to depends on the connection's selection:
	// see Effective.
	Resources []ResourceGrant `json:"resources"`
}

// Resolve works out a workspace's access to a connection from the
// connection's scopes, the grant of the workspace's section and the
// workspace's own grant; either grant may be nil for none.
//
// The workspace's grant, if there is one, decides alone: it can enable,
// disable or change the scopes and the resources of what the section
// gives. Otherwise the section's grant decides. Without any grant there is
// no access. Scopes the connection does not (or no longer) have are never
// given.
func Resolve(connectionScopes []string, section, workspace *Grant) Access {
	g, source := workspace, SourceWorkspace
	if g == nil {
		g, source = section, SourceSection
	}
	if g == nil {
		return Access{Scopes: []string{}, Resources: []ResourceGrant{}, Source: SourceNone}
	}
	a := Access{Scopes: []string{}, Resources: []ResourceGrant{}, Source: source}
	if g.Enabled {
		a.Scopes = intersect(connectionScopes, g.Scopes)
		a.Enabled = len(a.Scopes) > 0
	}
	if a.Enabled {
		a.Resources = append(a.Resources, g.Resources...)
	}
	return a
}

// Effective returns the resources a grant really gives: those it names
// that are (still) in the connection's selection, each with the lesser of
// the access the grant gives and the access the selection allows. A
// resource the grant does not name is not given, whatever the selection
// says; neither is one that is no longer selected, whatever the grant
// says. The result is in the selection's order.
func Effective(selection []Resource, granted []ResourceGrant) []Resource {
	out := []Resource{}
	for _, r := range selection {
		for _, g := range granted {
			if g.ID != r.ID {
				continue
			}
			switch {
			case g.Access == AccessWrite && r.Access == AccessWrite:
				r.Access = AccessWrite
			case (g.Access == AccessRead || g.Access == AccessWrite) && (r.Access == AccessRead || r.Access == AccessWrite):
				r.Access = AccessRead
			default:
				continue
			}
			out = append(out, r)
			break
		}
	}
	return out
}

// NormalizeResources checks the resources a grant is to give against the
// connection's selection and returns them in the selection's order: each
// must be selected, named once, and given no more access than the
// selection allows.
func NormalizeResources(want []ResourceGrant, selection []Resource) ([]ResourceGrant, error) {
	seen := map[string]string{}
	for _, g := range want {
		if _, dup := seen[g.ID]; dup {
			return nil, fmt.Errorf("the resource %q is named twice", g.ID)
		}
		i := slices.IndexFunc(selection, func(r Resource) bool { return r.ID == g.ID })
		switch {
		case i < 0:
			return nil, fmt.Errorf("%q is not one of the resources selected for the connection", g.ID)
		case g.Access != AccessRead && g.Access != AccessWrite:
			return nil, fmt.Errorf("%q: access must be %q or %q", g.ID, AccessRead, AccessWrite)
		case g.Access == AccessWrite && selection[i].Access != AccessWrite:
			return nil, fmt.Errorf("%q is read-only for the connection, so it cannot be given for writing", selection[i].Name)
		}
		seen[g.ID] = g.Access
	}
	out := []ResourceGrant{}
	for _, r := range selection {
		if a, ok := seen[r.ID]; ok {
			out = append(out, ResourceGrant{ID: r.ID, Access: a})
		}
	}
	return out, nil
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
	// Resources are the resources this workspace may use, if the
	// connection's provider limits connections to selected resources
	// (Info.Resources): the ones the deciding grant gives, of the
	// connection's selection, with the access both allow (see Effective).
	// Check every resource an action touches with Resource.
	Resources []Resource
}

// Resource returns the resource with the ID, if the user allowed this
// workspace to use it for the kind of use: reading, or (write) changing. Otherwise it
// returns an error wrapping ErrDenied that is safe to show the agent.
// id is untrusted input; it is only ever compared.
func (a *Authorization) Resource(id string, write bool) (Resource, error) {
	for _, r := range a.Resources {
		if r.ID != id {
			continue
		}
		if write && r.Access != AccessWrite {
			return Resource{}, fmt.Errorf("%w: %q is read-only for this workspace: the user did not allow it to be changed here", ErrDenied, r.Name)
		}
		if r.Access != AccessRead && r.Access != AccessWrite {
			return Resource{}, fmt.Errorf("%w: %q has no usable access level", ErrDenied, r.Name)
		}
		return r, nil
	}
	return Resource{}, fmt.Errorf("%w: %q is not one of the resources of the %s connection %q that the user allowed this workspace (or its section) to use", ErrDenied, id, a.Connection.Provider, a.Connection.Label)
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
