package cli

// login --sso: OAuth 2.0 authorization-code flow with PKCE and a loopback
// redirect against the Mattermost server's built-in OAuth provider. The user
// authenticates in the browser (SSO, MFA, whatever the server requires) and
// approves the app; mmcli exchanges the code and stores the tokens.
//
// Registration handling: the server's redirect_uri check is an exact string
// match (OAuthApp.IsValidRedirectURL), so the loopback port is part of the
// registration. mmcli therefore prefers a stable port: --port, then the port
// stored in the context, then a small default range. A dynamic client
// registration (DCR) can be transparently re-created for a new port or when
// its client secret is gone; a manual registration (--client-id) bound to a
// different port fails early with a hint instead of dying on the server's
// consent page. A manual app may be public (no secret; PKCE only, and the
// token grant omits client_secret) or confidential (the secret is sent on the
// token exchange); both are stored as non-dynamic registrations.

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/esivres/mmcli/internal/config"
	"github.com/esivres/mmcli/internal/mm"
	"github.com/esivres/mmcli/internal/output"
	"github.com/esivres/mmcli/internal/secrets"
)

// defaultSSOPorts is the loopback port range tried when neither --port nor a
// stored port is available. Registrations are stored with the chosen port so
// subsequent logins rebind it and keep the redirect URI valid.
var defaultSSOPorts = []int{8315, 8316, 8317, 8318, 8319}

