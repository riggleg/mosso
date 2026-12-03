// Package integration is the framework external integrations (an issue
// tracker, a chat service, ...) plug into. It has no provider of its own.
//
// The pieces:
//
//   - A Provider describes an external service: its scopes, what the user
//     enters to connect an account, and how to check that.
//   - A Connection is one connected account. Its credential is kept in a
//     SecretStore on the Mosso host, never in the database and never in a
//     workspace's sandbox.
//   - A Grant enables a connection, with some of its scopes, for a section
//     or for one workspace. A workspace's grant overrides its section's;
//     without either, the workspace has no access (see Resolve).
//   - An Authorizer is the only way to a connection's credential: a
//     provider's host-side code asks it for a workspace, a provider and a
//     scope, and gets the credential only if the grants allow it.
//
// A provider's code runs on the Mosso host, like Mosso's GitHub tools. It
// must not pass a credential into a sandbox (environment, files, command
// arguments, prompts) or write it to logs or error messages.
package integration

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"time"
)

// Scope is one permission of a provider, for example "issues:read".
// Scopes are the unit access is granted and checked in.
type Scope struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// Field is something the user enters in Settings to connect an account,
// for example an API token.
type Field struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Help  string `json:"help,omitempty"`
	// Secret fields are entered like passwords.
	Secret bool `json:"secret,omitempty"`
}

// Info describes a provider to the framework and the web UI.
type Info struct {
	// ID names the provider in the API and the database; it must never
	// change once connections exist.
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Scopes are every permission the provider knows; at least one.
	Scopes []Scope `json:"scopes"`
	// Fields are what Connect needs from the user.
	Fields []Field `json:"fields"`
}

// ConnectRequest is what the user entered to connect an account.
type ConnectRequest struct {
	// Fields are the values of Info.Fields, by ID.
	Fields map[string]string
	// Scopes are the scopes the user wants the connection to have, from
	// Info.Scopes; never empty.
	Scopes []string
}

// Account is a connected account, as a provider's Connect returns it.
type Account struct {
	// Label tells the account apart for the user, for example a login or
	// a workspace name. It is not a secret.
	Label string
	// Credential is what the provider needs later to act for the account
	// (a token, or several values encoded together). Mosso stores it as
	// given and only hands it back through an Authorizer.
	Credential Credential
	// Scopes are the scopes the credential really has, if the provider
	// can tell; nil means all of the requested ones. The connection gets
	// the requested scopes that are also in this list.
	Scopes []string
}

// Provider is an external service Mosso can connect accounts of. Register
// implementations with a Registry.
type Provider interface {
	Info() Info
	// Connect checks what the user entered with the service and returns
	// the account. An error is shown to the user: it must not contain
	// the credential.
	Connect(ctx context.Context, req ConnectRequest) (Account, error)
}

// Revoker is implemented by providers that can invalidate a credential
// with the service. Mosso calls it, best effort, when the user revokes a
// connection; the stored credential is deleted either way.
type Revoker interface {
	Revoke(ctx context.Context, cred Credential) error
}

// Credential is a connection's secret. It formats as "[REDACTED]" so it
// cannot leak through fmt, logs or JSON by accident; call Reveal only
// where the raw value must be sent to the service.
type Credential string

func (Credential) String() string               { return "[REDACTED]" }
func (Credential) GoString() string             { return "[REDACTED]" }
func (Credential) MarshalJSON() ([]byte, error) { return []byte(`"[REDACTED]"`), nil }
func (Credential) MarshalText() ([]byte, error) { return []byte("[REDACTED]"), nil }
func (c Credential) Reveal() string             { return string(c) }

// Connection is a connected account: what Mosso's database knows about it.
// The credential is not part of it.
type Connection struct {
	ID       int64  `json:"id"`
	Provider string `json:"provider"`
	Label    string `json:"label"`
	// Scopes are the most any grant of the connection can give.
	Scopes    []string  `json:"scopes"`
	CreatedAt time.Time `json:"created_at"`
}

// idPattern is the form of provider, scope and field IDs.
var idPattern = regexp.MustCompile(`^[a-z][a-z0-9_.:-]{0,63}$`)

// Registry is the set of providers a Mosso server offers. Register
// providers before the server starts serving; it is not safe to change
// while in use.
type Registry struct {
	providers map[string]Provider
}

// Register adds a provider, checking its Info.
func (r *Registry) Register(p Provider) error {
	info := p.Info()
	switch {
	case !idPattern.MatchString(info.ID):
		return fmt.Errorf("integration provider ID %q: use lower-case letters, digits and _ . : -", info.ID)
	case info.Name == "":
		return fmt.Errorf("integration provider %s has no name", info.ID)
	case len(info.Scopes) == 0:
		return fmt.Errorf("integration provider %s declares no scopes", info.ID)
	case r.providers[info.ID] != nil:
		return fmt.Errorf("integration provider %s is already registered", info.ID)
	}
	seen := map[string]bool{}
	for _, s := range info.Scopes {
		if !idPattern.MatchString(s.ID) || seen["scope "+s.ID] {
			return fmt.Errorf("integration provider %s: invalid or duplicate scope ID %q", info.ID, s.ID)
		}
		seen["scope "+s.ID] = true
	}
	for _, f := range info.Fields {
		if !idPattern.MatchString(f.ID) || seen["field "+f.ID] {
			return fmt.Errorf("integration provider %s: invalid or duplicate field ID %q", info.ID, f.ID)
		}
		seen["field "+f.ID] = true
	}
	if r.providers == nil {
		r.providers = map[string]Provider{}
	}
	r.providers[info.ID] = p
	return nil
}

// Provider returns the provider with the ID, or nil.
func (r *Registry) Provider(id string) Provider { return r.providers[id] }

// Infos describes every registered provider, by name.
func (r *Registry) Infos() []Info {
	out := make([]Info, 0, len(r.providers))
	for _, p := range r.providers {
		info := p.Info()
		if info.Fields == nil {
			info.Fields = []Field{}
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ScopeIDs returns the IDs of the provider's scopes, in its order.
func (i Info) ScopeIDs() []string {
	ids := make([]string, len(i.Scopes))
	for n, s := range i.Scopes {
		ids[n] = s.ID
	}
	return ids
}

// NormalizeScopes returns the scopes of want in the order of allowed,
// without duplicates, or an error naming a scope that is not allowed.
func NormalizeScopes(want, allowed []string) ([]string, error) {
	for _, s := range want {
		if !slices.Contains(allowed, s) {
			return nil, fmt.Errorf("unknown or unavailable scope %q", s)
		}
	}
	return intersect(allowed, want), nil
}

// intersect returns the elements of a that are in b, in a's order. It
// never returns nil, so the result encodes as a JSON array.
func intersect(a, b []string) []string {
	out := []string{}
	for _, s := range a {
		if slices.Contains(b, s) && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}
