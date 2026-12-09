package mm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// OnUnauthorized recovers a token-only client from an expired token: the 401
// triggers the hook once, the retried request goes out with the fresh token,
// and the hook is not called again while the new token is accepted.
func TestOnUnauthorizedRefreshesAndRetries(t *testing.T) {
	var hookCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fresh" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"status_code":401,"id":"api.context.session_expired.app_error","message":"Invalid or expired session"}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"u1","username":"alice"}`))
	}))
	t.Cleanup(srv.Close)

	c := New(srv.URL, "stale", "", "")
	c.OnUnauthorized = func(context.Context) (string, error) {
		hookCalls.Add(1)
		return "fresh", nil
	}

	if _, err := c.Me(context.Background()); err != nil {
		t.Fatalf("Me after refresh: %v", err)
	}
	if hookCalls.Load() != 1 {
		t.Fatalf("hook called %d times, want 1", hookCalls.Load())
	}
	// Second request with the now-current token must not invoke the hook.
	if _, err := c.Me(context.Background()); err != nil {
		t.Fatalf("second Me: %v", err)
	}
	if hookCalls.Load() != 1 {
		t.Fatalf("hook called %d times after refresh, want still 1", hookCalls.Load())
	}
}

// A hook failure must surface as the request error, without a retry loop.
func TestOnUnauthorizedHookError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"status_code":401,"id":"api.context.session_expired.app_error","message":"Invalid or expired session"}`))
	}))
	t.Cleanup(srv.Close)

	var hookCalls atomic.Int32
	c := New(srv.URL, "stale", "", "")
	c.OnUnauthorized = func(context.Context) (string, error) {
		hookCalls.Add(1)
		return "", errors.New("refresh token rejected")
	}
	_, err := c.Me(context.Background())
	if err == nil || !strings.Contains(err.Error(), "refresh token rejected") {
		t.Fatalf("err = %v", err)
	}
	if hookCalls.Load() != 1 {
		t.Fatalf("hook called %d times, want 1 (no retry loop)", hookCalls.Load())
	}
}

// A 401 while downloading must keep the Mattermost error id: decoding after
// closing the body lost it and made IsUnauthorized false.
func TestDownload401KeepsAPIErrorIdentity(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"status_code":401,"id":"api.context.session_expired.app_error","message":"Invalid or expired session"}`))
	}))
	t.Cleanup(srv.Close)

	c := New(srv.URL, "stale", "", "")
	err := c.DownloadFile(context.Background(), "file1", io.Discard)
	if err == nil || !IsUnauthorized(err) {
		t.Fatalf("download 401 lost the API error identity: %v", err)
	}
}

// Without a hook a token-only client keeps the existing loud 401 error.
func TestOnUnauthorizedAbsent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"status_code":401,"id":"api.context.session_expired.app_error","message":"Invalid or expired session"}`))
	}))
	t.Cleanup(srv.Close)
	c := New(srv.URL, "stale", "", "")
	_, err := c.Me(context.Background())
	if err == nil || !strings.Contains(err.Error(), "access token rejected") {
		t.Fatalf("err = %v", err)
	}
}
