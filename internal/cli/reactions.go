package cli

import (
	"context"
	"flag"
	"fmt"
	"sort"
	"strings"

	"github.com/esivres/mmcli/internal/link"
	"github.com/esivres/mmcli/internal/mm"
	"github.com/esivres/mmcli/internal/output"
)

const (
	reactionsAddUsage    = "mmcli reactions add <link|post_id> <emoji>..."
	reactionsRemoveUsage = "mmcli reactions remove <link|post_id> <emoji>..."
	reactionsListUsage   = "mmcli reactions list <link|post_id>"
)

// cmdReactions handles `reactions add|remove|list`.
func cmdReactions(d deps, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: mmcli reactions add|remove|list <link|post_id> ...")
	}
	switch args[0] {
	case "add":
		return cmdReactionsAdd(d, args[1:])
	case "remove":
		return cmdReactionsRemove(d, args[1:])
	case "list":
		return cmdReactionsList(d, args[1:])
	default:
		return fmt.Errorf("unknown reactions subcommand %q", args[0])
	}
}

// cmdReactionsAdd adds the caller's reactions to a post and prints them.
func cmdReactionsAdd(d deps, args []string) error {
	ref, emojis, c, err := parseReactionFlags(d, "reactions add", reactionsAddUsage, args)
	if err != nil {
		return err
	}
	if len(emojis) == 0 {
		return fmt.Errorf("usage: %s", reactionsAddUsage)
	}
	client, _, _, err := d.buildClient(c.context)
	if err != nil {
		return err
	}
	ctx, cancel := newCtx()
	defer cancel()

	added := make([]mm.Reaction, 0, len(emojis))
	applied := make([]string, 0, len(emojis))
	for _, emoji := range emojis {
		r, err := client.AddReaction(ctx, ref.PostID, emoji)
		if err != nil {
			if len(applied) > 0 {
				return fmt.Errorf("added %s; failed on %s: %w", strings.Join(applied, " "), emoji, err)
			}
			return err
		}
		added = append(added, *r)
		applied = append(applied, emoji)
	}
	return output.Emit(d.stdout, output.Reactions(added, reactionNames(ctx, client, added)), c.pretty)
}

// cmdReactionsRemove removes the caller's reactions from a post.
func cmdReactionsRemove(d deps, args []string) error {
	ref, emojis, c, err := parseReactionFlags(d, "reactions remove", reactionsRemoveUsage, args)
	if err != nil {
		return err
	}
	if len(emojis) == 0 {
		return fmt.Errorf("usage: %s", reactionsRemoveUsage)
	}
	client, _, _, err := d.buildClient(c.context)
	if err != nil {
		return err
	}
	ctx, cancel := newCtx()
	defer cancel()

	removed := make([]string, 0, len(emojis))
	for _, emoji := range emojis {
		if err := client.RemoveReaction(ctx, ref.PostID, emoji); err != nil {
			if len(removed) > 0 {
				return fmt.Errorf("removed %s; failed on %s: %w", strings.Join(removed, " "), emoji, err)
			}
			return err
		}
		removed = append(removed, emoji)
	}
	return output.Emit(d.stdout, map[string]any{
		"status":  "ok",
		"post_id": ref.PostID,
		"removed": removed,
	}, c.pretty)
}

// cmdReactionsList lists a post's reactions, oldest first.
func cmdReactionsList(d deps, args []string) error {
	ref, extra, c, err := parseReactionFlags(d, "reactions list", reactionsListUsage, args)
	if err != nil {
		return err
	}
	if len(extra) > 0 {
		return fmt.Errorf("usage: %s", reactionsListUsage)
	}
	client, _, _, err := d.buildClient(c.context)
	if err != nil {
		return err
	}
	ctx, cancel := newCtx()
	defer cancel()

	reactions, err := client.ListReactions(ctx, ref.PostID)
	if err != nil {
		return err
	}
	sort.Slice(reactions, func(i, j int) bool {
		if reactions[i].CreateAt != reactions[j].CreateAt {
			return reactions[i].CreateAt < reactions[j].CreateAt
		}
		if reactions[i].EmojiName != reactions[j].EmojiName {
			return reactions[i].EmojiName < reactions[j].EmojiName
		}
		return reactions[i].UserID < reactions[j].UserID
	})
	return output.Emit(d.stdout, output.Reactions(reactions, reactionNames(ctx, client, reactions)), c.pretty)
}

// parseReactionFlags parses common flags and the post reference shared by the
// reactions commands; it returns the positional args after the reference.
func parseReactionFlags(d deps, name, usage string, args []string) (link.Ref, []string, common, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(d.stderr)
	var c common
	addCommon(fs, &c)
	if err := parseFlags(fs, args); err != nil {
		return link.Ref{}, nil, common{}, err
	}
	if fs.NArg() < 1 {
		return link.Ref{}, nil, common{}, fmt.Errorf("usage: %s", usage)
	}
	ref, err := link.Parse(fs.Arg(0))
	if err != nil {
		return link.Ref{}, nil, common{}, err
	}
	if ref.PostID == "" {
		return link.Ref{}, nil, common{}, fmt.Errorf("%s needs a post link or post id", name)
	}
	return ref, fs.Args()[1:], c, nil
}

// reactionNames resolves reaction authors. It is best-effort: on errors the
// renderer falls back to raw user IDs.
func reactionNames(ctx context.Context, client *mm.Client, reactions []mm.Reaction) output.Names {
	names := output.Names{Users: map[string]string{}}
	seen := map[string]bool{}
	ids := make([]string, 0, len(reactions))
	for _, r := range reactions {
		if !seen[r.UserID] {
			seen[r.UserID] = true
			ids = append(ids, r.UserID)
		}
	}
	if users, err := client.UsersByIDs(ctx, ids); err == nil {
		for _, u := range users {
			names.Users[u.ID] = u.Username
		}
	}
	return names
}
