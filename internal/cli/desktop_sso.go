package cli

// login --sso --desktop: the SSO flow the Mattermost desktop app uses. It
// needs no OAuth application and no registered callback URL: the CLI generates
// a desktop_token, the browser completes SSO, and Mattermost redirects to
// /login/desktop with a one-time server_token. Exchanging that token for the
// MMAUTHTOKEN session cookie is exactly what the desktop client does
// (api4.loginWithDesktopToken).
//
// The one manual step is transporting the callback URL from the browser to the
// CLI: the page is served by Mattermost, so the CLI cannot bind a loopback and
// receive it. The user pastes the URL (it stays in the address bar because the
// page's forward to mattermost-dev:// is blocked without a user gesture).

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/esivres/mmcli/internal/config"
	"github.com/esivres/mmcli/internal/mm"
	"github.com/esivres/mmcli/internal/output"
	"github.com/esivres/mmcli/internal/secrets"
)

// newDesktopSSOToken generates the client token that ties the browser
// round-trip to this CLI process. The "dev-" prefix makes the desktop page
// target mattermost-dev:// instead of mattermost://, so an installed
// production desktop app does not consume the one-time server token. Tests
// replace it with a fixed value.
var newDesktopSSOToken = func() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate desktop token: %w", err)
	}
	return "dev-" + hex.EncodeToString(b), nil
}

var ssoServiceRe = regexp.MustCompile(`^[a-z0-9]+$`)

// cmdLoginSSODesktop runs `mmcli login --sso --desktop`.
func cmdLoginSSODesktop(d deps, args []string) error {
	fs := flag.NewFlagSet("login --sso --desktop", flag.ContinueOnError)
	fs.SetOutput(d.stderr)
	_ = fs.Bool("sso", false, "log in via the server's SSO")
	_ = fs.Bool("desktop", false, "use the desktop app's SSO token exchange (no OAuth app)")
	name := fs.String("context", "default", "context name")
	baseURL := fs.String("url", "", "Mattermost base URL, e.g. https://mm.example.com")
	team := fs.String("team", "", "default team URL name")
	serviceFlag := fs.String("sso-service", "", "SSO service (saml, openid, gitlab, google, office365); default: detect")
	noBrowser := fs.Bool("no-browser", false, "do not open a browser; print the URL and wait for the pasted callback URL")
	use := fs.Bool("use", false, "make this context current")
	pretty := fs.Bool("pretty", false, "indented JSON output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *baseURL == "" {
		return fmt.Errorf("--url is required")
	}
	base := strings.TrimRight(*baseURL, "/")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	service, err := detectSSOService(ctx, base, *serviceFlag)
	cancel()
	if err != nil {
		return err
	}

	desktopToken, err := newDesktopSSOToken()
	if err != nil {
		return err
	}
	authURL := desktopSSOURL(base, service, desktopToken)
	fmt.Fprintf(d.stderr, "Open this URL, complete SSO, then copy the full public URL of the /login/desktop page (it contains server_token) and paste it here:\n\n  %s\n\n", authURL)
	if !*noBrowser && d.openBrowser != nil {
		if err := d.openBrowser(authURL); err != nil {
			fmt.Fprintf(d.stderr, "could not open a browser (%v); open the URL manually\n", err)
		}
	}

	sc := bufio.NewScanner(d.stdin)
	if !sc.Scan() {
		if err := sc.Err(); err != nil {
			return err
		}
		return fmt.Errorf("no callback URL on stdin")
	}
	serverToken, err := parseDesktopCallback(sc.Text(), base, desktopToken)
	if err != nil {
		return err
	}

	exctx, excancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer excancel()
	user, session, err := mm.ExchangeDesktopToken(exctx, base, serverToken)
	if err != nil {
		return fmt.Errorf("exchange desktop token: %w", err)
	}

	if err := d.store.Set(secrets.TokenKey(*name), session); err != nil {
		return fmt.Errorf("store session token: %w", err)
	}
	path, err := config.DefaultPath()
	if err != nil {
		return err
	}
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	cfg.Set(*name, config.Context{
		URL:         base,
		LoginID:     user.Username,
		DefaultTeam: *team,
		Auth:        config.AuthSession,
	})
	if *use {
		_ = cfg.Use(*name)
	}
	if err := cfg.Save(); err != nil {
		return err
	}
	// Only after Save: other auth material for this context is obsolete.
	if err := d.store.Delete(secrets.PasswordKey(*name)); err != nil {
		return err
	}
	if err := d.store.Delete(secrets.RefreshKey(*name)); err != nil {
		return err
	}

	return output.Emit(d.stdout, map[string]any{
		"status":  "ok",
		"context": *name,
		"url":     *baseURL,
		"login":   user.Username,
		"auth":    config.AuthSession,
		"sso":     service,
		"current": cfg.CurrentName == *name,
	}, *pretty)
}