// cmdLoginSSO runs `mmcli login --sso`.
func cmdLoginSSO(d deps, args []string) error {
	fs := flag.NewFlagSet("login --sso", flag.ContinueOnError)
	fs.SetOutput(d.stderr)
	sso := fs.Bool("sso", false, "log in via OAuth 2.0 in the browser (SSO-friendly; for password-disabled servers)")
	_ = sso
	name := fs.String("context", "default", "context name")
	url := fs.String("url", "", "Mattermost base URL, e.g. https://mm.example.com")
	team := fs.String("team", "", "default team URL name")
	clientID := fs.String("client-id", "", "OAuth app client_id (skip dynamic client registration)")
	clientSecret := fs.String("client-secret", "", "client secret for a confidential app (insecure; prefer --client-secret-stdin)")
	clientSecretStdin := fs.Bool("client-secret-stdin", false, "read the confidential app's client secret from the first line of stdin")
	portFlag := fs.Int("port", 0, "loopback port for the redirect URI (default: stored, then "+fmt.Sprint(defaultSSOPorts)+")")
	timeout := fs.Duration("timeout", 5*time.Minute, "how long to wait for the browser login")
	noBrowser := fs.Bool("no-browser", false, "do not open a browser; print the authorize URL and wait")
	use := fs.Bool("use", false, "make this context current")
	pretty := fs.Bool("pretty", false, "indented JSON output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *url == "" {
		return fmt.Errorf("--url is required")
	}

	secret, err := readClientSecret(d, *clientSecret, *clientSecretStdin)
	if err != nil {
		return err
	}

	path, err := config.DefaultPath()
	if err != nil {
		return err
	}
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}

	// Prefer the port the registration was stored with, so an existing
	// redirect URI keeps matching.
	storedPort := 0
	storedOAuth := (*config.OAuth)(nil)
	if existing, ok := cfg.Get(*name); ok && existing.OAuth != nil {
		storedOAuth = existing.OAuth
		storedPort = existing.OAuth.Port
	}
	port := *portFlag
	if port == 0 {
		port = storedPort
	}

	ln, port, err := listenLoopback(port)
	if err != nil {
		return err
	}
	defer ln.Close()
	redirectURI := fmt.Sprintf("http://127.0.0.1:%d/callback", port)

	// Resolve the app registration: explicit flags > stored context > DCR.
	dynamic := false
	cid := *clientID
	switch {
	case cid != "":
		// Manual registration. The stored secret and its port binding belong
		// to the stored client_id only.
		if storedOAuth != nil && storedOAuth.ClientID == cid {
			if secret == "" {
				if v, err := d.store.Get(secrets.OAuthSecretKey(*name)); err == nil {
					secret = v
				}
			}
			if storedPort != 0 && storedPort != port {
				return fmt.Errorf("context %q is registered for redirect port %d; re-run with --port %d (or delete the context and re-login to register anew)", *name, storedPort, storedPort)
			}
		}
	case storedOAuth != nil && storedOAuth.ClientID != "":
		cid = storedOAuth.ClientID
		dynamic = storedOAuth.Dynamic
		if v, err := d.store.Get(secrets.OAuthSecretKey(*name)); err == nil {
			secret = v
		}
		switch {
		case dynamic && secret == "":
			// A confidential DCR client cannot exchange codes without its
			// secret (an older mmcli's logout deleted it): register anew.
			dynamic, cid, secret = false, "", ""
		case storedPort != 0 && storedPort != port:
			if !dynamic {
				return fmt.Errorf("context %q is registered for redirect port %d; re-run with --port %d (or delete the context and re-login to register anew)", *name, storedPort, storedPort)
			}
			// Dynamic registration: re-create for the new port, the old app
			// entry stays on the server and can be removed by the admin.
			dynamic, cid, secret = false, "", ""
		}
		// A manual registration without a secret resumes as a public client:
		// the authorize request already omits it, the token exchange omits
		// client_secret, and the server issues no refresh token.
	default:
		dynamic = true // no registration yet: dynamic client registration
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	if cid == "" {
		reg, err := mm.RegisterClient(ctx, *url, redirectURI, true)
		if err != nil {
			return fmt.Errorf("%w\n\nOAuth client registration needs \"Enable dynamic client registration\" "+
				"on the server, or an admin-registered OAuth app: pass --client-id (add --client-secret-stdin if the app is confidential)", err)
		}
		cid, secret, dynamic = reg.ClientID, reg.Secret, true
	}

	state, err := mm.RandomState()
	if err != nil {
		return err
	}
	verifier, challenge, err := mm.PKCE()
	if err != nil {
		return err
	}

	result := make(chan ssoResult, 1)
	srv := &http.Server{Handler: ssoCallbackHandler(state, result)}
	go func() { _ = srv.Serve(ln) }() // ln is closed via defer; Serve returns on Close
	defer srv.Close()

	authURL := mm.AuthorizeURL(*url, cid, redirectURI, state, challenge)
	fmt.Fprintf(d.stderr, "Opening browser for login:\n\n  %s\n\n", authURL)
	if !*noBrowser && d.openBrowser != nil {
		if err := d.openBrowser(authURL); err != nil {
			fmt.Fprintf(d.stderr, "could not open a browser (%v); open the URL manually\n", err)
		}
	}

	var res ssoResult
	select {
	case res = <-result:
	case <-ctx.Done():
		srv.Close()
		return fmt.Errorf("login timed out after %s; no authorization received", *timeout)
	}
	if res.err != "" {
		return fmt.Errorf("authorization failed: %s", res.err)
	}

	tok, err := mm.ExchangeCode(ctx, *url, mm.CodeExchange{
		ClientID: cid, ClientSecret: secret, Code: res.code,
		RedirectURI: redirectURI, Verifier: verifier,
	})
	if err != nil {
		return fmt.Errorf("exchange authorization code: %w", err)
	}

	me, err := mm.New(*url, tok.Access, "", "").Me(ctx)
	if err != nil {
		return fmt.Errorf("validate oauth token: %w", err)
	}

	if err := d.store.Set(secrets.TokenKey(*name), tok.Access); err != nil {
		return fmt.Errorf("store token: %w", err)
	}
	if tok.Refresh != "" {
		if err := d.store.Set(secrets.RefreshKey(*name), tok.Refresh); err != nil {
			return fmt.Errorf("store refresh token: %w", err)
		}
	}
	if secret != "" {
		if err := d.store.Set(secrets.OAuthSecretKey(*name), secret); err != nil {
			return fmt.Errorf("store client secret: %w", err)
		}
	}

	cfg.Set(*name, config.Context{
		URL:         strings.TrimRight(*url, "/"),
		LoginID:     me.Username,
		DefaultTeam: *team,
		Auth:        config.AuthOAuth,
		OAuth:       &config.OAuth{ClientID: cid, Port: port, Dynamic: dynamic},
	})
	if *use {
		_ = cfg.Use(*name)
	}
	if err := cfg.Save(); err != nil {
		return err
	}
	// Only after Save: other auth material for this context is obsolete.
	// Stale refresh tokens and client secrets from a previous client must
	// not survive when the new login has none.
	if err := d.store.Delete(secrets.PasswordKey(*name)); err != nil {
		return err
	}
	if tok.Refresh == "" {
		if err := d.store.Delete(secrets.RefreshKey(*name)); err != nil {
			return err
		}
	}
	if secret == "" {
		if err := d.store.Delete(secrets.OAuthSecretKey(*name)); err != nil {
			return err
		}
	}

	return output.Emit(d.stdout, map[string]any{
		"status":     "ok",
		"context":    *name,
		"url":        *url,
		"login":      me.Username,
		"auth":       config.AuthOAuth,
		"current":    cfg.CurrentName == *name,
		"client_id":  cid,
		"dynamic":    dynamic,
		"expires_in": tok.ExpiresIn,
		"refresh":    tok.Refresh != "",
	}, *pretty)
}

