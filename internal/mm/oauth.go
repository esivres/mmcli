package mm

// OAuth 2.0 authorization-code flow helpers for a Mattermost server acting as
// an OAuth 2.0 provider (docs.mattermost.com, "Use OAuth2.0 with Mattermost").
// Server endpoints (server/channels/web/oauth.go, model/oauth_metadata.go):
//
//	authorize	GET/POST /oauth/authorize
//	token		POST /oauth/access_token	(application/x-www-form-urlencoded)
//	register	POST /api/v4/oauth/apps/register (RFC 7591 DCR)
//
// The server requires an exact redirect_uri match against the registered
// callback URLs (OAuthApp.IsValidRedirectURL), so the loopback port is part
// of the registration. PKCE (RFC 7636, S256 only) is mandatory for public
// clients and optional for confidential ones; mmcli always sends it.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

const (
	oauthAuthorizePath = "/oauth/authorize"
	oauthTokenPath     = "/oauth/access_token"
	oauthRegisterPath  = "/api/v4/oauth/apps/register"

	grantAuthorizationCode = "authorization_code"
	grantRefreshToken      = "refresh_token"

	authMethodNone       = "none"
	authMethodSecretPost = "client_secret_post"

	pkceMethodS256 = "S256"
)

// Token is the OAuth access token response (model.AccessResponse).
type Token struct {
	Access    string `json:"access_token"`
	Type      string `json:"token_type"`
	ExpiresIn int32  `json:"expires_in"`
	Scope     string `json:"scope"`
	Refresh   string `json:"refresh_token"`
}

// S256Challenge returns the RFC 7636 S256 code challenge for verifier
// (base64url of the SHA-256 digest, no padding).
func S256Challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// PKCE generates an RFC 7636 code verifier and its S256 challenge. 32 random
// bytes encode to 43 base64url characters, within the server's 43..128 limit.
func PKCE() (verifier, challenge string, err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", "", fmt.Errorf("generate PKCE verifier: %w", err)
	}
	verifier = base64.RawURLEncoding.EncodeToString(b)
	return verifier, S256Challenge(verifier), nil
}

// RandomState returns a base64url-encoded random state parameter.
func RandomState() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate state: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// AuthorizeURL builds the /oauth/authorize URL for the code flow.
func AuthorizeURL(baseURL, clientID, redirectURI, state, challenge string) string {
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"state":                 {state},
		"code_challenge":        {challenge},
		"code_challenge_method": {pkceMethodS256},
	}
	return strings.TrimRight(baseURL, "/") + oauthAuthorizePath + "?" + q.Encode()
}

// ClientRegistration is the subset of the RFC 7591 response mmcli needs.
// Secret is empty for public clients (token_endpoint_auth_method "none").
type ClientRegistration struct {
	ClientID string
	Secret   string
}

// dcrError is the server's dynamic client registration error shape
// (model.DCRError: {"error", "error_description"}).
type dcrError struct {
	Error       string `json:"error"`
	Description string `json:"error_description"`
}

// RegisterClient performs RFC 7591 dynamic client registration. The server
// must have EnableDynamicClientRegistration on; on disabled it answers 400
// error "unsupported_operation". With confidential=true the client is
// registered with token_endpoint_auth_method "client_secret_post" and gets a
// secret (enabling refresh tokens); otherwise it is a PKCE-only public client.
func RegisterClient(ctx context.Context, baseURL, redirectURI string, confidential bool) (*ClientRegistration, error) {
	method := authMethodNone
	if confidential {
		method = authMethodSecretPost
	}
	body, _ := json.Marshal(map[string]any{
		"redirect_uris":              []string{redirectURI},
		"token_endpoint_auth_method": method,
		"client_name":                "mmcli",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(baseURL, "/")+oauthRegisterPath, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("client registration request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		var e dcrError
		if err := json.NewDecoder(resp.Body).Decode(&e); err == nil && e.Error != "" {
			return nil, fmt.Errorf("oauth client registration: %s: %s", e.Error, e.Description)
		}
		return nil, decodeAPIError(resp)
	}
	var out struct {
		ClientID     string  `json:"client_id"`
		ClientSecret *string `json:"client_secret"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode client registration response: %w", err)
	}
	if out.ClientID == "" {
		return nil, fmt.Errorf("client registration returned no client_id")
	}
	reg := &ClientRegistration{ClientID: out.ClientID}
	if out.ClientSecret != nil {
		reg.Secret = *out.ClientSecret
	}
	return reg, nil
}

// CodeExchange holds the parameters for exchanging an authorization code.
type CodeExchange struct {
	ClientID     string
	ClientSecret string // empty for public clients
	Code         string
	RedirectURI  string
	Verifier     string // PKCE code verifier
}

// ExchangeCode swaps an authorization code for tokens. The access token is a
// regular Mattermost session token (usable as Bearer, incl. WebSocket).
func ExchangeCode(ctx context.Context, baseURL string, ex CodeExchange) (*Token, error) {
	form := url.Values{
		"grant_type":    {grantAuthorizationCode},
		"client_id":     {ex.ClientID},
		"code":          {ex.Code},
		"redirect_uri":  {ex.RedirectURI},
		"code_verifier": {ex.Verifier},
	}
	if ex.ClientSecret != "" {
		form.Set("client_secret", ex.ClientSecret)
	}
	return tokenRequest(ctx, baseURL, form)
}

// RefreshExchange holds the parameters for a refresh token grant. Only
// confidential clients get refresh tokens; public clients get 400.
type RefreshExchange struct {
	ClientID     string
	ClientSecret string
	RefreshToken string
}

// RefreshToken exchanges a refresh token for a new access token (and usually
// a new refresh token; clients MUST replace the old one when present).
func RefreshToken(ctx context.Context, baseURL string, rx RefreshExchange) (*Token, error) {
	form := url.Values{
		"grant_type":    {grantRefreshToken},
		"client_id":     {rx.ClientID},
		"refresh_token": {rx.RefreshToken},
	}
	if rx.ClientSecret != "" {
		form.Set("client_secret", rx.ClientSecret)
	}
	return tokenRequest(ctx, baseURL, form)
}

// tokenRequest posts a grant to /oauth/access_token and decodes the response.
func tokenRequest(ctx context.Context, baseURL string, form url.Values) (*Token, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(baseURL, "/")+oauthTokenPath, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("token request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeAPIError(resp)
	}
	var t Token
	if err := json.NewDecoder(resp.Body).Decode(&t); err != nil {
		return nil, fmt.Errorf("decode token response: %w", err)
	}
	if t.Access == "" {
		return nil, fmt.Errorf("token response has no access_token")
	}
	return &t, nil
}
