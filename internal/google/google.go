// Package google is Mosso's Google integration: Google Drive files and
// Google Sheets for agents, through the integration framework
// (internal/integration, docs/google.md).
//
// An account is connected with OAuth in the browser. What Mosso keeps is
// the refresh token, in the host's secret store; access tokens are made
// from it as needed and live in this process's memory only. Everything
// here runs on the Mosso host: a sandbox never gets either token, and
// never talks to Google with them. Agents get tools (tools.go) that Mosso
// runs for them, and every call is checked twice before Google is asked:
// by the framework (may this workspace use the account, for reading or for
// writing?) and against the files the user gave the workspace or its
// section, of those selected for the connection (is it this file, and may
// it be changed?).
package google

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/riggleg/mosso/internal/integration"
)

// The provider's ID and scopes, as users grant them.
const (
	ProviderID = "google"
	ScopeRead  = "files:read"
	ScopeWrite = "files:write"
)

// The Google OAuth scopes asked for. Both are needed for files that exist
// already and were not created by Mosso; which files a workspace reaches
// is enforced here, by the selection (see access in tools.go).
const (
	driveReadonly = "https://www.googleapis.com/auth/drive.readonly"
	driveFull     = "https://www.googleapis.com/auth/drive"
)

// Environment variables with the OAuth client users create in the Google
// Cloud console (docs/google.md).
const (
	EnvClientID     = "MOSSO_GOOGLE_CLIENT_ID"
	EnvClientSecret = "MOSSO_GOOGLE_CLIENT_SECRET"
)

// Config is the OAuth client and where Google is; the URLs are only set in
// tests. A client in Config (from the environment) takes precedence over
// one entered in Settings (SetOAuthClient).
type Config struct {
	ClientID     string
	ClientSecret string

	AuthURL   string // consent page
	TokenURL  string
	RevokeURL string
	DriveURL  string // Drive API v3
	UploadURL string // Drive API v3 uploads
	SheetsURL string // Sheets API v4
	// HTTP makes the requests; nil for a client with a timeout.
	HTTP *http.Client
}

// ConfigFromEnv reads the OAuth client from the environment. Without one
// the provider is still listed, and its client can be entered in Settings.
func ConfigFromEnv() Config {
	return Config{ClientID: strings.TrimSpace(os.Getenv(EnvClientID)), ClientSecret: strings.TrimSpace(os.Getenv(EnvClientSecret))}
}

// Provider is the Google integration provider.
type Provider struct {
	cfg  Config
	auth integration.Authorizer

	// fromEnv says cfg has an OAuth client (or half of one), from the
	// environment: it is used, and client never is.
	fromEnv bool
	// client is the OAuth client entered in Settings; guarded by
	// clientMu.
	clientMu sync.RWMutex
	client   integration.OAuthClient

	// tokens are access tokens made from connections' refresh tokens, by
	// the hash of the refresh token. They are never stored or sent
	// anywhere but Google. refreshing serializes making one.
	mu         sync.Mutex
	tokens     map[[sha256.Size]byte]accessToken
	refreshing sync.Mutex
}

type accessToken struct {
	value   string
	expires time.Time
}

var (
	_ integration.OAuthProvider    = (*Provider)(nil)
	_ integration.ResourceProvider = (*Provider)(nil)
	_ integration.ToolProvider     = (*Provider)(nil)
	_ integration.Revoker          = (*Provider)(nil)

	_ integration.OAuthClientConfigurer = (*Provider)(nil)
)

// New returns the provider. auth is what its tools get credentials
// through: Mosso's server.
func New(auth integration.Authorizer, cfg Config) *Provider {
	def := func(v *string, d string) {
		if *v == "" {
			*v = d
		}
	}
	def(&cfg.AuthURL, "https://accounts.google.com/o/oauth2/v2/auth")
	def(&cfg.TokenURL, "https://oauth2.googleapis.com/token")
	def(&cfg.RevokeURL, "https://oauth2.googleapis.com/revoke")
	def(&cfg.DriveURL, "https://www.googleapis.com/drive/v3")
	def(&cfg.UploadURL, "https://www.googleapis.com/upload/drive/v3")
	def(&cfg.SheetsURL, "https://sheets.googleapis.com/v4")
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 60 * time.Second}
	}
	return &Provider{cfg: cfg, auth: auth, fromEnv: cfg.ClientID != "" || cfg.ClientSecret != "", tokens: map[[sha256.Size]byte]accessToken{}}
}