// clientConfig is the subset of GET /api/v4/config/client that tells which
// SSO method the server offers. The endpoint is served without authentication
// and Mattermost serializes this map as strings ("true"/"false"); accept real
// booleans too, since other versions/tests may send them.
type clientConfig struct {
	EnableSaml                stringBool `json:"EnableSaml"`
	EnableSignUpWithOpenId    stringBool `json:"EnableSignUpWithOpenId"`
	EnableSignUpWithGitLab    stringBool `json:"EnableSignUpWithGitLab"`
	EnableSignUpWithGoogle    stringBool `json:"EnableSignUpWithGoogle"`
	EnableSignUpWithOffice365 stringBool `json:"EnableSignUpWithOffice365"`
	EnableSignInWithEmail     stringBool `json:"EnableSignInWithEmail"`
	EnableSignInWithUsername  stringBool `json:"EnableSignInWithUsername"`
}

type stringBool bool

func (b *stringBool) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		*b = stringBool(strings.EqualFold(s, "true"))
		return nil
	}
	var v bool
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*b = stringBool(v)
	return nil
}

// detectSSOService returns the explicit service or the server's only enabled
// SSO method. Multiple methods require an explicit choice.
func detectSSOService(ctx context.Context, base, explicit string) (string, error) {
	if explicit != "" {
		if !ssoServiceRe.MatchString(explicit) {
			return "", fmt.Errorf("--sso-service %q: want a lowercase service name (saml, openid, gitlab, google, office365)", explicit)
		}
		return explicit, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v4/config/client", nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("detect SSO service: %w (pass --sso-service)", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("detect SSO service: /api/v4/config/client returned %s (pass --sso-service)", resp.Status)
	}
	var cc clientConfig
	if err := json.NewDecoder(resp.Body).Decode(&cc); err != nil {
		return "", fmt.Errorf("detect SSO service: %w (pass --sso-service)", err)
	}
	var methods []string
	if cc.EnableSaml {
		methods = append(methods, "saml")
	}
	if cc.EnableSignUpWithOpenId {
		methods = append(methods, "openid")
	}
	if cc.EnableSignUpWithGitLab {
		methods = append(methods, "gitlab")
	}
	if cc.EnableSignUpWithGoogle {
		methods = append(methods, "google")
	}
	if cc.EnableSignUpWithOffice365 {
		methods = append(methods, "office365")
	}
	switch len(methods) {
	case 0:
		if cc.EnableSignInWithEmail || cc.EnableSignInWithUsername {
			return "", fmt.Errorf("the server has no SSO method enabled; use password login (mmcli login --login-id ...)")
		}
		return "", fmt.Errorf("the server reports no SSO method; pass --sso-service")
	case 1:
		return methods[0], nil
	default:
		return "", fmt.Errorf("multiple SSO methods enabled (%s); pass --sso-service", strings.Join(methods, ", "))
	}
}

// desktopSSOURL builds the endpoint that starts the desktop SSO flow. SAML has
// a dedicated route; every OAuth service (openid, gitlab, ...) uses
// /oauth/<service>/login.
func desktopSSOURL(base, service, desktopToken string) string {
	q := url.Values{"desktop_token": {desktopToken}}
	if service == "saml" {
		return base + "/login/sso/saml?" + q.Encode()
	}
	return base + "/oauth/" + service + "/login?" + q.Encode()
}

// parseDesktopCallback extracts the one-time server_token from the
// /login/desktop URL. The page may have rewritten the scheme to mattermost://
// or mattermost-dev://. client_token must match this process's desktop token:
// it prevents a login-CSRF URL from another attempt.
func parseDesktopCallback(raw, base, wantClient string) (string, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("not a /login/desktop URL: %q", raw)
	}
	switch u.Scheme {
	case "http", "https", "mattermost", "mattermost-dev":
	default:
		return "", fmt.Errorf("unexpected callback URL scheme %q", u.Scheme)
	}
	b, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(u.Host, b.Host) {
		return "", fmt.Errorf("callback URL host %q does not match %q", u.Host, b.Host)
	}
	if strings.TrimSuffix(u.Path, "/") != "/login/desktop" {
		return "", fmt.Errorf("callback URL path %q is not /login/desktop", u.Path)
	}
	q := u.Query()
	if q.Get("client_token") != wantClient {
		return "", fmt.Errorf("client_token does not match this login attempt; restart the login and paste the new URL")
	}
	serverToken := q.Get("server_token")
	if serverToken == "" {
		return "", fmt.Errorf("callback URL has no server_token")
	}
	return serverToken, nil
}
