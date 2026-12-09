package mm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// RFC 7636 appendix B test vector: the S256 challenge of a known verifier
// must be exact — the server recomputes it at token exchange time.
func TestS256ChallengeRFC7636Vector(t *testing.T) {
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	want := "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	if got := S256Challenge(verifier); got != want {
		t.Fatalf("challenge = %q, want RFC 7636 vector %q", got, want)
	}
}

// The generated verifier must satisfy the server's PKCE constraints
// (43..128 chars, unreserved base64url alphabet) and match its challenge.
func TestPKCEConstraints(t *testing.T) {
	v, c, err := PKCE()
	if err != nil {
		t.Fatal(err)
	}
	if len(v) != 43 {
		t.Fatalf("verifier length = %d, want 43", len(v))
	}
	for _, r := range v {
		if !strings.ContainsRune("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~", r) {
			t.Fatalf("verifier %q has char outside the RFC 7636 alphabet", v)
		}
	}
	if S256Challenge(v) != c {
		t.Fatal("challenge does not match verifier")
	}
}

// AuthorizeURL must carry every parameter the server's AuthorizeRequest
// parses, with S256 as the only accepted challenge method.
func TestAuthorizeURLParameters(t *testing.T) {
	u, err := url.Parse(AuthorizeURL("https://mm.example.com/", "cid", "http://127.0.0.1:8315/callback", "st", "ch"))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Path != "/oauth/authorize" ||
		q.Get("response_type") != "code" ||
		q.Get("client_id") != "cid" ||
		q.Get("redirect_uri") != "http://127.0.0.1:8315/callback" ||
		q.Get("state") != "st" ||
		q.Get("code_challenge") != "ch" ||
		q.Get("code_challenge_method") != "S256" {
		t.Fatalf("authorize URL missing/incorrect params: %s", u)
	}
}

// RegisterClient must send the RFC 7591 shape the server's DCR handler
// decodes and surface the server's DCR error format.
func TestRegisterClient(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v4/oauth/apps/register" {
			t.Errorf("path = %s", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"client_id":"abc123","client_secret":"sec","redirect_uris":["http://127.0.0.1:8315/callback"],"token_endpoint_auth_method":"client_secret_post"}`))
	}))
	t.Cleanup(srv.Close)

	reg, err := RegisterClient(context.Background(), srv.URL, "http://127.0.0.1:8315/callback", true)
	if err != nil {
		t.Fatal(err)
	}
	if reg.ClientID != "abc123" || reg.Secret != "sec" {
		t.Fatalf("registration = %+v", reg)
	}
	uris, _ := gotBody["redirect_uris"].([]any)
	if len(uris) != 1 || uris[0] != "http://127.0.0.1:8315/callback" ||
		gotBody["token_endpoint_auth_method"] != "client_secret_post" {
		t.Fatalf("DCR request body = %v", gotBody)
	}
}

func TestRegisterClientPublicAsksForNone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["token_endpoint_auth_method"] != "none" {
			t.Errorf("auth method = %v, want none", body["token_endpoint_auth_method"])
		}
		_, _ = w.Write([]byte(`{"client_id":"pub"}`))
	}))
	t.Cleanup(srv.Close)
	reg, err := RegisterClient(context.Background(), srv.URL, "http://127.0.0.1:8315/callback", false)
	if err != nil {
		t.Fatal(err)
	}
	if reg.Secret != "" {
		t.Fatalf("public client must not get a secret, got %q", reg.Secret)
	}
}

func TestRegisterClientDCRError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"unsupported_operation","error_description":"Dynamic client registration is disabled"}`))
	}))
	t.Cleanup(srv.Close)
	_, err := RegisterClient(context.Background(), srv.URL, "http://127.0.0.1:8315/callback", true)
	if err == nil || !strings.Contains(err.Error(), "unsupported_operation") {
		t.Fatalf("err = %v, want the server's DCR error surfaced", err)
	}
}

