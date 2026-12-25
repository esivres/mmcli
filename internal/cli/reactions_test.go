package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// reactionCall records a reaction request for assertions.
type reactionCall struct {
	Method string
	Path   string
	Body   map[string]string
}

// reactionLog counts /users/me hits and records reaction requests.
type reactionLog struct {
	mu     sync.Mutex
	calls  []reactionCall
	meHits int
}

func (l *reactionLog) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = nil
	l.meHits = 0
}

func (l *reactionLog) snapshot() ([]reactionCall, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]reactionCall(nil), l.calls...), l.meHits
}

// reactionServer is a bot-token server implementing the reaction endpoints.
func reactionServer(t *testing.T) (*httptest.Server, *reactionLog) {
	t.Helper()
	log := &reactionLog{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+botToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v4/users/me":
			log.mu.Lock()
			log.meHits++
			log.mu.Unlock()
			_, _ = w.Write([]byte(`{"id":"bot1","username":"digest-bot"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v4/users/ids":
			var ids []string
			_ = json.NewDecoder(r.Body).Decode(&ids)
			known := map[string]string{"bot1": "digest-bot", "alice1": "alice"}
			type user struct {
				ID       string `json:"id"`
				Username string `json:"username"`
			}
			found := make([]user, 0, len(ids))
			for _, id := range ids {
				if name, ok := known[id]; ok {
					found = append(found, user{ID: id, Username: name})
				}
			}
			_ = json.NewEncoder(w).Encode(found)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v4/reactions":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			log.mu.Lock()
			log.calls = append(log.calls, reactionCall{Method: r.Method, Path: r.URL.Path, Body: body})
			log.mu.Unlock()
			switch body["emoji_name"] {
			case "already":
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"id":"api.reaction.unique_reaction.app_error","message":"A reaction with this emoji has already been added.","status_code":400}`))
			case "unknown":
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"id":"api.reaction.save_reaction.invalid_emoji.app_error","message":"Unable to save reaction. Invalid emoji.","status_code":400}`))
			default:
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"user_id":    body["user_id"],
					"post_id":    body["post_id"],
					"emoji_name": body["emoji_name"],
					"create_at":  1000,
				})
			}
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/reactions/"):
			log.mu.Lock()
			log.calls = append(log.calls, reactionCall{Method: r.Method, Path: r.URL.Path})
			log.mu.Unlock()
			emoji := r.URL.Path[strings.LastIndex(r.URL.Path, "/reactions/")+len("/reactions/"):]
			if emoji == "missing" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"id":"api.reaction.delete_reaction.missing_reaction.app_error","message":"Unable to find a reaction for the post.","status_code":404}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":"OK"}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/reactions"):
			log.mu.Lock()
			log.calls = append(log.calls, reactionCall{Method: r.Method, Path: r.URL.Path})
			log.mu.Unlock()
			_, _ = w.Write([]byte(`[
				{"user_id":"bot1","post_id":"` + postID + `","emoji_name":"thumbsup","create_at":2000},
				{"user_id":"alice1","post_id":"` + postID + `","emoji_name":"heart","create_at":1000}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, log
}

// Reactions resolve links and post IDs through the shared helper, resolve the
// caller's id once per command, and keep duplicate/missing errors short.
func TestReactions(t *testing.T) {
	srv, log := reactionServer(t)
	d, out, errOut := loggedIn(t, srv.URL)
	linkTarget := "https://mm.example.com/myteam/pl/" + postID
	cases := []struct {
		name        string
		target      string
		args        []string // TARGET is replaced with target
		wantCode    int
		wantOut     []string
		wantOrder   []string
		wantErr     []string
		wantCalls   []string
		wantMECalls int
	}{
		{
			name:        "add",
			target:      linkTarget,
			args:        []string{"reactions", "add", "TARGET", "thumbsup", "heart"},
			wantCode:    0,
			wantOut:     []string{`"user":"digest-bot"`, `"emoji":"thumbsup"`, `"emoji":"heart"`, `"post_id":"` + postID + `"`},
			wantOrder:   []string{`"emoji":"thumbsup"`, `"emoji":"heart"`},
			wantCalls:   []string{"POST /api/v4/reactions", "POST /api/v4/reactions"},
			wantMECalls: 1,
		},
		{
			name:        "add partial",
			target:      postID,
			args:        []string{"reactions", "add", "TARGET", "thumbsup", "already"},
			wantCode:    1,
			wantErr:     []string{"added thumbsup; failed on already:", "already exists"},
			wantCalls:   []string{"POST /api/v4/reactions", "POST /api/v4/reactions"},
			wantMECalls: 1,
		},
		{
			name:        "add dash emoji after --",
			target:      postID,
			args:        []string{"reactions", "add", "TARGET", "--", "-1"},
			wantCode:    0,
			wantOut:     []string{`"emoji":"-1"`},
			wantCalls:   []string{"POST /api/v4/reactions"},
			wantMECalls: 1,
		},
		{
			name:        "add without reference",
			args:        []string{"reactions", "add"},
			wantCode:    1,
			wantErr:     []string{"usage: mmcli reactions add <link|post_id> <emoji>..."},
			wantMECalls: 0,
		},
		{
			name:        "add channel link",
			args:        []string{"reactions", "add", "https://mm.example.com/myteam/channels/ops", "thumbsup"},
			wantCode:    1,
			wantErr:     []string{"reactions add needs a post link or post id"},
			wantMECalls: 0,
		},
		{
			name:        "add duplicate",
			target:      postID,
			args:        []string{"reactions", "add", "TARGET", "already"},
			wantCode:    1,
			wantErr:     []string{"already exists"},
			wantCalls:   []string{"POST /api/v4/reactions"},
			wantMECalls: 1,
		},
		{
			name:     "remove",
			target:   postID,
			args:     []string{"reactions", "remove", "TARGET", "thumbsup", "heart"},
			wantCode: 0,
			wantOut:  []string{`"status":"ok"`, `"removed":["thumbsup","heart"]`, `"post_id":"` + postID + `"`},
			wantCalls: []string{
				"DELETE /api/v4/users/bot1/posts/" + postID + "/reactions/thumbsup",
				"DELETE /api/v4/users/bot1/posts/" + postID + "/reactions/heart",
			},
			wantMECalls: 1,
		},
		{
			name:     "remove partial",
			target:   postID,
			args:     []string{"reactions", "remove", "TARGET", "thumbsup", "missing"},
			wantCode: 1,
			wantErr:  []string{"removed thumbsup; failed on missing:", "not found"},
			wantCalls: []string{
				"DELETE /api/v4/users/bot1/posts/" + postID + "/reactions/thumbsup",
				"DELETE /api/v4/users/bot1/posts/" + postID + "/reactions/missing",
			},
			wantMECalls: 1,
		},
		{
			name:        "remove without reference",
			args:        []string{"reactions", "remove"},
			wantCode:    1,
			wantErr:     []string{"usage: mmcli reactions remove <link|post_id> <emoji>..."},
			wantMECalls: 0,
		},
		{
			name:        "remove missing",
			target:      postID,
			args:        []string{"reactions", "remove", "TARGET", "missing"},
			wantCode:    1,
			wantErr:     []string{"not found"},
			wantCalls:   []string{"DELETE /api/v4/users/bot1/posts/" + postID + "/reactions/missing"},
			wantMECalls: 1,
		},
		{
			name:        "list without reference",
			args:        []string{"reactions", "list"},
			wantCode:    1,
			wantErr:     []string{"usage: mmcli reactions list <link|post_id>"},
			wantMECalls: 0,
		},
		{
			name:     "list",
			target:   postID,
			args:     []string{"reactions", "list", "TARGET"},
			wantCode: 0,
			wantOut: []string{
				`"user":"alice"`, `"emoji":"heart"`, `"user":"digest-bot"`, `"emoji":"thumbsup"`,
				`"post_id":"` + postID + `"`,
			},
			wantOrder:   []string{`"emoji":"heart"`, `"emoji":"thumbsup"`},
			wantCalls:   []string{"GET /api/v4/posts/" + postID + "/reactions"},
			wantMECalls: 0,
		},
		{
			name:        "unknown emoji",
			target:      postID,
			args:        []string{"reactions", "add", "TARGET", "unknown"},
			wantCode:    1,
			wantErr:     []string{"Unable to save reaction. Invalid emoji."},
			wantCalls:   []string{"POST /api/v4/reactions"},
			wantMECalls: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			log.reset()
			out.Reset()
			errOut.Reset()
			args := make([]string, len(tc.args))
			for i, a := range tc.args {
				args[i] = strings.ReplaceAll(a, "TARGET", tc.target)
			}
			if code := run(d, args); code != tc.wantCode {
				t.Fatalf("exit %d, want %d: %s", code, tc.wantCode, errOut)
			}
			gotOut := out.String()
			if tc.wantCode != 0 && gotOut != "" {
				t.Errorf("stdout must stay empty on error, got %q", gotOut)
			}
			for _, want := range tc.wantOut {
				if !strings.Contains(gotOut, want) {
					t.Errorf("output %q missing %q", gotOut, want)
				}
			}
			for i := 0; i+1 < len(tc.wantOrder); i++ {
				if strings.Index(gotOut, tc.wantOrder[i]) >= strings.Index(gotOut, tc.wantOrder[i+1]) {
					t.Errorf("output %q: %q must precede %q", gotOut, tc.wantOrder[i], tc.wantOrder[i+1])
				}
			}
			gotErr := errOut.String()
			for _, want := range tc.wantErr {
				if !strings.Contains(gotErr, want) {
					t.Errorf("stderr %q missing %q", gotErr, want)
				}
			}
			if len(tc.wantErr) > 0 {
				trimmed := strings.TrimSpace(gotErr)
				if strings.Contains(trimmed, "\n") {
					t.Errorf("error must be one line: %q", trimmed)
				}
				if strings.Contains(trimmed, "{") {
					t.Errorf("error must not dump raw JSON: %q", trimmed)
				}
			} else if gotErr != "" {
				t.Errorf("unexpected stderr: %q", gotErr)
			}
			calls, meHits := log.snapshot()
			if meHits != tc.wantMECalls {
				t.Errorf("/users/me called %d times, want %d", meHits, tc.wantMECalls)
			}
			gotCalls := make([]string, 0, len(calls))
			for _, c := range calls {
				gotCalls = append(gotCalls, c.Method+" "+c.Path)
				if c.Method == http.MethodPost {
					if len(c.Body) != 3 || c.Body["user_id"] != "bot1" ||
						c.Body["post_id"] != postID || c.Body["emoji_name"] == "" {
						t.Errorf("reaction body %v, want user_id=bot1, post_id=%s and emoji_name", c.Body, postID)
					}
				}
			}
			if strings.Join(gotCalls, ", ") != strings.Join(tc.wantCalls, ", ") {
				t.Errorf("calls %v, want %v", gotCalls, tc.wantCalls)
			}
		})
	}
}
