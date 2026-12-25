// Package output renders command results. Default is compact JSON (machine
// friendly, since the primary consumer is an automated agent); --pretty emits
// indented JSON.
package output

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"time"

	"github.com/esivres/mmcli/internal/mm"
)

// RenderedPost is the flattened, enriched shape we emit for posts: human time
// and resolved username/channel instead of raw epoch/IDs.
type RenderedPost struct {
	ID        string         `json:"id"`
	Time      string         `json:"time"`
	User      string         `json:"user"`
	ChannelID string         `json:"channel_id"`
	Channel   string         `json:"channel,omitempty"`
	RootID    string         `json:"root_id,omitempty"`
	Message   string         `json:"message"`
	Files     []RenderedFile `json:"files,omitempty"`
}

// RenderedFile is an attachment as emitted with a post.
type RenderedFile struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Mime string `json:"mime,omitempty"`
	Size int64  `json:"size"`
}

// RenderedReaction is a reaction as emitted for a post: human time and
// resolved username instead of raw epoch/ID.
type RenderedReaction struct {
	User   string `json:"user"`
	PostID string `json:"post_id"`
	Emoji  string `json:"emoji"`
	Time   string `json:"time"`
}

// Names maps user IDs to usernames and channel IDs to readable labels.
type Names struct {
	Users    map[string]string
	Channels map[string]string
}

// Posts flattens a PostList into chronological RenderedPosts (oldest first),
// resolving IDs via names. Mattermost's PostList.Order is not reliably
// time-sorted (notably the thread endpoint), so we sort by CreateAt explicitly.
func Posts(pl *mm.PostList, names Names) []RenderedPost {
	if pl == nil {
		return nil
	}
	posts := make([]*mm.Post, 0, len(pl.Order))
	for _, id := range pl.Order {
		if p := pl.Posts[id]; p != nil {
			posts = append(posts, p)
		}
	}
	sort.Slice(posts, func(i, j int) bool { return posts[i].CreateAt < posts[j].CreateAt })
	out := make([]RenderedPost, 0, len(posts))
	for _, p := range posts {
		out = append(out, render(p, names))
	}
	return out
}

// One renders a single post.
func One(p *mm.Post, names Names) RenderedPost {
	return render(p, names)
}

// Reactions flattens reactions in the given order, resolving user IDs via
// names.
func Reactions(reactions []mm.Reaction, names Names) []RenderedReaction {
	out := make([]RenderedReaction, 0, len(reactions))
	for _, r := range reactions {
		user := names.Users[r.UserID]
		if user == "" {
			user = r.UserID
		}
		out = append(out, RenderedReaction{
			User:   user,
			PostID: r.PostID,
			Emoji:  r.EmojiName,
			Time:   time.UnixMilli(r.CreateAt).Format(time.RFC3339),
		})
	}
	return out
}

func render(p *mm.Post, names Names) RenderedPost {
	user := names.Users[p.UserID]
	if user == "" {
		user = p.UserID
	}
	var files []RenderedFile
	for _, f := range p.Metadata.Files {
		files = append(files, RenderedFile{ID: f.ID, Name: f.Name, Mime: f.MimeType, Size: f.Size})
	}
	return RenderedPost{
		ID:        p.ID,
		Time:      time.UnixMilli(p.CreateAt).Format(time.RFC3339),
		User:      user,
		ChannelID: p.ChannelID,
		Channel:   names.Channels[p.ChannelID],
		RootID:    p.RootID,
		Message:   p.Message,
		Files:     files,
	}
}

// Emit writes v as JSON to w. When pretty is true the output is indented.
func Emit(w io.Writer, v any, pretty bool) error {
	enc := json.NewEncoder(w)
	if pretty {
		enc.SetIndent("", "  ")
	}
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return fmt.Errorf("encode output: %w", err)
	}
	return nil
}
