// Package integration is the framework external integrations (an issue
// tracker, a chat service, ...) plug into. It has no provider of its own:
// the first one is internal/google.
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
	// OAuth says accounts are connected in the browser, not with Fields:
	// the provider is an OAuthProvider.
	OAuth bool `json:"oauth,omitempty"`
	// Resources says a connection only reaches the resources the user
	// selected for it: the provider is a ResourceProvider. ResourceNoun
	// is what the UI calls them ("files").
	Resources    bool   `json:"resources,omitempty"`
	ResourceNoun string `json:"resource_noun,omitempty"`
	// OneConnectionPerAccount says an account (told apart by its label) has
	// at most one connection: connecting it again replaces the credential
	// of the connection it has, which keeps its resources and grants. For
	// services where a second credential for the same account is not
	// independent of the first (revoking one can revoke both).
	OneConnectionPerAccount bool `json:"one_connection_per_account,omitempty"`
	// Unavailable says why accounts cannot be connected at the moment (for
	// example: no OAuth client is configured), for the user; "" if they
	// can.
	Unavailable string `json:"unavailable,omitempty"`
	// OAuthClient describes the OAuth client the provider signs in with,
	// for a provider whose client can be configured in Settings (an
	// OAuthClientConfigurer); nil otherwise.
	OAuthClient *OAuthClientInfo `json:"oauth_client,omitempty"`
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
	if _, ok := p.(OAuthProvider); info.OAuth && !ok {
		return fmt.Errorf("integration provider %s says OAuth but is not an OAuthProvider", info.ID)
	}
	if _, ok := p.(ResourceProvider); info.Resources && !ok {
		return fmt.Errorf("integration provider %s says Resources but is not a ResourceProvider", info.ID)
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

// OAuthProvider is implemented by providers whose accounts are connected
// with an OAuth authorization-code flow in the browser instead of pasted
// fields (Info.OAuth). Mosso's server owns the round trip: it makes the
// state and the PKCE verifier, sends the browser to AuthURL, receives the
// callback, and has the provider exchange the code. The provider never
// sees the browser.
type OAuthProvider interface {
	Provider
	// AuthURL is where the browser is sent to give consent.
	AuthURL(req OAuthRequest) (string, error)
	// Exchange trades the code of the callback for the account, as
	// Connect returns one. An error is shown to the user: it must not
	// contain the code or a credential.
	Exchange(ctx context.Context, req OAuthRequest, code string) (Account, error)
}

// OAuthClient is the OAuth client (the application registered with the
// service) an OAuthProvider signs in with. The secret is a Credential, so
// it formats as "[REDACTED]".
type OAuthClient struct {
	ID     string
	Secret Credential
}

// OAuthClient sources, in OAuthClientInfo.Source.
const (
	// OAuthClientFromEnv: the environment configures the client, and
	// takes precedence over Settings.
	OAuthClientFromEnv = "environment"
	// OAuthClientFromSettings: the client was entered in Settings.
	OAuthClientFromSettings = "settings"
)

// OAuthClientInfo is what the API says about a provider's OAuth client.
// It never contains the secret, only whether there is one.
type OAuthClientInfo struct {
	// Source is OAuthClientFromEnv, OAuthClientFromSettings, or "" if
	// no client is configured.
	Source    string `json:"source"`
	ClientID  string `json:"client_id,omitempty"`
	SecretSet bool   `json:"secret_set"`
	// EnvClientID and EnvClientSecret name the environment variables
	// that configure the client instead, for headless deployments.
	EnvClientID     string `json:"env_client_id,omitempty"`
	EnvClientSecret string `json:"env_client_secret,omitempty"`
}

// OAuthClientConfigurer is implemented by OAuthProviders whose OAuth
// client can be entered in Settings. Mosso keeps a client entered there in
// its SecretStore and hands it to the provider at startup and whenever it
// changes. A client configured in the environment takes precedence: then
// CheckOAuthClient refuses and SetOAuthClient does nothing.
type OAuthClientConfigurer interface {
	OAuthProvider
	// CheckOAuthClient returns nil if c may be configured: the
	// environment does not configure a client and c looks valid. An error
	// is shown to the user: it must not contain the secret.
	CheckOAuthClient(c OAuthClient) error
	// SetOAuthClient makes the provider sign in with c from now on; the
	// zero OAuthClient removes it.
	SetOAuthClient(c OAuthClient)
}

// OAuthRequest is one browser round trip of an OAuthProvider.
type OAuthRequest struct {
	// State comes back with the callback; Mosso checks it.
	State string
	// RedirectURI is Mosso's callback, on the address the user's browser
	// reaches Mosso at.
	RedirectURI string
	// Challenge is the PKCE code challenge (S256) for AuthURL; Verifier is
	// its verifier, for Exchange.
	Challenge string
	Verifier  string
	// Scopes are the scopes the user wants the connection to have, from
	// Info.Scopes; never empty.
	Scopes []string
}

// Resource access levels.
const (
	AccessRead  = "read"
	AccessWrite = "write"
)

// Resource is one thing of a connected account (a file, a spreadsheet)
// that the user selected for Mosso to use, and how. The selection is the
// most a connection of a provider with Info.Resources can reach; a
// workspace reaches the part of it that its grant gives (Grant.Resources,
// Authorization.Resource).
type Resource struct {
	// ID identifies the resource to the service.
	ID string `json:"id"`
	// Name, Kind and URL describe it to the user and the agent. They are
	// as the service gave them when the resource was selected.
	Name string `json:"name"`
	Kind string `json:"kind,omitempty"`
	URL  string `json:"url,omitempty"`
	// Access is AccessRead (read only) or AccessWrite (read and write).
	Access string `json:"access,omitempty"`
}

// ResourceProvider is implemented by providers whose connections are
// limited to resources the user selects (Info.Resources). Mosso's server
// calls it, with the connection's credential, while the user manages the
// selection in Settings; neither call is made for an agent.
type ResourceProvider interface {
	// LookupResource finds the resource a reference (an ID or a URL the
	// user pasted) names.
	LookupResource(ctx context.Context, cred Credential, ref string) (Resource, error)
	// SearchResources returns some resources of the account that match the
	// query, for the user to pick from; the most recent ones if it is
	// empty.
	SearchResources(ctx context.Context, cred Credential, query string) ([]Resource, error)
}

// ToolProvider is implemented by providers that give agents tools. The
// tools are listed to the agent by the worker's MCP server
// (internal/worker); a call runs here, on the Mosso host.
type ToolProvider interface {
	// Tools names the tools the provider runs.
	Tools() []string
	// CallTool runs one call for a workspace. workspace is the workspace
	// whose sandbox the call arrived from, as Mosso established it; args
	// are the agent's and untrusted. The result and the error go to the
	// agent: neither may contain a credential.
	CallTool(ctx context.Context, workspace, name string, args []byte) (any, error)
}

// ValidResourceID reports whether id can be a resource's ID: short,
// without spaces, slashes or control characters.
func ValidResourceID(id string) bool { return resourceID.MatchString(id) }

var resourceID = regexp.MustCompile(`^[A-Za-z0-9._:~-]{1,256}$`)