// oauthClient returns the OAuth client to use: the environment's if it
// configures one, else the one entered in Settings. Either may be empty.
func (p *Provider) oauthClient() (id, secret string) {
	if p.fromEnv {
		return p.cfg.ClientID, p.cfg.ClientSecret
	}
	p.clientMu.RLock()
	defer p.clientMu.RUnlock()
	return p.client.ID, p.client.Secret.Reveal()
}

// notSetUp says what to configure, if the OAuth client is incomplete.
func (p *Provider) notSetUp() string {
	if p.fromEnv {
		return "Google is not set up: " + EnvClientID + " and " + EnvClientSecret + " must both be set (see docs/google.md)."
	}
	return "Google is not set up: create an OAuth client in the Google Cloud console and enter its client ID and secret in Settings → Integrations → Google, or start Mosso with " + EnvClientID + " and " + EnvClientSecret + " (see docs/google.md)."
}

// clientIDSuffix ends every Google OAuth client ID.
const clientIDSuffix = ".apps.googleusercontent.com"

// CheckOAuthClient implements integration.OAuthClientConfigurer. Its
// errors never contain the secret.
func (p *Provider) CheckOAuthClient(c integration.OAuthClient) error {
	secret := c.Secret.Reveal()
	switch {
	case p.fromEnv:
		return errors.New("Google's OAuth client is configured with " + EnvClientID + " and " + EnvClientSecret + ", which take precedence: change those, or unset them and restart Mosso to configure it here")
	case c.ID == "" || secret == "":
		return errors.New("enter both the client ID and the client secret")
	case len(c.ID) > 256 || !strings.HasSuffix(c.ID, clientIDSuffix) || !printable(c.ID):
		return errors.New("the client ID must be the OAuth client's ID from the Google Cloud console, ending in " + clientIDSuffix)
	case len(secret) > 256 || !printable(secret):
		return errors.New("the client secret must be the OAuth client's secret from the Google Cloud console, without spaces")
	}
	return nil
}

// printable reports whether s is only printable ASCII without spaces, as
// Google's client IDs and secrets are.
func printable(s string) bool {
	for _, r := range s {
		if r <= ' ' || r > '~' {
			return false
		}
	}
	return true
}

// SetOAuthClient implements integration.OAuthClientConfigurer. Sign-ins
// and token renewals use the client from the next request on. A client
// from the environment stays in use.
func (p *Provider) SetOAuthClient(c integration.OAuthClient) {
	p.clientMu.Lock()
	p.client = c
	p.clientMu.Unlock()
}

// Info implements integration.Provider.
func (p *Provider) Info() integration.Info {
	info := integration.Info{
		ID: ProviderID, Name: "Google",
		Description: "Google Drive files and Google Sheets. After connecting, select the files and spreadsheets Mosso may use, each read-only or read/write, then choose which of them each section or workspace gets. Signing in to an account that is connected already renews its connection.",
		Scopes: []integration.Scope{
			{ID: ScopeRead, Name: "Read allowed files", Description: "List and read the files and spreadsheets it was given."},
			{ID: ScopeWrite, Name: "Change allowed files", Description: "Write to the files and spreadsheets it was given for reading and writing."},
		},
		OAuth: true, Resources: true, ResourceNoun: "files",
		// One refresh token per account: revoking a token with Google can
		// end the access of the account's other tokens for the same OAuth
		// client, so two connections of an account would not be
		// independent. Signing in again renews the connection instead.
		OneConnectionPerAccount: true,
	}
	id, secret := p.oauthClient()
	client := &integration.OAuthClientInfo{ClientID: id, SecretSet: secret != "", EnvClientID: EnvClientID, EnvClientSecret: EnvClientSecret}
	switch {
	case p.fromEnv:
		client.Source = integration.OAuthClientFromEnv
	case id != "":
		client.Source = integration.OAuthClientFromSettings
	}
	info.OAuthClient = client
	if id == "" || secret == "" {
		info.Unavailable = p.notSetUp()
	}
	return info
}

// Connect implements integration.Provider. Google accounts are connected
// with OAuth (AuthURL and Exchange), never with pasted fields.
func (p *Provider) Connect(context.Context, integration.ConnectRequest) (integration.Account, error) {
	return integration.Account{}, errors.New("Google accounts are connected by signing in to Google in the browser")
}

