package mm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The desktop login trades the one-time server_token for a session carried in
// the MMAUTHTOKEN cookie; the body only describes the user.
func TestExchangeDesktopToken(t *testing.T) {
	var gotToken string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v4/users/login/desktop_token" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		var body struct {
			Token string `json:"token"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		gotToken = body.Token
		http.SetCookie(w, &http.Cookie{Name: "MMAUTHTOKEN", Value: "session-1", Path: "/"})
		_, _ = w.Write([]byte(`{"id":"u1","username":"sso-user"}`))
	}))
	defer srv.Close()

	user, session, err := ExchangeDesktopToken(context.Background(), srv.URL, "server-token-1")
	if err != nil {
		t.Fatal(err)
	}
	if gotToken != "server-token-1" {
		t.Fatalf("posted token = %q", gotToken)
	}
	if user.Username != "sso-user" || user.ID != "u1" {
		t.Fatalf("user = %+v", user)
	}
	if session != "session-1" {
		t.Fatalf("session = %q", session)
	}
}

// A 200 without the session cookie is not a usable login: the token must not
// be stored as if it worked.
func TestExchangeDesktopTokenWithoutCookie(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"u1","username":"sso-user"}`))
	}))
	defer srv.Close()

	if _, _, err := ExchangeDesktopToken(context.Background(), srv.URL, "server-token-1"); err == nil ||
		!strings.Contains(err.Error(), "MMAUTHTOKEN") {
		t.Fatalf("err = %v, want a missing-cookie error", err)
	}
}

// A rejected or already consumed server_token is a Mattermost error and must
// keep its identity for callers that distinguish auth failures.
func TestExchangeDesktopTokenRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"status_code":401,"id":"app.desktop_token.validate.invalid","message":"invalid token"}`))
	}))
	defer srv.Close()

	_, _, err := ExchangeDesktopToken(context.Background(), srv.URL, "dead")
	if !IsUnauthorized(err) {
		t.Fatalf("err = %v, want IsUnauthorized", err)
	}
}
