package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/esivres/mmcli/internal/mm"
	"github.com/esivres/mmcli/internal/output"
)

// Tunables overridden by tests.
var (
	reconnectMin = time.Second
	reconnectMax = 30 * time.Second
	flushEvery   = 100 * time.Millisecond
	// The server pings every 60s; our own ping detects a half-open connection
	// (sleep, NAT timeout) that would otherwise look alive and silent.
	pingEvery   = 30 * time.Second
	pingTimeout = 10 * time.Second
	restTimeout = 30 * time.Second
	// A failed channel/user lookup is retried after this, not per event.
	lookupRetry = 5 * time.Minute
	// After a resume that replays nothing the server stays silent; this long
	// without a hello means the resume held.
	resumeGrace = 2 * time.Second
	// A typing notification keeps its author counted as typing for this long;
	// --debounce holds a post until the author has been quiet this long.
	typingIdle = 3 * time.Second
)

const (
	// seenTTL keeps delivered keys long enough to drop late duplicates and
	// replays after a resumed connection.
	seenTTL = 10 * time.Minute
	// emittedTTL lets edits and deletes of an emitted post pass filters their
	// events carry no data for (channel, mentions).
	emittedTTL = 24 * time.Hour
)

// streamEvent is one JSONL line. Post events carry the rendered post; status
// events (connected, disconnected, gap, failed) carry context and detail.
type streamEvent struct {
	Event    string   `json:"event"`
	Contexts []string `json:"contexts,omitempty"`
	Mentions []string `json:"mentions,omitempty"`
	*output.RenderedPost
	ChannelType string `json:"channel_type,omitempty"`
	Context     string `json:"context,omitempty"`
	Detail      string `json:"detail,omitempty"`
}

// typingEvent is one JSONL line for a user typing in a channel or thread.
type typingEvent struct {
	Event       string   `json:"event"`
	Contexts    []string `json:"contexts,omitempty"`
	User        string   `json:"user,omitempty"`
	UserID      string   `json:"user_id"`
	Channel     string   `json:"channel,omitempty"`
	ChannelType string   `json:"channel_type,omitempty"`
	ChannelID   string   `json:"channel_id"`
	RootID      string   `json:"root_id"`
}

// sighting is one context's copy of a post or typing event, or a status line
// when status is set.
type sighting struct {
	context   string
	key       string
	postKey   string // server|post id, shared by a post's posted/edited/deleted
	server    string
	userID    string
	channelID string
	rootID    string
	matched   bool
	mentioned bool
	event     streamEvent
	typing    *typingEvent // set for a websocket typing event
	status    bool
	// fatal ends the source; neverConnected makes it end the whole stream.
	fatal          error
	neverConnected bool
}

// streamOpts are the mergeStream knobs set by cmdStream flags.
type streamOpts struct {
	window       time.Duration
	filtering    bool
	typing       bool
	debounce     time.Duration
	labelContext string
}

type streamFilter struct {
	mention  bool
	dm       bool
	channels []string
}

func (f streamFilter) active() bool { return f.mention || f.dm || len(f.channels) > 0 }