// googleScope is the Google OAuth scope a connection with the scopes needs.
func googleScope(scopes []string) string {
	if slices.Contains(scopes, ScopeWrite) {
		return driveFull
	}
	return driveReadonly
}

// AuthURL implements integration.OAuthProvider.
func (p *Provider) AuthURL(req integration.OAuthRequest) (string, error) {
	id, secret := p.oauthClient()
	if id == "" || secret == "" {
		return "", errors.New(p.notSetUp())
	}
	q := url.Values{
		"client_id":     {id},
		"redirect_uri":  {req.RedirectURI},
		"response_type": {"code"},
		"scope":         {googleScope(req.Scopes)},
		"state":         {req.State},
		// A refresh token, every time: without the consent prompt Google
		// only gives one the first time an account signs in.
		"access_type":           {"offline"},
		"prompt":                {"consent"},
		"code_challenge":        {req.Challenge},
		"code_challenge_method": {"S256"},
	}
	return p.cfg.AuthURL + "?" + q.Encode(), nil
}

// credential is what Mosso stores for a connection.
type credential struct {
	RefreshToken string `json:"refresh_token"`
}

func parseCredential(cred integration.Credential) (credential, error) {
	var c credential
	if err := json.Unmarshal([]byte(cred.Reveal()), &c); err != nil || c.RefreshToken == "" {
		return c, errors.New("the stored Google credential cannot be read; revoke the connection in Mosso's Settings and connect the account again")
	}
	return c, nil
}

// Exchange implements integration.OAuthProvider: it trades the code for a
// refresh token and names the account.
func (p *Provider) Exchange(ctx context.Context, req integration.OAuthRequest, code string) (integration.Account, error) {
	tok, err := p.token(ctx, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"code_verifier": {req.Verifier},
		"redirect_uri":  {req.RedirectURI},
	})
	if err != nil {
		return integration.Account{}, err
	}
	if tok.RefreshToken == "" {
		return integration.Account{}, errors.New("Google did not return a refresh token, so Mosso could not keep the access; remove Mosso under https://myaccount.google.com/permissions and connect again")
	}
	// What the user really consented to: they can untick permissions.
	granted := strings.Fields(tok.Scope)
	var scopes []string
	switch {
	case slices.Contains(granted, driveFull):
		scopes = []string{ScopeRead, ScopeWrite}
	case slices.Contains(granted, driveReadonly):
		scopes = []string{ScopeRead}
	default:
		// The token is dropped, not revoked: revoking it could end the
		// access of a connection this account already has.
		return integration.Account{}, errors.New("access to Google Drive was not granted on Google's consent page")
	}
	raw, _ := json.Marshal(credential{RefreshToken: tok.RefreshToken})
	cred := integration.Credential(raw)
	p.remember(tok.RefreshToken, tok)

	var about struct {
		User struct {
			Email string `json:"emailAddress"`
			Name  string `json:"displayName"`
		} `json:"user"`
	}
	if err := p.getJSON(ctx, cred, p.cfg.DriveURL+"/about?fields=user(emailAddress,displayName)", &about); err != nil {
		return integration.Account{}, fmt.Errorf("Google gave access, but Mosso could not read which account it is: %w", err)
	}
	// The address is what tells accounts apart: a connected account that
	// signs in again renews its connection.
	label := strings.ToLower(strings.TrimSpace(about.User.Email))
	if label == "" {
		return integration.Account{}, errors.New("Google gave access, but did not say which account it is")
	}
	return integration.Account{Label: label, Credential: cred, Scopes: scopes}, nil
}

// Revoke implements integration.Revoker: Google forgets the refresh token
// and the access tokens made from it. Google may end all of Mosso's access
// to the account with it, which is why an account has one connection.
func (p *Provider) Revoke(ctx context.Context, cred integration.Credential) error {
	c, err := parseCredential(cred)
	if err != nil {
		return err
	}
	p.mu.Lock()
	delete(p.tokens, sha256.Sum256([]byte(c.RefreshToken)))
	p.mu.Unlock()
	return p.revokeToken(ctx, c.RefreshToken)
}

// Kinds of resources, as the UI and the agent see them.
const (
	mimeFolder   = "application/vnd.google-apps.folder"
	mimeShortcut = "application/vnd.google-apps.shortcut"
	mimeDoc      = "application/vnd.google-apps.document"
	mimeSheet    = "application/vnd.google-apps.spreadsheet"
	mimeSlides   = "application/vnd.google-apps.presentation"
	googleApps   = "application/vnd.google-apps."
)