// ssoResult is delivered by the loopback callback handler.
type ssoResult struct {
	code string
	err  string // OAuth error parameter, if the authorization was denied
}

// ssoCallbackHandler serves exactly one callback: it validates the state,
// captures the code (or the OAuth error), and answers with a page the user
// can close. Late or wrong-state requests get an error page and do not
// overwrite the first result.
func ssoCallbackHandler(wantState string, result chan<- ssoResult) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/callback" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		if q.Get("state") != wantState {
			http.Error(w, "state mismatch; restart the login in the terminal", http.StatusBadRequest)
			return
		}
		res := ssoResult{code: q.Get("code"), err: q.Get("error")}
		select {
		case result <- res:
			if res.err != "" {
				fmt.Fprintln(w, "<p>Authorization failed:", res.err, "— return to the terminal.</p>")
				return
			}
			fmt.Fprintln(w, "<p>Authorization received; return to the terminal.</p>")
		default:
			http.Error(w, "login already finished; close this page", http.StatusGone)
		}
	})
}

// listenLoopback binds 127.0.0.1 on want (if non-zero), then the default
// range, then any free port, returning the listener and the actual port.
func listenLoopback(want int) (net.Listener, int, error) {
	if want != 0 {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", want))
		if err != nil {
			return nil, 0, fmt.Errorf("bind 127.0.0.1:%d: %w", want, err)
		}
		return ln, want, nil
	}
	for _, p := range defaultSSOPorts {
		if ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p)); err == nil {
			return ln, p, nil
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, 0, fmt.Errorf("bind loopback: %w", err)
	}
	return ln, ln.Addr().(*net.TCPAddr).Port, nil
}

// refreshHook returns a client.OnUnauthorized implementation that exchanges
// the context's refresh token and persists the new tokens in the keyring.
// A missing refresh token or OAuth registration disables refreshing.
func (d deps) refreshHook(ctxName string, cc config.Context) func(context.Context) (string, error) {
	if cc.OAuth == nil {
		return nil
	}
	refresh, err := d.store.Get(secrets.RefreshKey(ctxName))
	if err != nil || refresh == "" {
		return nil
	}
	secret, _ := d.store.Get(secrets.OAuthSecretKey(ctxName))
	// Mattermost rotates refresh tokens on every grant, so the closure's copy
	// is authoritative. The mutex also serializes refreshes when the client
	// (and its hook) is shared, keeping one rotating token from being raced.
	var mu sync.Mutex
	return func(ctx context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		tok, err := mm.RefreshToken(ctx, cc.URL, mm.RefreshExchange{
			ClientID: cc.OAuth.ClientID, ClientSecret: secret, RefreshToken: refresh,
		})
		if err != nil {
			// Keep the apiError identity: stream treats a rejected refresh as
			// final and must not retry a dead token.
			if mm.IsAuthRejected(err) {
				return "", fmt.Errorf("refresh token rejected (revoked or expired); re-login with `mmcli login --sso`: %w", err)
			}
			return "", err
		}
		// Adopt the rotated token before anything can fail, so a retry never
		// sends the token the server just invalidated.
		if tok.Refresh != "" {
			refresh = tok.Refresh
		}
		if err := d.store.Set(secrets.TokenKey(ctxName), tok.Access); err != nil {
			return "", fmt.Errorf("store refreshed token: %w", err)
		}
		if tok.Refresh != "" {
			if err := d.store.Set(secrets.RefreshKey(ctxName), tok.Refresh); err != nil {
				return "", fmt.Errorf("store refreshed refresh token: %w", err)
			}
		}
		return tok.Access, nil
	}
}

// readClientSecret resolves the OAuth client secret from (in order): flag,
// stdin, env. Unlike the password there is no implicit stdin fallback: a
// login without a secret is valid (dynamic registration or a public manual
// app).
func readClientSecret(d deps, flagVal string, fromStdin bool) (string, error) {
	if flagVal != "" {
		return flagVal, nil
	}
	if fromStdin {
		sc := bufio.NewScanner(d.stdin)
		if sc.Scan() {
			return strings.TrimRight(sc.Text(), "\r\n"), sc.Err()
		}
		return "", fmt.Errorf("no client secret on stdin")
	}
	return os.Getenv("MMCLI_CLIENT_SECRET"), nil
}
