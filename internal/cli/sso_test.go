package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/esivres/mmcli/internal/config"
	"github.com/esivres/mmcli/internal/secrets"
)

// fakeOAuthServer simulates the Mattermost OAuth provider: dynamic client
// registration, authorize (redirecting back with a code), token exchange and
// refresh. It records registrations and token grants for assertions.
type fakeOAuthServer struct {
	*httptest.Server

	registrations atomic.Int32
	codeGrants    atomic.Int32
	refreshGrants atomic.Int32

	mu        sync.Mutex
	codeGrant struct {
		ClientID     string
		ClientSecret string
	}

	accessToken string
	refreshTok  string
}

// lastCodeGrant returns the client credentials presented with the most recent
// authorization-code grant.
func (f *fakeOAuthServer) lastCodeGrant() (clientID, clientSecret string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.codeGrant.ClientID, f.codeGrant.ClientSecret
}

func newFakeOAuthServer(t *testing.T) *fakeOAuthServer {
	t.Helper()
	f := &fakeOAuthServer{accessToken: "oauth-access-1", refreshTok: "oauth-refresh-1"}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v4/oauth/apps/register":
			f.registrations.Add(1)
			var body struct {
				RedirectURIs            []string `json:"redirect_uris"`
				TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if len(body.RedirectURIs) != 1 || !strings.HasPrefix(body.RedirectURIs[0], "http://127.0.0.1:") {
				t.Errorf("DCR redirect_uris = %v", body.RedirectURIs)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"client_id":"dcr-client","client_secret":"dcr-secret"}`))
		case "/oauth/authorize":
			q := r.URL.Query()
			if q.Get("response_type") != "code" || q.Get("client_id") == "" ||
				q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" ||
				q.Get("state") == "" {
				t.Errorf("authorize params = %v", q)
			}
			if q.Get("client_secret") != "" {
				t.Errorf("authorize request must not carry the client secret: %v", q)
			}
			redir, _ := url.Parse(q.Get("redirect_uri"))
			if redir.Scheme != "http" || redir.Host == "" {
				t.Errorf("redirect_uri = %q", q.Get("redirect_uri"))
			}
			v := redir.Query()
			v.Set("code", "authcode-1")
			v.Set("state", q.Get("state"))
			redir.RawQuery = v.Encode()
			http.Redirect(w, r, redir.String(), http.StatusFound)
		case "/oauth/access_token":
			_ = r.ParseForm()
			switch r.PostForm.Get("grant_type") {
			case "authorization_code":
				f.codeGrants.Add(1)
				if r.PostForm.Get("code") != "authcode-1" || r.PostForm.Get("code_verifier") == "" {
					t.Errorf("token form = %v", r.PostForm)
				}
				cid, sec := r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
				f.mu.Lock()
				f.codeGrant.ClientID, f.codeGrant.ClientSecret = cid, sec
				f.mu.Unlock()
				if cid == "dcr-client" && sec == "" {
					// Mattermost's confidential apps reject a secret-less
					// exchange; this is the 401 an old logout caused. A
					// public client (manual, no secret) uses PKCE alone.
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = w.Write([]byte(`{"status_code":401,"id":"api.oauth.invalid_client.app_error","message":"Invalid client credentials"}`))
					return
				}
				// Only confidential clients get a refresh token.
				resp := fmt.Sprintf(`{"access_token":%q,"token_type":"bearer","expires_in":2592000`, f.accessToken)
				if sec != "" {
					resp += fmt.Sprintf(`,"refresh_token":%q`, f.refreshTok)
				}
				_, _ = w.Write([]byte(resp + "}"))
			case "refresh_token":
				f.refreshGrants.Add(1)
				if got, want := r.PostForm.Get("refresh_token"), f.refreshTok; got != want {
					t.Errorf("refresh_token = %q, want %q (rotation not applied)", got, want)
				}
				// Mattermost rotates the refresh token on every grant.
				n := f.refreshGrants.Load() + 1
				f.accessToken = fmt.Sprintf("oauth-access-%d", n)
				f.refreshTok = fmt.Sprintf("oauth-refresh-%d", n)
				_, _ = w.Write([]byte(fmt.Sprintf(
					`{"access_token":%q,"token_type":"bearer","expires_in":2592000,"refresh_token":%q}`,
					f.accessToken, f.refreshTok)))
			default:
				t.Errorf("grant_type = %q", r.PostForm.Get("grant_type"))
			}
		case "/api/v4/users/me":
			if r.Header.Get("Authorization") != "Bearer "+f.accessToken {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"status_code":401,"id":"api.context.session_expired.app_error","message":"Invalid or expired session"}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":"u1","username":"sso-user"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.Server.Close)
	return f
}

// The fake browser performs the authorize request; the server redirects to
// the loopback callback, which the HTTP client follows.
func fakeBrowser(t *testing.T) func(string) error {
	t.Helper()
	return func(u string) error {
		resp, err := http.Get(u) //nolint:gosec // test-only, URL points at httptest server
		if resp != nil {
			_, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		return err
	}
}

// The full flow: DCR, browser round-trip, code exchange, token stored as an
// oauth context; a second login reuses the registration instead of
// registering a new app.
func TestSSOLoginFullFlowAndReuse(t *testing.T) {
	srv := newFakeOAuthServer(t)
	store := secrets.NewMemory()
	d, out, errOut := newDeps(t, store, "")
	d.openBrowser = fakeBrowser(t)

	if code := run(d, []string{"login", "--sso", "--url", srv.URL, "--team", "myteam"}); code != 0 {
		t.Fatalf("login exit %d: %s", code, errOut)
	}
	if srv.registrations.Load() != 1 || srv.codeGrants.Load() != 1 {
		t.Fatalf("registrations=%d codeGrants=%d, want 1/1", srv.registrations.Load(), srv.codeGrants.Load())
	}
	if !strings.Contains(out.String(), `"auth":"oauth"`) || !strings.Contains(out.String(), `"login":"sso-user"`) {
		t.Fatalf("login output = %s", out)
	}
	if tok, err := store.Get(secrets.TokenKey("default")); err != nil || tok != "oauth-access-1" {
		t.Fatalf("stored access token = %q, %v", tok, err)
	}
	if rt, err := store.Get(secrets.RefreshKey("default")); err != nil || rt != "oauth-refresh-1" {
		t.Fatalf("stored refresh token = %q, %v", rt, err)
	}
	if sec, err := store.Get(secrets.OAuthSecretKey("default")); err != nil || sec != "dcr-secret" {
		t.Fatalf("stored client secret = %q, %v", sec, err)
	}

	path, _ := config.DefaultPath()
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	cc, ok := cfg.Get("default")
	if !ok || cc.Auth != config.AuthOAuth || cc.OAuth == nil ||
		cc.OAuth.ClientID != "dcr-client" || !cc.OAuth.Dynamic || cc.OAuth.Port == 0 {
		t.Fatalf("saved context = %+v", cc)
	}
	if cc.LoginID != "sso-user" || cc.DefaultTeam != "myteam" {
		t.Fatalf("context identity = %+v", cc)
	}

	// Re-login on the same context: same registration (redirect port reused),
	// no new app on the server.
	out.Reset()
	if code := run(d, []string{"login", "--sso", "--url", srv.URL}); code != 0 {
		t.Fatalf("re-login exit %d: %s", code, errOut)
	}
	if srv.registrations.Load() != 1 {
		t.Fatalf("re-login registered %d apps, want 1 (registration reuse)", srv.registrations.Load())
	}
}

// An expired access token must be refreshed transparently on the next REST
// call, and the new tokens persisted for later runs.
func TestSSORefreshOn401(t *testing.T) {
	srv := newFakeOAuthServer(t)
	store := secrets.NewMemory()
	d, _, errOut := newDeps(t, store, "")
	d.openBrowser = fakeBrowser(t)

	if code := run(d, []string{"login", "--sso", "--url", srv.URL}); code != 0 {
		t.Fatalf("login exit %d: %s", code, errOut)
	}

	// Server now considers the first access token expired.
	srv.accessToken = "oauth-access-2"
	client, _, _, err := d.buildClient("default")
	if err != nil {
		t.Fatal(err)
	}
	me, err := client.Me(context.Background())
	if err != nil {
		t.Fatalf("Me with transparent refresh: %v", err)
	}
	if me.Username != "sso-user" {
		t.Fatalf("me = %+v", me)
	}
	if srv.refreshGrants.Load() != 1 {
		t.Fatalf("refresh grants = %d, want 1", srv.refreshGrants.Load())
	}
	if tok, _ := store.Get(secrets.TokenKey("default")); tok != "oauth-access-2" {
		t.Fatalf("persisted access token = %q", tok)
	}
	if rt, _ := store.Get(secrets.RefreshKey("default")); rt != "oauth-refresh-2" {
		t.Fatalf("rotated refresh token not persisted: %q", rt)
	}
}

// A second refresh in the same process must send the rotated refresh token;
// otherwise the long-running client (stream) presents a token the server
// already invalidated.
func TestSSORefreshRotatesRefreshToken(t *testing.T) {
	srv := newFakeOAuthServer(t)
	store := secrets.NewMemory()
	d, _, errOut := newDeps(t, store, "")
	d.openBrowser = fakeBrowser(t)

	if code := run(d, []string{"login", "--sso", "--url", srv.URL}); code != 0 {
		t.Fatalf("login exit %d: %s", code, errOut)
	}
	client, _, _, err := d.buildClient("default")
	if err != nil {
		t.Fatal(err)
	}

	// Expire the access token twice; each cycle must use the token returned by
	// the previous grant.
	for i := 2; i <= 3; i++ {
		srv.accessToken = fmt.Sprintf("oauth-access-%d", i)
		if _, err := client.Me(context.Background()); err != nil {
			t.Fatalf("refresh %d: %v", i-1, err)
		}
	}
	if n := srv.refreshGrants.Load(); n != 2 {
		t.Fatalf("refresh grants = %d, want 2", n)
	}
	if tok, _ := store.Get(secrets.TokenKey("default")); tok != "oauth-access-3" {
		t.Fatalf("stored access token = %q", tok)
	}
	if rt, _ := store.Get(secrets.RefreshKey("default")); rt != "oauth-refresh-3" {
		t.Fatalf("stored refresh token = %q", rt)
	}
}

// logout clears session credentials but keeps the OAuth app registration:
// the next login must reuse the stored client_id + secret without a new app
// (and without the 401 a secret-less code exchange produces).
func TestSSOLogoutKeepsOAuthRegistration(t *testing.T) {
	srv := newFakeOAuthServer(t)
	store := secrets.NewMemory()
	d, _, errOut := newDeps(t, store, "")
	d.openBrowser = fakeBrowser(t)

	if code := run(d, []string{"login", "--sso", "--url", srv.URL}); code != 0 {
		t.Fatalf("login exit %d: %s", code, errOut)
	}
	if code := run(d, []string{"logout", "--context", "default"}); code != 0 {
		t.Fatalf("logout exit %d: %s", code, errOut)
	}
	if _, err := store.Get(secrets.TokenKey("default")); err == nil {
		t.Fatal("logout must drop the access token")
	}
	if _, err := store.Get(secrets.RefreshKey("default")); err == nil {
		t.Fatal("logout must drop the refresh token")
	}
	if sec, err := store.Get(secrets.OAuthSecretKey("default")); err != nil || sec != "dcr-secret" {
		t.Fatalf("logout must keep the OAuth app secret: %q, %v", sec, err)
	}

	if code := run(d, []string{"login", "--sso", "--url", srv.URL}); code != 0 {
		t.Fatalf("re-login exit %d: %s", code, errOut)
	}
	if n := srv.registrations.Load(); n != 1 {
		t.Fatalf("re-login registered %d apps, want 1 (registration reuse)", n)
	}
	if n := srv.codeGrants.Load(); n != 2 {
		t.Fatalf("code grants = %d, want 2", n)
	}
}

// A stored dynamic registration whose secret is gone (state left by an older
// mmcli's logout) cannot exchange codes; login must register anew instead of
// reusing a broken client_id.
func TestSSODynamicRegistrationWithoutSecretReregisters(t *testing.T) {
	srv := newFakeOAuthServer(t)
	store := secrets.NewMemory()
	d, _, errOut := newDeps(t, store, "")
	d.openBrowser = fakeBrowser(t)

	if code := run(d, []string{"login", "--sso", "--url", srv.URL}); code != 0 {
		t.Fatalf("login exit %d: %s", code, errOut)
	}
	if err := store.Delete(secrets.OAuthSecretKey("default")); err != nil {
		t.Fatal(err)
	}
	if code := run(d, []string{"login", "--sso", "--url", srv.URL}); code != 0 {
		t.Fatalf("re-login exit %d: %s", code, errOut)
	}
	if n := srv.registrations.Load(); n != 2 {
		t.Fatalf("registrations = %d, want 2 (fresh DCR for the missing secret)", n)
	}
}

// A manual app without a secret is a public OAuth client: no DCR, the
// authorize request and the code grant carry no secret, the server issues no
// refresh token, and the context is stored as a non-dynamic registration.
// Re-login resumes that stored public flow instead of failing or re-registering.
func TestSSOManualPublicClient(t *testing.T) {
	srv := newFakeOAuthServer(t)
	store := secrets.NewMemory()
	d, out, errOut := newDeps(t, store, "")
	d.openBrowser = fakeBrowser(t)

	if code := run(d, []string{"login", "--sso", "--url", srv.URL,
		"--client-id", "public-client"}); code != 0 {
		t.Fatalf("public client login exit %d: %s", code, errOut)
	}
	if n := srv.registrations.Load(); n != 0 {
		t.Fatalf("manual login must not DCR, got %d registrations", n)
	}
	grantID, grantSecret := srv.lastCodeGrant()
	if grantID != "public-client" || grantSecret != "" {
		t.Fatalf("code grant client = %q secret = %q, want public-client and no secret", grantID, grantSecret)
	}
	if _, err := store.Get(secrets.RefreshKey("default")); err == nil {
		t.Fatal("a public client has no refresh token to store")
	}
	if _, err := store.Get(secrets.OAuthSecretKey("default")); err == nil {
		t.Fatal("a public client must not store a client secret")
	}
	if !strings.Contains(out.String(), `"dynamic":false`) || !strings.Contains(out.String(), `"refresh":false`) {
		t.Fatalf("login output = %s", out)
	}
	path, _ := config.DefaultPath()
	cfg, _ := config.Load(path)
	cc, _ := cfg.Get("default")
	if cc.Auth != config.AuthOAuth || cc.OAuth == nil || cc.OAuth.ClientID != "public-client" ||
		cc.OAuth.Dynamic || cc.OAuth.Port == 0 {
		t.Fatalf("saved registration = %+v", cc)
	}
	port := cc.OAuth.Port

	// The stored registration has no secret: re-login resumes the public flow.
	if code := run(d, []string{"login", "--sso", "--url", srv.URL}); code != 0 {
		t.Fatalf("public re-login exit %d: %s", code, errOut)
	}
	if n := srv.registrations.Load(); n != 0 {
		t.Fatalf("re-login registered %d apps, want 0", n)
	}
	grantID, grantSecret = srv.lastCodeGrant()
	if grantID != "public-client" || grantSecret != "" {
		t.Fatalf("re-login code grant client = %q secret = %q", grantID, grantSecret)
	}
	cfg, _ = config.Load(path)
	cc, _ = cfg.Get("default")
	if cc.OAuth == nil || cc.OAuth.ClientID != "public-client" || cc.OAuth.Port != port || cc.OAuth.Dynamic {
		t.Fatalf("registration after re-login = %+v", cc.OAuth)
	}
}

// A manual registration with its secret skips DCR, stores the secret and the
// non-dynamic registration.
func TestSSOManualClientWithSecret(t *testing.T) {
	srv := newFakeOAuthServer(t)
	store := secrets.NewMemory()
	d, out, errOut := newDeps(t, store, "")
	d.openBrowser = fakeBrowser(t)

	if code := run(d, []string{"login", "--sso", "--url", srv.URL,
		"--client-id", "manual-client", "--client-secret", "manual-secret"}); code != 0 {
		t.Fatalf("login exit %d: %s", code, errOut)
	}
	if srv.registrations.Load() != 0 {
		t.Fatalf("manual login must not DCR, got %d registrations", srv.registrations.Load())
	}
	if sec, err := store.Get(secrets.OAuthSecretKey("default")); err != nil || sec != "manual-secret" {
		t.Fatalf("stored client secret = %q, %v", sec, err)
	}
	if !strings.Contains(out.String(), `"client_id":"manual-client"`) {
		t.Fatalf("login output = %s", out)
	}
	path, _ := config.DefaultPath()
	cfg, _ := config.Load(path)
	cc, _ := cfg.Get("default")
	if cc.OAuth == nil || cc.OAuth.Dynamic {
		t.Fatalf("manual registration must be marked non-dynamic: %+v", cc.OAuth)
	}
}

// The client secret may come from stdin or the environment so it stays out
// of argv; the flag wins over both.
func TestSSOClientSecretSources(t *testing.T) {
	srv := newFakeOAuthServer(t)
	store := secrets.NewMemory()
	d, _, errOut := newDeps(t, store, "stdin-secret\n")
	d.openBrowser = fakeBrowser(t)

	if code := run(d, []string{"login", "--sso", "--url", srv.URL,
		"--client-id", "manual-client", "--client-secret-stdin"}); code != 0 {
		t.Fatalf("stdin login exit %d: %s", code, errOut)
	}
	if sec, _ := store.Get(secrets.OAuthSecretKey("default")); sec != "stdin-secret" {
		t.Fatalf("stdin secret stored = %q", sec)
	}

	// A different context: env only.
	t.Setenv("MMCLI_CLIENT_SECRET", "env-secret")
	if code := run(d, []string{"login", "--sso", "--url", srv.URL,
		"--context", "env", "--client-id", "manual-client"}); code != 0 {
		t.Fatalf("env login exit %d: %s", code, errOut)
	}
	if sec, _ := store.Get(secrets.OAuthSecretKey("env")); sec != "env-secret" {
		t.Fatalf("env secret stored = %q", sec)
	}
}

// Rebinding a manually registered context to a different port must fail
// early with a hint, instead of dying on the server's consent page: the
// server's redirect_uri check is an exact match including the port.
func TestSSOManualPortMismatchFailsEarly(t *testing.T) {
	srv := newFakeOAuthServer(t)
	store := secrets.NewMemory()
	d, _, errOut := newDeps(t, store, "")
	d.openBrowser = fakeBrowser(t)

	if code := run(d, []string{"login", "--sso", "--url", srv.URL,
		"--client-id", "manual-client", "--client-secret", "manual-secret"}); code != 0 {
		t.Fatalf("login exit %d: %s", code, errOut)
	}

	// Bind a different free loopback port and force it via --port. The stored
	// secret is reused for the same client_id.
	other, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	otherPort := other.Addr().(*net.TCPAddr).Port
	other.Close()

	if code := run(d, []string{"login", "--sso", "--url", srv.URL,
		"--client-id", "manual-client", "--port", fmt.Sprint(otherPort)}); code != 1 {
		t.Fatalf("port-mismatch login want exit 1, got %d", code)
	}
	if !strings.Contains(errOut.String(), "--port") {
		t.Fatalf("error should hint at --port, got %s", errOut)
	}
}

// A different --client-id is a different registration: the previous client's
// stored port must not block it.
func TestSSONewManualClientIgnoresStoredPort(t *testing.T) {
	srv := newFakeOAuthServer(t)
	store := secrets.NewMemory()
	d, _, errOut := newDeps(t, store, "")
	d.openBrowser = fakeBrowser(t)

	if code := run(d, []string{"login", "--sso", "--url", srv.URL,
		"--client-id", "first-client", "--client-secret", "first-secret"}); code != 0 {
		t.Fatalf("login exit %d: %s", code, errOut)
	}
	other, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	otherPort := other.Addr().(*net.TCPAddr).Port
	other.Close()

	if code := run(d, []string{"login", "--sso", "--url", srv.URL,
		"--client-id", "second-client", "--client-secret", "second-secret",
		"--port", fmt.Sprint(otherPort)}); code != 0 {
		t.Fatalf("new client_id at a new port exit %d: %s", code, errOut)
	}
	path, _ := config.DefaultPath()
	cfg, _ := config.Load(path)
	if cc, _ := cfg.Get("default"); cc.OAuth == nil || cc.OAuth.ClientID != "second-client" || cc.OAuth.Port != otherPort {
		t.Fatalf("saved registration = %+v", cc.OAuth)
	}
}

// Denied authorization (error on the callback) must surface, not hang.
func TestSSODeniedAuthorization(t *testing.T) {
	srv := newFakeOAuthServer(t)
	store := secrets.NewMemory()
	d, _, errOut := newDeps(t, store, "")
	d.openBrowser = func(u string) error {
		v, _ := url.Parse(u)
		q := v.Query()
		redir, _ := url.Parse(q.Get("redirect_uri"))
		rq := redir.Query()
		rq.Set("error", "access_denied")
		rq.Set("state", q.Get("state"))
		redir.RawQuery = rq.Encode()
		resp, err := http.Get(redir.String())
		if resp != nil {
			resp.Body.Close()
		}
		return err
	}

	if code := run(d, []string{"login", "--sso", "--url", srv.URL}); code != 1 {
		t.Fatalf("want exit 1, got %d", code)
	}
	if !strings.Contains(errOut.String(), "access_denied") {
		t.Fatalf("error should carry the OAuth error, got %s", errOut)
	}
}

// --sso conflicts with the credential flags rather than silently ignoring them.
func TestSSOFlagConflicts(t *testing.T) {
	store := secrets.NewMemory()
	d, _, errOut := newDeps(t, store, "")
	if code := run(d, []string{"login", "--sso", "--url", "http://x", "--login-id", "me"}); code != 1 {
		t.Fatalf("want exit 1, got %d", code)
	}
	if !strings.Contains(errOut.String(), "--sso cannot be combined") {
		t.Fatalf("error = %s", errOut)
	}
}

// A login that never receives a callback must time out instead of hanging.
func TestSSOTimeout(t *testing.T) {
	srv := newFakeOAuthServer(t)
	store := secrets.NewMemory()
	d, _, errOut := newDeps(t, store, "")
	d.openBrowser = func(string) error { return nil } // nobody authorizes

	if code := run(d, []string{"login", "--sso", "--url", srv.URL, "--timeout", "300ms"}); code != 1 {
		t.Fatalf("want exit 1, got %d", code)
	}
	if !strings.Contains(errOut.String(), "timed out") {
		t.Fatalf("error = %s", errOut)
	}
}