func kind(mime string) string {
	switch mime {
	case mimeSheet:
		return "spreadsheet"
	case mimeDoc:
		return "document"
	case mimeSlides:
		return "presentation"
	}
	return "file"
}

// driveFile is a file's metadata from the Drive API.
type driveFile struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	MimeType string `json:"mimeType"`
	Size     string `json:"size,omitempty"`
	Modified string `json:"modifiedTime,omitempty"`
	Link     string `json:"webViewLink,omitempty"`
	Trashed  bool   `json:"trashed,omitempty"`
}

const fileFields = "id,name,mimeType,size,modifiedTime,webViewLink,trashed"

func (f driveFile) resource() integration.Resource {
	return integration.Resource{ID: f.ID, Name: f.Name, Kind: kind(f.MimeType), URL: f.Link}
}

// fileID is the form of a Drive file ID. An ID is only ever put in a URL
// path after matching it.
var fileID = regexp.MustCompile(`^[A-Za-z0-9_-]{8,200}$`)

// idInURL finds the file ID in the links Google's apps show.
var idInURL = regexp.MustCompile(`/(?:d|file/d|folders)/([A-Za-z0-9_-]{8,200})(?:[/?#]|$)`)

// parseRef returns the file ID a pasted ID or link names.
func parseRef(ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if fileID.MatchString(ref) {
		return ref, nil
	}
	if u, err := url.Parse(ref); err == nil && u.Scheme == "https" && (u.Host == "google.com" || strings.HasSuffix(u.Host, ".google.com")) {
		if m := idInURL.FindStringSubmatch(u.Path); m != nil {
			return m[1], nil
		}
		if id := u.Query().Get("id"); fileID.MatchString(id) {
			return id, nil
		}
	}
	return "", errors.New("that is not a Google Drive link or file ID: paste the address of the file or spreadsheet as your browser shows it")
}

// file reads a file's metadata. id must have matched fileID.
func (p *Provider) file(ctx context.Context, cred integration.Credential, id string) (driveFile, error) {
	var f driveFile
	err := p.getJSON(ctx, cred, p.cfg.DriveURL+"/files/"+id+"?supportsAllDrives=true&fields="+url.QueryEscape(fileFields), &f)
	if err == nil && f.ID != id {
		err = errors.New("Google returned another file than the one asked for")
	}
	return f, err
}

// LookupResource implements integration.ResourceProvider: the file a
// pasted link or ID names, if the account can see it.
func (p *Provider) LookupResource(ctx context.Context, cred integration.Credential, ref string) (integration.Resource, error) {
	id, err := parseRef(ref)
	if err != nil {
		return integration.Resource{}, err
	}
	f, err := p.file(ctx, cred, id)
	switch {
	case err != nil:
		return integration.Resource{}, err
	case f.MimeType == mimeFolder:
		return integration.Resource{}, errors.New("that is a folder: select the files and spreadsheets themselves")
	case f.MimeType == mimeShortcut:
		return integration.Resource{}, errors.New("that is a shortcut: select the file it points to")
	case f.Trashed:
		return integration.Resource{}, errors.New("that file is in the trash")
	}
	return f.resource(), nil
}

// SearchResources implements integration.ResourceProvider: files of the
// account whose name contains the query, most recently changed first.
func (p *Provider) SearchResources(ctx context.Context, cred integration.Credential, query string) ([]integration.Resource, error) {
	q := "trashed = false and mimeType != '" + mimeFolder + "' and mimeType != '" + mimeShortcut + "'"
	if query != "" {
		// A string in Drive's query language: \ and ' are escaped.
		q += " and name contains '" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(query) + "'"
	}
	params := url.Values{
		"q": {q}, "pageSize": {"25"}, "orderBy": {"modifiedTime desc"},
		"fields":            {"files(" + fileFields + ")"},
		"supportsAllDrives": {"true"}, "includeItemsFromAllDrives": {"true"},
	}
	var list struct {
		Files []driveFile `json:"files"`
	}
	if err := p.getJSON(ctx, cred, p.cfg.DriveURL+"/files?"+params.Encode(), &list); err != nil {
		return nil, err
	}
	out := make([]integration.Resource, 0, len(list.Files))
	for _, f := range list.Files {
		out = append(out, f.resource())
	}
	return out, nil
}
