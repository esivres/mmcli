package mm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// ExchangeDesktopToken consumes the one-time server_token from the desktop
// SSO redirect and returns the user plus the new session token.
//
// This mirrors what the Mattermost desktop app does after SSO: the server
// redirects to /login/desktop with a short-lived server_token, and
// POST /api/v4/users/login/desktop_token trades it for a regular session. The
// session arrives as the MMAUTHTOKEN cookie, not in the response body.
func ExchangeDesktopToken(ctx context.Context, baseURL, serverToken string) (*User, string, error) {
	body, _ := json.Marshal(map[string]string{"token": serverToken})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(baseURL, "/")+"/api/v4/users/login/desktop_token", bytes.NewReader(body))
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("desktop login request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", decodeAPIError(resp)
	}
	var user User
	if err := json.NewDecoder(resp.Body).Decode(&user); err != nil {
		return nil, "", fmt.Errorf("decode desktop login response: %w", err)
	}
	var session string
	for _, c := range resp.Cookies() {
		if c.Name == "MMAUTHTOKEN" {
			session = c.Value
			break
		}
	}
	if session == "" {
		return nil, "", fmt.Errorf("desktop login succeeded but no MMAUTHTOKEN cookie was returned")
	}
	return &user, session, nil
}
