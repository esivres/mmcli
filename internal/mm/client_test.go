package mm

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

// Only Mattermost's own 401 is final; a proxy or SSO page may be transient
// and must not end a long-running stream.
func TestIsUnauthorized(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   bool
	}{
		{401, `{"id":"api.context.session_expired.app_error","message":"Invalid or expired session","status_code":401}`, true},
		{401, `<html>sso login</html>`, false},
		{500, `{"id":"app.error","message":"db down","status_code":500}`, false},
	}
	for _, tc := range cases {
		err := decodeAPIError(&http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))})
		if got := IsUnauthorized(err); got != tc.want {
			t.Errorf("%d %s: IsUnauthorized = %v, want %v", tc.status, tc.body, got, tc.want)
		}
	}
}

// A token-endpoint rejection is permanent, and its identity must survive the
// wrapping mmcli does around refresh errors so stream can stop instead of
// retrying a revoked refresh token forever.
func TestIsAuthRejected(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"mattermost 401", &apiError{StatusCode: 401, ID: "api.context.session_expired.app_error"}, true},
		{"oauth token rejection", &apiError{StatusCode: 400, ID: "api.oauth.get_access_token.expired_refresh_token.app_error"}, true},
		{"wrapped oauth rejection", fmt.Errorf("refresh token after 401: %w",
			&apiError{StatusCode: 401, ID: "api.oauth.invalid_client.app_error"}), true},
		{"proxy 401 page", &apiError{StatusCode: 401, Message: "sso login"}, false},
		{"other api error", &apiError{StatusCode: 400, ID: "app.error"}, false},
		{"network error", errors.New("connection reset"), false},
	}
	for _, tc := range cases {
		if got := IsAuthRejected(tc.err); got != tc.want {
			t.Errorf("%s: IsAuthRejected = %v, want %v", tc.name, got, tc.want)
		}
	}
}