// ExchangeCode must post the exact form the server's token handler parses;
// a public client (no secret) must not send client_secret at all — the
// server rejects public clients that present one.
func TestExchangeCodeForm(t *testing.T) {
	var gotForm url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		gotForm = r.PostForm
		_, _ = w.Write([]byte(`{"access_token":"at","token_type":"bearer","expires_in":2592000,"refresh_token":"rt"}`))
	}))
	t.Cleanup(srv.Close)

	tok, err := ExchangeCode(context.Background(), srv.URL, CodeExchange{
		ClientID: "cid", ClientSecret: "sec", Code: "thecode",
		RedirectURI: "http://127.0.0.1:8315/callback", Verifier: "ver",
	})
	if err != nil {
		t.Fatal(err)
	}
	if tok.Access != "at" || tok.Refresh != "rt" || tok.ExpiresIn != 2592000 || tok.Type != "bearer" {
		t.Fatalf("token = %+v", tok)
	}
	want := map[string]string{
		"grant_type":    "authorization_code",
		"client_id":     "cid",
		"code":          "thecode",
		"redirect_uri":  "http://127.0.0.1:8315/callback",
		"code_verifier": "ver",
		"client_secret": "sec",
	}
	for k, v := range want {
		if gotForm.Get(k) != v {
			t.Errorf("form %s = %q, want %q", k, gotForm.Get(k), v)
		}
	}
}

func TestExchangeCodePublicOmitsSecret(t *testing.T) {
	var sentSecret bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		sentSecret = r.PostForm.Has("client_secret")
		_, _ = w.Write([]byte(`{"access_token":"at"}`))
	}))
	t.Cleanup(srv.Close)
	_, err := ExchangeCode(context.Background(), srv.URL, CodeExchange{
		ClientID: "cid", Code: "c", RedirectURI: "http://127.0.0.1:9/cb", Verifier: "v",
	})
	if err != nil {
		t.Fatal(err)
	}
	if sentSecret {
		t.Fatal("public client must not send client_secret")
	}
}

func TestRefreshTokenForm(t *testing.T) {
	var gotForm url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		gotForm = r.PostForm
		_, _ = w.Write([]byte(`{"access_token":"at2","refresh_token":"rt2"}`))
	}))
	t.Cleanup(srv.Close)
	tok, err := RefreshToken(context.Background(), srv.URL, RefreshExchange{
		ClientID: "cid", ClientSecret: "sec", RefreshToken: "rt",
	})
	if err != nil {
		t.Fatal(err)
	}
	if tok.Access != "at2" || tok.Refresh != "rt2" {
		t.Fatalf("token = %+v", tok)
	}
	if gotForm.Get("grant_type") != "refresh_token" || gotForm.Get("refresh_token") != "rt" ||
		gotForm.Get("client_secret") != "sec" {
		t.Fatalf("refresh form = %v", gotForm)
	}
}

func TestTokenRequestErrorPropagates(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"status_code":400,"id":"api.oauth.get_access_token.expired_code.app_error","message":"Invalid or expired authorization code"}`))
	}))
	t.Cleanup(srv.Close)
	_, err := ExchangeCode(context.Background(), srv.URL, CodeExchange{
		ClientID: "cid", Code: "c", RedirectURI: "http://127.0.0.1:9/cb", Verifier: "v",
	})
	if err == nil || !strings.Contains(err.Error(), "Invalid or expired authorization code") {
		t.Fatalf("err = %v", err)
	}
}

// A token response without access_token must not be accepted silently.
func TestTokenResponseWithoutAccessToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"token_type":"bearer"}`))
	}))
	t.Cleanup(srv.Close)
	_, err := ExchangeCode(context.Background(), srv.URL, CodeExchange{
		ClientID: "cid", Code: "c", RedirectURI: "http://127.0.0.1:9/cb", Verifier: "v",
	})
	if err == nil {
		t.Fatal("want error for missing access_token")
	}
}
