package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/esivres/mmcli/internal/config"
	"github.com/esivres/mmcli/internal/secrets"
)

// The desktop SSO flow: auto-detect OpenID, print the /oauth/openid/login URL
// with our desktop_token, accept the pasted /login/desktop URL, exchange the
// one-time server_token for a session and store a session context.
func TestSSODesktopLogin(t *testing.T) {
	oldToken := newDesktopSSOToken
	newDesktopSSOToken = func() (string, error) { return "dev-test", nil }
	t.Cleanup(func() { newDesktopSSOToken = oldToken })

	var exchanges atomic.Int32
	var gotServerToken string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v4/config/client":
			// Mattermost's limited client config is a map of strings.
			_, _ = w.Write([]byte(`{"EnableSignUpWithOpenId":"true","EnableSaml":"false"}`))
		case "/api/v4/users/login/desktop_token":
			exchanges.Add(1)
			var body struct {
				Token string `json:"token"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotServerToken = body.Token
			http.SetCookie(w, &http.Cookie{Name: "MMAUTHTOKEN", Value: "session-1", Path: "/"})
			_, _ = w.Write([]byte(`{"id":"u1","username":"sso-user"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "http://")
	callback := "http://" + host + "/login/desktop?client_token=dev-test&server_token=stoken-1"
	store := secrets.NewMemory()
	d, out, errOut := newDeps(t, store, callback+"\n")
	var opened string
	d.openBrowser = func(u string) error {
		opened = u
		return nil
	}

	if code := run(d, []string{"login", "--sso", "--desktop", "--url", srv.URL,
		"--context", "work", "--team", "myteam"}); code != 0 {
		t.Fatalf("login exit %d: %s", code, errOut)
	}
	if want := srv.URL + "/oauth/openid/login?desktop_token=dev-test"; opened != want {
		t.Fatalf("opened %q, want %q", opened, want)
	}
	if exchanges.Load() != 1 || gotServerToken != "stoken-1" {
		t.Fatalf("exchanges=%d server_token=%q", exchanges.Load(), gotServerToken)
	}
	if tok, err := store.Get(secrets.TokenKey("work")); err != nil || tok != "session-1" {
		t.Fatalf("stored session token = %q, %v", tok, err)
	}
	if !strings.Contains(out.String(), `"auth":"session"`) || !strings.Contains(out.String(), `"sso":"openid"`) ||
		!strings.Contains(out.String(), `"login":"sso-user"`) {
		t.Fatalf("login output = %s", out)
	}

	path, err := config.DefaultPath()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	cc, ok := cfg.Get("work")
	if !ok || cc.Auth != config.AuthSession || cc.URL != srv.URL ||
		cc.LoginID != "sso-user" || cc.DefaultTeam != "myteam" {
		t.Fatalf("saved context = %+v", cc)
	}
}

// A callback URL from another login attempt must be rejected before the
// one-time token is exchanged: otherwise a crafted link could log the CLI into
// someone else's account.
func TestSSODesktopRejectsForeignClientToken(t *testing.T) {
	oldToken := newDesktopSSOToken
	newDesktopSSOToken = func() (string, error) { return "dev-test", nil }
	t.Cleanup(func() { newDesktopSSOToken = oldToken })

	var exchanges atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v4/users/login/desktop_token" {
			exchanges.Add(1)
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "http://")
	callback := "http://" + host + "/login/desktop?client_token=other&server_token=stoken-1"
	store := secrets.NewMemory()
	d, _, errOut := newDeps(t, store, callback+"\n")
	d.openBrowser = func(string) error { return nil }

	if code := run(d, []string{"login", "--sso", "--desktop", "--sso-service", "openid",
		"--url", srv.URL, "--context", "work"}); code == 0 {
		t.Fatal("login with a foreign client_token must fail")
	}
	if exchanges.Load() != 0 {
		t.Fatalf("exchanged a token from another login attempt: %d", exchanges.Load())
	}
	if _, err := store.Get(secrets.TokenKey("work")); err == nil {
		t.Fatal("no session token must be stored")
	}
	if !strings.Contains(errOut.String(), "client_token") {
		t.Fatalf("error = %s, want a client_token mismatch", errOut)
	}
}

func TestParseDesktopCallback(t *testing.T) {
	const base = "https://mm.example.com"
	const good = "https://mm.example.com/login/desktop?client_token=dev-x&server_token=s1"
	cases := []struct {
		name    string
		raw     string
		want    string
		wantErr string
	}{
		{"https", good, "s1", ""},
		{"mattermost scheme", "mattermost://mm.example.com/login/desktop?client_token=dev-x&server_token=s1", "s1", ""},
		{"mattermost-dev scheme", "mattermost-dev://mm.example.com/login/desktop?client_token=dev-x&server_token=s1", "s1", ""},
		{"trailing slash", "https://mm.example.com/login/desktop/?client_token=dev-x&server_token=s1", "s1", ""},
		{"host case", "https://MM.EXAMPLE.COM/login/desktop?client_token=dev-x&server_token=s1", "s1", ""},
		{"wrong host", "https://evil.example/login/desktop?client_token=dev-x&server_token=s1", "", "does not match"},
		{"wrong path", "https://mm.example.com/login?client_token=dev-x&server_token=s1", "", "not /login/desktop"},
		{"wrong client", "https://mm.example.com/login/desktop?client_token=other&server_token=s1", "", "client_token"},
		{"missing server", "https://mm.example.com/login/desktop?client_token=dev-x", "", "no server_token"},
		{"bad scheme", "javascript://mm.example.com/login/desktop?client_token=dev-x&server_token=s1", "", "scheme"},
		{"garbage", "not a url", "", "not a /login/desktop URL"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseDesktopCallback(tc.raw, base, "dev-x")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}