// matches reports whether an event passes; filters are OR-ed, none means all.
func (f streamFilter) matches(mentioned bool, channelType, channelName string) bool {
	if !f.active() {
		return true
	}
	return (f.mention && mentioned) || (f.dm && channelType == "D") || slices.Contains(f.channels, channelName)
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

// cmdStream prints live post events from one or more contexts as JSONL,
// merging copies of the same event seen by several contexts.
func cmdStream(d deps, args []string) error {
	fs := flag.NewFlagSet("stream", flag.ContinueOnError)
	fs.SetOutput(d.stderr)
	var contexts, channels multiFlag
	fs.Var(&contexts, "context", "context to stream from (repeatable; default: current)")
	fs.Var(&channels, "channel", "only this channel (URL name, repeatable)")
	mention := fs.Bool("mention", false, "only posts mentioning a streamed context's user")
	dm := fs.Bool("dm", false, "only direct messages")
	window := fs.Duration("merge-window", 1500*time.Millisecond, "how long to wait for copies of an event from other contexts")
	typing := fs.Bool("typing", false, "print typing events")
	debounce := fs.Duration("debounce", 0, "hold a post while its author keeps typing, at most this long")
	labelContext := fs.String("label-context", "", "context whose labels to use for a merged line")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if len(contexts) == 0 {
		contexts = multiFlag{""}
	}
	filter := streamFilter{mention: *mention, dm: *dm, channels: channels}

	ctx := d.ctx
	if ctx == nil {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var order []string
	var sources []*streamSource
	for _, name := range contexts {
		client, ctxName, cc, err := d.buildClient(name)
		if err != nil {
			return err
		}
		if slices.Contains(order, ctxName) {
			return fmt.Errorf("context %q given twice", ctxName)
		}
		order = append(order, ctxName)
		sources = append(sources, &streamSource{name: ctxName, server: cc.URL, client: client, filter: filter,
			typing: *typing, debounce: *debounce > 0,
			channels: map[string]cachedChannel{}, users: map[string]cachedUser{}})
	}
	if *labelContext != "" && !slices.Contains(order, *labelContext) {
		return fmt.Errorf("label context %q not among --context", *labelContext)
	}
	sightings := make(chan sighting)
	var wg sync.WaitGroup
	for _, src := range sources {
		wg.Add(1)
		go func() {
			defer wg.Done()
			src.run(ctx, sightings)
		}()
	}
	err := mergeStream(ctx, d, order, streamOpts{
		window: *window, filtering: filter.active(), typing: *typing,
		debounce: *debounce, labelContext: *labelContext,
	}, sightings, len(sources))
	cancel()
	wg.Wait()
	return err
}

// typingThreadKey identifies a typing author in a channel or thread.
func typingThreadKey(server, userID, channelID, rootID string) string {
	return server + "|" + userID + "|" + channelID + "|" + rootID
}

// mergeStream holds every line for window, collecting the contexts that saw a
// post or typing event, then emits in arrival order. Status lines share the
// queue so they never overtake posts received before them, except with
// --debounce: then a held post must not delay them, so they are emitted at
// once. It is the only stdout writer.
func mergeStream(ctx context.Context, d deps, order []string, opts streamOpts, sightings <-chan sighting, alive int) error {
	type pending struct {
		first     time.Time
		key       string
		event     string
		typing    bool
		server    string
		userID    string
		channelID string
		rootID    string
		status    *streamEvent
		copies    map[string]sighting
	}
	var lastCleanup time.Time
	var queue []*pending
	waiting := map[string]*pending{}
	seen := map[string]time.Time{}
	emitted := map[string]time.Time{}
	lastTyping := map[string]time.Time{}
	tick := time.NewTicker(flushEvery)
	defer tick.Stop()

	// postMatched reports whether a post will be emitted at all; a filtered
	// out post must not hold later lines behind it.
	postMatched := func(p *pending) bool {
		for _, s := range p.copies {
			if s.matched {
				return true
			}
		}
		return false
	}

	// holdPost reports whether a posted line must stay in the queue: its
	// author is still typing in the channel or thread, and the debounce cap
	// has not elapsed since the post arrived.
	holdPost := func(p *pending, now time.Time) bool {
		if opts.debounce <= 0 || p.event != "posted" || now.Sub(p.first) >= opts.debounce {
			return false
		}
		if t, ok := lastTyping[typingThreadKey(p.server, p.userID, p.channelID, p.rootID)]; ok && now.Sub(t) <= typingIdle {
			return true
		}
		if p.rootID != "" {
			// Typing with an empty parent_id is channel-level and matches any
			// post of the author in that channel.
			if t, ok := lastTyping[typingThreadKey(p.server, p.userID, p.channelID, "")]; ok && now.Sub(t) <= typingIdle {
				return true
			}
		}
		return false
	}

	// labelBase picks the copy whose labels a merged line uses: the
	// --label-context context if it saw the event, else the first in order.
	labelBase := func(p *pending) *sighting {
		var base *sighting
		for _, name := range order {
			s, ok := p.copies[name]
			if !ok {
				continue
			}
			if base == nil || name == opts.labelContext {
				copy := s
				base = &copy
			}
		}
		return base
	}

	emitPost := func(p *pending, now time.Time) error {
		base := labelBase(p)
		var out streamEvent
		var postKey string
		if base != nil {
			out = base.event // labels come from this copy
			postKey = base.postKey
		}
		matched := false
		for _, name := range order {
			s, ok := p.copies[name]
			if !ok {
				continue
			}
			out.Contexts = append(out.Contexts, name)
			if s.mentioned {
				out.Mentions = append(out.Mentions, name)
			}
			matched = matched || s.matched
		}
		if _, ok := emitted[postKey]; ok && out.Event != "posted" {
			matched = true
		}
		if !matched {
			return nil
		}
		if opts.filtering {
			emitted[postKey] = now
		}
		return output.Emit(d.stdout, out, false)
	}

	emitTyping := func(p *pending) error {
		base := labelBase(p)
		if base == nil {
			return nil
		}
		out := *base.typing
		matched := false
		for _, name := range order {
			s, ok := p.copies[name]
			if !ok {
				continue
			}
			out.Contexts = append(out.Contexts, name)
			matched = matched || s.matched
		}
		if !matched {
			return nil
		}
		return output.Emit(d.stdout, out, false)
	}

	flush := func(now time.Time, all bool) error {
		for len(queue) > 0 {
			p := queue[0]
			if !all && now.Sub(p.first) < opts.window {
				break
			}
			if !all && !p.typing && p.status == nil && postMatched(p) && holdPost(p, now) {
				break
			}
			queue = queue[1:]
			if p.status != nil {
				if err := output.Emit(d.stdout, *p.status, false); err != nil {
					return err
				}
				continue
			}
			delete(waiting, p.key)
			if p.typing {
				if err := emitTyping(p); err != nil {
					return err
				}
				continue
			}
			seen[p.key] = now
			if err := emitPost(p, now); err != nil {
				return err
			}
		}
		if now.Sub(lastCleanup) < time.Minute {
			return nil
		}
		lastCleanup = now
		for key, at := range seen {
			if now.Sub(at) > seenTTL {
				delete(seen, key)
			}
		}
		for key, at := range emitted {
			if now.Sub(at) > emittedTTL {
				delete(emitted, key)
			}
		}
		for key, at := range lastTyping {
			if now.Sub(at) > typingIdle {
				delete(lastTyping, key)
			}
		}
		return nil
	}

	emitStatus := func(now time.Time, ev streamEvent) error {
		if opts.debounce > 0 {
			return output.Emit(d.stdout, ev, false)
		}
		queue = append(queue, &pending{first: now, status: &ev})
		return nil
	}

	for {
		select {
		case <-ctx.Done():
			return flush(time.Now(), true)
		case s := <-sightings:
			now := time.Now()
			if s.fatal != nil {
				if s.neverConnected {
					_ = flush(now, true)
					return fmt.Errorf("context %q: %w", s.context, s.fatal)
				}
				if err := emitStatus(now, streamEvent{Event: "failed", Context: s.context, Detail: s.fatal.Error()}); err != nil {
					return err
				}
				if alive--; alive == 0 {
					if err := flush(now, true); err != nil {
						return err
					}
					return fmt.Errorf("all contexts failed; last: %q: %w", s.context, s.fatal)
				}
				continue
			}
			if s.status {
				if err := emitStatus(now, s.event); err != nil {
					return err
				}
				continue
			}
			if s.typing != nil {
				if opts.debounce > 0 {
					lastTyping[typingThreadKey(s.server, s.userID, s.channelID, s.rootID)] = now
				}
				if !opts.typing {
					continue
				}
			} else if _, done := seen[s.key]; done {
				continue
			}
			p := waiting[s.key]
			if p == nil {
				p = &pending{first: now, key: s.key, event: s.event.Event, typing: s.typing != nil,
					server: s.server, userID: s.userID, channelID: s.channelID, rootID: s.rootID,
					copies: map[string]sighting{}}
				waiting[s.key] = p
				queue = append(queue, p)
			}
			p.copies[s.context] = s
		case now := <-tick.C:
			if err := flush(now, false); err != nil {
				return err
			}
		}
	}
}

type cachedChannel struct {
	ch *mm.Channel // nil: lookup failed, retried after lookupRetry
	at time.Time
}

type cachedUser struct {
	name string // "": lookup failed, retried after lookupRetry
	at   time.Time
}

// streamSource keeps one context's websocket alive and turns its events into
// sightings. Its caches are touched only by its own goroutine.
type streamSource struct {
	name     string
	server   string
	client   *mm.Client
	filter   streamFilter
	typing   bool // print typing events; needs labels and filters
	debounce bool // collect typing for post debounce; no rendering needed
	meID     string
	channels map[string]cachedChannel
	users    map[string]cachedUser
}

func (s *streamSource) run(ctx context.Context, sightings chan<- sighting) {
	var connID string
	var nextSeq int64
	delay := reconnectMin
	for attempt := 0; ctx.Err() == nil; attempt++ {
		err := s.session(ctx, &connID, &nextSeq, sightings, func() { delay = reconnectMin })
		if ctx.Err() != nil {
			return
		}
		// A rejected token/login or a rejected OAuth refresh token is final;
		// retrying a revoked refresh token would print "disconnected" forever.
		if mm.IsAuthRejected(err) {
			select {
			case sightings <- sighting{context: s.name, fatal: err, neverConnected: attempt == 0}:
			case <-ctx.Done():
			}
			return
		}
		s.status(ctx, sightings, "disconnected", err.Error())
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return
		}
		delay = min(delay*2, reconnectMax)
	}
}

func (s *streamSource) status(ctx context.Context, sightings chan<- sighting, event, detail string) {
	select {
	case sightings <- sighting{status: true, event: streamEvent{Event: event, Context: s.name, Detail: detail}}:
	case <-ctx.Done():
	}
}

// session runs one websocket connection until it fails.
func (s *streamSource) session(ctx context.Context, connID *string, nextSeq *int64, sightings chan<- sighting, connected func()) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// A REST call first lets password contexts re-login and refresh the token.
	rctx, rcancel := context.WithTimeout(ctx, restTimeout)
	me, err := s.client.Me(rctx)
	rcancel()
	if err != nil {
		return err
	}
	s.meID = me.ID
	resuming := *connID != ""
	dctx, dcancel := context.WithTimeout(ctx, restTimeout)
	conn, err := s.client.DialWS(dctx, *connID, *nextSeq)
	dcancel()
	if err != nil {
		return err
	}

	// Pongs are handled only while reading; the buffer lets reading outlast
	// REST lookups. The reader closes events after an error, so everything
	// already read is processed before the session ends.
	events := make(chan *mm.WSEvent, 4096)
	var readErr error
	readDone := make(chan struct{})
	pingErr := make(chan error, 1)
	var workers sync.WaitGroup
	defer func() { cancel(); conn.CloseNow(); workers.Wait() }()
	workers.Add(2)
	go func() {
		defer workers.Done()
		defer close(readDone)
		defer close(events)
		for {
			ev, err := conn.Next(ctx)
			if err != nil {
				readErr = err
				return
			}
			select {
			case events <- ev:
			case <-ctx.Done():
				readErr = ctx.Err()
				return
			}
		}
	}()
	go func() {
		defer workers.Done()
		t := time.NewTicker(pingEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-readDone:
				return // the read error is the real cause
			case <-t.C:
				pctx, pcancel := context.WithTimeout(ctx, pingTimeout)
				err := conn.Ping(pctx)
				pcancel()
				if err != nil && ctx.Err() == nil {
					select {
					case <-readDone:
						return // the socket was already closed; keep the read error
					default:
					}
					pingErr <- fmt.Errorf("no pong from server: %w", err)
					conn.CloseNow() // ends the reader, which drains into events
					return
				}
			}
		}
	}()

	isConnected := false
	markConnected := func() {
		if !isConnected {
			isConnected = true
			connected()
			s.status(ctx, sightings, "connected", "")
		}
	}
	// A resumed connection gets no hello and, with nothing missed, no events.
	var grace <-chan time.Time
	if resuming {
		grace = time.After(resumeGrace)
	}
	for {
		var ev *mm.WSEvent
		select {
		case <-grace:
			markConnected()
			continue
		case e, ok := <-events:
			if !ok {
				select {
				case err := <-pingErr:
					return err
				default:
					return readErr
				}
			}
			ev = e
		}
		if ev.Event == "hello" {
			var id string
			_ = json.Unmarshal(ev.Data["connection_id"], &id)
			if resuming && id != *connID {
				s.status(ctx, sightings, "gap", "server could not resume the connection; events while disconnected are lost")
				*nextSeq = 0
			}
			*connID = id
		}
		markConnected()
		switch {
		case ev.Seq < *nextSeq:
			continue // replayed twice
		case ev.Seq > *nextSeq:
			s.status(ctx, sightings, "gap", fmt.Sprintf("missed events: %d", ev.Seq-*nextSeq))
		}
		*nextSeq = ev.Seq + 1

		if sg, ok := s.sighting(ctx, ev); ok {
			select {
			case sightings <- sg:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}

// sighting converts a post or typing event; other events are ignored.
func (s *streamSource) sighting(ctx context.Context, ev *mm.WSEvent) (sighting, bool) {
	switch ev.Event {
	case "typing":
		if !s.typing && !s.debounce {
			return sighting{}, false
		}
		return s.typingSighting(ctx, ev)
	case "posted", "post_edited", "post_deleted":
	default:
		return sighting{}, false
	}
	var raw string
	var p mm.Post
	if json.Unmarshal(ev.Data["post"], &raw) != nil || json.Unmarshal([]byte(raw), &p) != nil {
		return sighting{}, false
	}
	// Only posted carries mentions; edits and deletes pass via emitted posts.
	var mentionsRaw string
	_ = json.Unmarshal(ev.Data["mentions"], &mentionsRaw)
	var mentions []string
	_ = json.Unmarshal([]byte(mentionsRaw), &mentions)
	mentioned := slices.Contains(mentions, s.meID)

	// posted carries fresh channel data (renames included); edits and deletes
	// rely on the cache, so refresh it before labeling.
	var channelType, channelName string
	_ = json.Unmarshal(ev.Data["channel_type"], &channelType)
	_ = json.Unmarshal(ev.Data["channel_name"], &channelName)
	ch := s.channel(ctx, p.ChannelID)
	if ch != nil && channelType != "" && (ch.Type != channelType || ch.Name != channelName) {
		fresh := *ch
		fresh.Type, fresh.Name = channelType, channelName
		s.channels[p.ChannelID] = cachedChannel{ch: &fresh, at: time.Now()}
		ch = &fresh
	}
	if ch != nil && channelType == "" {
		channelType, channelName = ch.Type, ch.Name
	}
	names := s.names(ctx, &p, ch)
	rendered := output.One(&p, names)
	return sighting{
		context:   s.name,
		key:       fmt.Sprintf("%s|%s|%s|%d", s.server, ev.Event, p.ID, p.UpdateAt),
		postKey:   s.server + "|" + p.ID,
		server:    s.server,
		userID:    p.UserID,
		channelID: p.ChannelID,
		rootID:    p.RootID,
		matched:   s.filter.matches(mentioned, channelType, channelName),
		mentioned: mentioned,
		event:     streamEvent{Event: ev.Event, RenderedPost: &rendered, ChannelType: channelType},
	}, true
}

// typingSighting converts a "typing" event; the caller's own typing is
// ignored. Labels and channel filters need REST lookups, so they are resolved
// only when --typing prints the event; --debounce alone needs the raw IDs.
func (s *streamSource) typingSighting(ctx context.Context, ev *mm.WSEvent) (sighting, bool) {
	var userID, channelID, parentID string
	if json.Unmarshal(ev.Data["user_id"], &userID) != nil || json.Unmarshal(ev.Data["channel_id"], &channelID) != nil {
		return sighting{}, false
	}
	_ = json.Unmarshal(ev.Data["parent_id"], &parentID)
	if userID == "" || channelID == "" || userID == s.meID {
		return sighting{}, false
	}
	te := typingEvent{
		Event:     "typing",
		UserID:    userID,
		ChannelID: channelID,
		RootID:    parentID,
	}
	sg := sighting{
		context:   s.name,
		key:       fmt.Sprintf("%s|typing|%s|%s|%s", s.server, userID, channelID, parentID),
		server:    s.server,
		userID:    userID,
		channelID: channelID,
		rootID:    parentID,
		typing:    &te,
	}
	if !s.typing {
		return sg, true
	}
	var channelType, channelName string
	ch := s.channel(ctx, channelID)
	if ch != nil {
		channelType, channelName = ch.Type, ch.Name
	}
	names := s.names(ctx, &mm.Post{UserID: userID, ChannelID: channelID}, ch)
	user := names.Users[userID]
	if user == "" {
		user = userID
	}
	sg.matched = s.filter.matches(false, channelType, channelName)
	sg.typing = &typingEvent{
		Event:       "typing",
		User:        user,
		UserID:      userID,
		Channel:     names.Channels[channelID],
		ChannelType: channelType,
		ChannelID:   channelID,
		RootID:      parentID,
	}
	return sg, true
}

// channel returns the cached channel, fetching it at most once per lookupRetry.
func (s *streamSource) channel(ctx context.Context, id string) *mm.Channel {
	if c, ok := s.channels[id]; ok && (c.ch != nil || time.Since(c.at) < lookupRetry) {
		return c.ch
	}
	rctx, cancel := context.WithTimeout(ctx, restTimeout)
	defer cancel()
	ch, err := s.client.GetChannel(rctx, id)
	if err != nil {
		ch = nil
	}
	s.channels[id] = cachedChannel{ch: ch, at: time.Now()}
	return ch
}

// names resolves the author and the channel label of p from the caches.
func (s *streamSource) names(ctx context.Context, p *mm.Post, ch *mm.Channel) output.Names {
	ids := []string{p.UserID}
	if ch != nil && ch.Type == "D" {
		ids = append(ids, strings.Split(ch.Name, "__")...)
	}
	var missing []string
	for _, id := range ids {
		if u, ok := s.users[id]; !ok || (u.name == "" && time.Since(u.at) >= lookupRetry) {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		rctx, cancel := context.WithTimeout(ctx, restTimeout)
		users, err := s.client.UsersByIDs(rctx, missing)
		cancel()
		now := time.Now()
		for _, id := range missing {
			s.users[id] = cachedUser{at: now}
		}
		if err == nil {
			for _, u := range users {
				s.users[u.ID] = cachedUser{name: u.Username, at: now}
			}
		}
	}

	names := output.Names{Users: map[string]string{}, Channels: map[string]string{}}
	for _, id := range ids {
		if n := s.users[id].name; n != "" {
			names.Users[id] = n
		}
	}
	if ch != nil {
		var label string
		switch ch.Type {
		case "D":
			label = directLabel(ch.Name, s.meID, names.Users)
		case "G":
			label = ch.DisplayName
		default:
			label = ch.Name
		}
		if label != "" {
			names.Channels[p.ChannelID] = label
		}
	}
	return names
}
