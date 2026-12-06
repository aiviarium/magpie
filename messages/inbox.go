package messages

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/data"
)

// SignalAccessKey is the store's signal of a change to grants, owners,
// parents or group memberships.
const SignalAccessKey = "access"

// InboxConversation is a conversation with the caller's read state and
// level, shaped like the summary Conversations.conversations returns.
type InboxConversation struct {
	Conversation
	Seen  Seen
	Level api.Level
}

// InboxEvent is one event of Messages.inbox: exactly one field is set.
type InboxEvent struct {
	Snapshot []InboxConversation
	Changed  *InboxConversation
	Removed  *[16]byte
}

// Inbox streams the caller's conversations (their DMs and groups, plus
// channels in spaces they can view) as a first snapshot, followed by summary
// changes and removals until ctx ends or send fails.
//
// A single shared reader on *Messages reads changes and fans each out once
// per affected caller, without polling per caller.
func (m *Messages) Inbox(ctx context.Context, viewer string, viewable func(context.Context) ([][16]byte, error),
	spaceLevel func(context.Context, [16]byte) (api.Level, error), send func(InboxEvent) error) error {
	sub, err := m.inbox.subscribe(ctx, m, viewer)
	if err != nil {
		return err
	}
	defer m.inbox.unsubscribe(sub)

	known := map[[16]byte]InboxConversation{}
	subSpaceLevels := map[[16]byte]api.Level{}
	if err := m.sendInboxSnapshot(ctx, sub, viewer, viewable, spaceLevel, known, subSpaceLevels, send); err != nil {
		return err
	}

	for {
		if err := m.inboxStep(ctx, sub, viewer, viewable, spaceLevel, known, subSpaceLevels, send); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-sub.notify:
		}
	}
}

func (m *Messages) sendInboxSnapshot(ctx context.Context, sub *inboxSub, viewer string,
	viewable func(context.Context) ([][16]byte, error), spaceLevel func(context.Context, [16]byte) (api.Level, error),
	known map[[16]byte]InboxConversation, subSpaceLevels map[[16]byte]api.Level, send func(InboxEvent) error) error {
	sp, err := viewable(ctx)
	if err != nil {
		return err
	}
	allSpaces, err := m.ChannelSpaces(ctx)
	if err != nil {
		return err
	}
	list, err := m.List(ctx, Filter{Spaces: sp, Member: viewer, Archived: true})
	if err != nil {
		return err
	}
	idl := make([][16]byte, len(list))
	for n, c := range list {
		idl[n] = c.ID
	}
	seen, err := m.Seen(ctx, viewer, idl)
	if err != nil {
		return err
	}
	spaceBools := make(map[[16]byte]bool, len(allSpaces)+len(sp))
	for _, s := range allSpaces {
		spaceBools[s] = false
	}
	for _, s := range sp {
		l, err := spaceLevel(ctx, s)
		if err != nil {
			return err
		}
		subSpaceLevels[s] = l
		spaceBools[s] = l >= api.LevelView
	}
	snap := make([]InboxConversation, 0, len(list))
	knownIDs := make([][16]byte, 0, len(list))
	for _, c := range list {
		var l api.Level
		if c.Kind == KindChannel {
			var ok bool
			if l, ok = subSpaceLevels[*c.Space]; !ok {
				if l, err = spaceLevel(ctx, *c.Space); err != nil {
					return err
				}
				subSpaceLevels[*c.Space] = l
				spaceBools[*c.Space] = l >= api.LevelView
			}
		} else {
			if l, err = m.Level(ctx, viewer, c); err != nil {
				return err
			}
		}
		if l < api.LevelView {
			continue
		}
		ic := InboxConversation{Conversation: c, Seen: seen[c.ID], Level: l}
		snap = append(snap, ic)
		known[c.ID] = ic
		knownIDs = append(knownIDs, c.ID)
	}
	m.inbox.setReady(sub, knownIDs, spaceBools)
	return send(InboxEvent{Snapshot: snap})
}

func (m *Messages) inboxStep(ctx context.Context, sub *inboxSub, viewer string,
	viewable func(context.Context) ([][16]byte, error), spaceLevel func(context.Context, [16]byte) (api.Level, error),
	known map[[16]byte]InboxConversation, subSpaceLevels map[[16]byte]api.Level, send func(InboxEvent) error) error {
	dirty, accessChanged := sub.drain()
	if !accessChanged && len(dirty) == 0 {
		return nil
	}
	if accessChanged {
		if err := m.refreshInboxAccess(ctx, sub, viewer, viewable, spaceLevel, known, subSpaceLevels, dirty, send); err != nil {
			return err
		}
	}
	if len(dirty) == 0 {
		return nil
	}
	dirtyIDs := slices.Collect(maps.Keys(dirty))
	convs, err := m.getMany(ctx, dirtyIDs)
	if err != nil {
		return err
	}
	spaceChecked := map[[16]byte]api.Level{}
	accessible := make([]Conversation, 0, len(dirtyIDs))
	levels := make(map[[16]byte]api.Level, len(dirtyIDs))
	for _, id := range dirtyIDs {
		c, exists := convs[id]
		if !exists {
			if err := m.emitRemoved(sub, id, known, send); err != nil {
				return err
			}
			continue
		}
		var l api.Level
		if c.Kind == KindChannel {
			var ok bool
			if l, ok = spaceChecked[*c.Space]; !ok {
				if l, err = spaceLevel(ctx, *c.Space); err != nil {
					return err
				}
				spaceChecked[*c.Space] = l
				subSpaceLevels[*c.Space] = l
				m.inbox.setSubSpace(sub, *c.Space, l >= api.LevelView)
			}
		} else {
			if l, err = m.Level(ctx, viewer, c); err != nil {
				return err
			}
		}
		if l < api.LevelView {
			if err := m.emitRemoved(sub, id, known, send); err != nil {
				return err
			}
			continue
		}
		accessible = append(accessible, c)
		levels[c.ID] = l
	}
	if len(accessible) == 0 {
		return nil
	}
	accIDs := make([][16]byte, len(accessible))
	for n, c := range accessible {
		accIDs[n] = c.ID
	}
	seen, err := m.Seen(ctx, viewer, accIDs)
	if err != nil {
		return err
	}
	for _, c := range accessible {
		ic := InboxConversation{Conversation: c, Seen: seen[c.ID], Level: levels[c.ID]}
		if prev, ok := known[c.ID]; ok && sameSummary(prev, ic) {
			continue
		}
		known[c.ID] = ic
		m.inbox.trackConv(sub, c.ID)
		if err := send(InboxEvent{Changed: &ic}); err != nil {
			return err
		}
	}
	return nil
}

func (m *Messages) refreshInboxAccess(ctx context.Context, sub *inboxSub, viewer string,
	viewable func(context.Context) ([][16]byte, error), spaceLevel func(context.Context, [16]byte) (api.Level, error),
	known map[[16]byte]InboxConversation, subSpaceLevels map[[16]byte]api.Level, dirty map[[16]byte]bool, send func(InboxEvent) error) error {
	sp, err := viewable(ctx)
	if err != nil {
		return err
	}
	allSpaces, err := m.ChannelSpaces(ctx)
	if err != nil {
		return err
	}
	canView := make(map[[16]byte]bool, len(sp))
	spaceBools := make(map[[16]byte]bool, len(allSpaces)+len(sp))
	for _, s := range allSpaces {
		spaceBools[s] = false
	}
	for _, s := range sp {
		canView[s] = true
		spaceBools[s] = true
	}
	m.inbox.setSubSpaces(sub, spaceBools)

	for id, prev := range known {
		if prev.Kind == KindChannel && !canView[*prev.Space] {
			delete(dirty, id)
			if err := m.emitRemoved(sub, id, known, send); err != nil {
				return err
			}
		}
	}

	newLevels := make(map[[16]byte]api.Level, len(sp))
	var addedSpaces [][16]byte
	changedLevelSpaces := map[[16]byte]api.Level{}
	for _, s := range sp {
		l, err := spaceLevel(ctx, s)
		if err != nil {
			return err
		}
		newLevels[s] = l
		prevL := subSpaceLevels[s]
		if prevL < api.LevelView && l >= api.LevelView {
			addedSpaces = append(addedSpaces, s)
		} else if prevL >= api.LevelView && prevL != l {
			changedLevelSpaces[s] = l
		}
	}
	if len(addedSpaces) > 0 {
		added, err := m.List(ctx, Filter{Spaces: addedSpaces, Archived: true})
		if err != nil {
			return err
		}
		idl := make([][16]byte, len(added))
		for n, c := range added {
			idl[n] = c.ID
		}
		seen, err := m.Seen(ctx, viewer, idl)
		if err != nil {
			return err
		}
		for _, c := range added {
			l := newLevels[*c.Space]
			if l < api.LevelView {
				continue
			}
			ic := InboxConversation{Conversation: c, Seen: seen[c.ID], Level: l}
			delete(dirty, c.ID)
			if prev, ok := known[c.ID]; ok && sameSummary(prev, ic) {
				continue
			}
			known[c.ID] = ic
			m.inbox.trackConv(sub, c.ID)
			if err := send(InboxEvent{Changed: &ic}); err != nil {
				return err
			}
		}
	}
	if len(changedLevelSpaces) > 0 {
		for id, prev := range known {
			if prev.Kind != KindChannel {
				continue
			}
			nl, ok := changedLevelSpaces[*prev.Space]
			if !ok {
				continue
			}
			prev.Level = nl
			known[id] = prev
			if err := send(InboxEvent{Changed: &prev}); err != nil {
				return err
			}
		}
	}
	clear(subSpaceLevels)
	maps.Copy(subSpaceLevels, newLevels)
	return nil
}

func (m *Messages) emitRemoved(sub *inboxSub, id [16]byte, known map[[16]byte]InboxConversation, send func(InboxEvent) error) error {
	if _, ok := known[id]; !ok {
		return nil
	}
	delete(known, id)
	m.inbox.untrackConv(sub, id)
	return send(InboxEvent{Removed: &id})
}

func sameSummary(a, b InboxConversation) bool {
	if a.ID != b.ID || a.Kind != b.Kind || a.Name != b.Name || a.Topic != b.Topic ||
		a.Archived != b.Archived || a.LastSeq != b.LastSeq ||
		a.Seen != b.Seen || a.Level != b.Level {
		return false
	}
	if (a.Space == nil) != (b.Space == nil) || (a.Space != nil && *a.Space != *b.Space) {
		return false
	}
	if (a.LastAt == nil) != (b.LastAt == nil) || (a.LastAt != nil && !a.LastAt.Equal(*b.LastAt)) {
		return false
	}
	return slices.Equal(a.Members, b.Members)
}

// ---- shared hub

type inboxSub struct {
	hub    *inboxHub
	viewer string

	mu            sync.Mutex
	dirty         map[[16]byte]bool
	accessChanged bool
	// accessPending is an access change put off until the changes that
	// came with it are sent.
	accessPending bool

	notify chan struct{}
}

func (s *inboxSub) drain() (dirty map[[16]byte]bool, access bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.dirty) > 0 {
		dirty = s.dirty
		s.dirty = map[[16]byte]bool{}
		if s.accessChanged {
			s.accessPending = true
		}
		s.accessChanged = false
		return dirty, false
	}
	if s.accessChanged || s.accessPending {
		access = true
	}
	s.accessChanged, s.accessPending = false, false
	return nil, access
}

type inboxHub struct {
	startMu sync.Mutex

	mu       sync.Mutex
	subs     map[*inboxSub]struct{}
	byUser   map[string]map[*inboxSub]struct{}
	byConv   map[[16]byte]map[*inboxSub]struct{}
	bySpace  map[[16]byte]map[*inboxSub]bool
	unready  map[*inboxSub]struct{}
	running  bool
	gen      uint64
	stop     context.CancelFunc
	safeSeq  int64
	seenSeqs map[int64]time.Time
}

func (h *inboxHub) subscribe(ctx context.Context, m *Messages, viewer string) (*inboxSub, error) {
	sub := &inboxSub{hub: h, viewer: viewer, dirty: map[[16]byte]bool{}, notify: make(chan struct{}, 1)}
	h.startMu.Lock()
	defer h.startMu.Unlock()

	h.mu.Lock()
	running := h.running
	h.mu.Unlock()

	if !running {
		var safe int64
		// Start just before any recent in-flight transactions so concurrent
		// commits on other conversations are never skipped.
		g, err := m.o.Data.Aggregate(ctx, actor, data.Aggregate{Collection: changesRef,
			Where:    map[string]any{"createdAt": map[string]any{"lt": time.Now().Add(-5 * time.Second)}},
			Measures: []data.Measure{{Op: "max", Field: "seq", As: "seq"}}})
		if err != nil {
			return nil, err
		}
		if len(g) > 0 {
			safe, _ = g[0].Values["seq"].(int64)
		}
		loopCtx, cancel := context.WithCancel(context.Background())
		var sigMsg, sigAccess, chg <-chan struct{}
		if m.o.Signals != nil {
			sigMsg = m.o.Signals.Signal(loopCtx, signalChanges)
			sigAccess = m.o.Signals.Signal(loopCtx, SignalAccessKey)
		} else if c := m.changesSource(); c != nil {
			chg = c.Subscribe(loopCtx)
		}
		h.mu.Lock()
		if h.subs == nil {
			h.subs = map[*inboxSub]struct{}{}
			h.byUser = map[string]map[*inboxSub]struct{}{}
			h.byConv = map[[16]byte]map[*inboxSub]struct{}{}
			h.bySpace = map[[16]byte]map[*inboxSub]bool{}
			h.unready = map[*inboxSub]struct{}{}
		}
		h.safeSeq = safe
		h.seenSeqs = map[int64]time.Time{}
		h.gen++
		gen := h.gen
		h.stop = cancel
		h.running = true
		h.mu.Unlock()
		// Drain already-committed changes from the lookback window before
		// registering the first subscriber, keeping any in-flight seq gap open.
		for {
			more, derr := m.dispatchInboxChanges(loopCtx, gen)
			if derr != nil {
				cancel()
				h.mu.Lock()
				if h.gen == gen {
					h.running = false
					h.stop = nil
					h.seenSeqs = nil
					h.gen++
				}
				h.mu.Unlock()
				return nil, derr
			}
			if !more {
				break
			}
		}
		h.mu.Lock()
		h.addSubLocked(sub)
		h.mu.Unlock()
		go m.runInboxHub(loopCtx, gen, sigMsg, sigAccess, chg)
		return sub, nil
	}

	h.mu.Lock()
	h.addSubLocked(sub)
	h.mu.Unlock()
	return sub, nil
}

func (h *inboxHub) addSubLocked(sub *inboxSub) {
	h.subs[sub] = struct{}{}
	u := h.byUser[sub.viewer]
	if u == nil {
		u = map[*inboxSub]struct{}{}
		h.byUser[sub.viewer] = u
	}
	u[sub] = struct{}{}
	h.unready[sub] = struct{}{}
}

func (h *inboxHub) setReady(sub *inboxSub, knownIDs [][16]byte, spaceBools map[[16]byte]bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.subs[sub]; !ok {
		return
	}
	delete(h.unready, sub)
	for _, id := range knownIDs {
		h.trackConvLocked(sub, id)
	}
	for sp, canView := range spaceBools {
		h.setSubSpaceLocked(sub, sp, canView)
	}
}

func (h *inboxHub) trackConv(sub *inboxSub, id [16]byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.subs[sub]; ok {
		h.trackConvLocked(sub, id)
	}
}

func (h *inboxHub) trackConvLocked(sub *inboxSub, id [16]byte) {
	m := h.byConv[id]
	if m == nil {
		m = map[*inboxSub]struct{}{}
		h.byConv[id] = m
	}
	m[sub] = struct{}{}
}

func (h *inboxHub) untrackConv(sub *inboxSub, id [16]byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if m := h.byConv[id]; m != nil {
		delete(m, sub)
		if len(m) == 0 {
			delete(h.byConv, id)
		}
	}
}

func (h *inboxHub) setSubSpace(sub *inboxSub, sp [16]byte, canView bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.subs[sub]; ok {
		h.setSubSpaceLocked(sub, sp, canView)
	}
}

func (h *inboxHub) setSubSpaces(sub *inboxSub, spaceBools map[[16]byte]bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.subs[sub]; !ok {
		return
	}
	for sp, canView := range spaceBools {
		h.setSubSpaceLocked(sub, sp, canView)
	}
}

func (h *inboxHub) setSubSpaceLocked(sub *inboxSub, sp [16]byte, canView bool) {
	m := h.bySpace[sp]
	if m == nil {
		m = map[*inboxSub]bool{}
		h.bySpace[sp] = m
	}
	m[sub] = canView
}

func (h *inboxHub) unsubscribe(sub *inboxSub) {
	h.mu.Lock()
	delete(h.subs, sub)
	delete(h.unready, sub)
	if u := h.byUser[sub.viewer]; u != nil {
		delete(u, sub)
		if len(u) == 0 {
			delete(h.byUser, sub.viewer)
		}
	}
	for id, m := range h.byConv {
		delete(m, sub)
		if len(m) == 0 {
			delete(h.byConv, id)
		}
	}
	for sp, m := range h.bySpace {
		delete(m, sub)
		if len(m) == 0 {
			delete(h.bySpace, sp)
		}
	}
	var stop context.CancelFunc
	if len(h.subs) == 0 && h.running {
		stop = h.stop
		h.stop = nil
		h.running = false
		h.seenSeqs = nil
		h.gen++
	}
	h.mu.Unlock()
	if stop != nil {
		stop()
	}
}

func (h *inboxHub) markAccessChanged(gen uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.gen != gen {
		return
	}
	for sub := range h.subs {
		sub.mu.Lock()
		sub.accessChanged = true
		sub.mu.Unlock()
		pokeSub(sub)
	}
}

// deferAccess puts an access change off to the next turn of the inbox's
// clock: a write to a global row changes an owner and so signals access,
// beside the changes the inbox sends first.
func (h *inboxHub) deferAccess(gen uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.gen != gen {
		return
	}
	for sub := range h.subs {
		sub.mu.Lock()
		sub.accessPending = true
		sub.mu.Unlock()
	}
}

// flushAccess wakes the subscribers whose access change waited for their
// changes to be sent.
func (h *inboxHub) flushAccess(gen uint64) {
	h.mu.Lock()
	if h.gen != gen {
		h.mu.Unlock()
		return
	}
	var wake []*inboxSub
	for sub := range h.subs {
		sub.mu.Lock()
		if sub.accessPending {
			wake = append(wake, sub)
		}
		sub.mu.Unlock()
	}
	h.mu.Unlock()
	for _, sub := range wake {
		pokeSub(sub)
	}
}

func pokeSub(sub *inboxSub) {
	select {
	case sub.notify <- struct{}{}:
	default:
	}
}

func (m *Messages) changesSource() Changes {
	if m.o.Changes != nil {
		return m.o.Changes
	}
	if p, ok := m.o.Platform.(Changes); ok {
		return p
	}
	return nil
}

func (m *Messages) runInboxHub(ctx context.Context, gen uint64, sigMsg, sigAccess, chg <-chan struct{}) {
	poll := m.o.Poll
	if poll <= 0 {
		poll = 2 * time.Second
		if m.o.Signals == nil {
			poll = 200 * time.Millisecond
		}
	}
	t := time.NewTicker(poll)
	defer t.Stop()

	stepMsg := func() {
		for {
			more, err := m.dispatchInboxChanges(ctx, gen)
			if err != nil {
				if ctx.Err() == nil {
					m.log.Warn("cannot read message changes for inbox", "err", err)
				}
				return
			}
			if !more {
				return
			}
		}
	}

	stepMsg()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sigMsg:
			stepMsg()
		case <-sigAccess:
			m.inbox.deferAccess(gen)
		case <-chg:
			m.inbox.deferAccess(gen)
		case <-t.C:
			stepMsg()
			if m.o.Signals == nil {
				m.inbox.markAccessChanged(gen)
			} else {
				m.inbox.flushAccess(gen)
			}
		}
	}
}

func (m *Messages) dispatchInboxChanges(ctx context.Context, gen uint64) (bool, error) {
	m.inbox.mu.Lock()
	if m.inbox.gen != gen {
		m.inbox.mu.Unlock()
		return false, nil
	}
	safe := m.inbox.safeSeq
	m.inbox.mu.Unlock()

	got, err := m.changesAfter(ctx, safe, watchBatch)
	if err != nil {
		return false, err
	}
	if len(got) == 0 {
		return false, nil
	}

	now := time.Now()
	m.inbox.mu.Lock()
	if m.inbox.gen != gen {
		m.inbox.mu.Unlock()
		return false, nil
	}
	var fresh []change
	oldSafe := m.inbox.safeSeq
	for _, c := range got {
		if c.seq <= m.inbox.safeSeq {
			continue
		}
		if _, dup := m.inbox.seenSeqs[c.seq]; dup {
			continue
		}
		m.inbox.seenSeqs[c.seq] = now
		fresh = append(fresh, c)
	}
	advanceSafeSeq(&m.inbox, now)
	advanced := m.inbox.safeSeq > oldSafe
	m.inbox.mu.Unlock()

	if len(fresh) == 0 {
		return len(got) == watchBatch && advanced, nil
	}

	type convDelta struct {
		hasOther       bool
		readPrincipals []string
	}
	deltas := map[[16]byte]*convDelta{}
	var otherIDs [][16]byte
	for _, c := range fresh {
		d := deltas[c.conv]
		if d == nil {
			d = &convDelta{}
			deltas[c.conv] = d
		}
		if c.kind == "read" {
			if c.principal != nil && !slices.Contains(d.readPrincipals, *c.principal) {
				d.readPrincipals = append(d.readPrincipals, *c.principal)
			}
			continue
		}
		if !d.hasOther {
			d.hasOther = true
			otherIDs = append(otherIDs, c.conv)
		}
	}

	var convs map[[16]byte]Conversation
	if len(otherIDs) > 0 {
		convs, err = m.getMany(ctx, otherIDs)
		if err != nil {
			return false, err
		}
	}

	m.inbox.mu.Lock()
	defer m.inbox.mu.Unlock()
	if m.inbox.gen != gen {
		return false, nil
	}
	toPoke := map[*inboxSub]struct{}{}
	mark := func(sub *inboxSub, id [16]byte) {
		sub.mu.Lock()
		sub.dirty[id] = true
		sub.mu.Unlock()
		toPoke[sub] = struct{}{}
	}

	for id, d := range deltas {
		if d.hasOther {
			continue
		}
		for _, p := range d.readPrincipals {
			for sub := range m.inbox.byUser[p] {
				mark(sub, id)
			}
		}
	}
	for _, id := range otherIDs {
		conv, exists := convs[id]
		if !exists {
			for sub := range m.inbox.byConv[id] {
				mark(sub, id)
			}
			for sub := range m.inbox.unready {
				mark(sub, id)
			}
			continue
		}
		if conv.Kind != KindChannel {
			for _, p := range conv.Members {
				for sub := range m.inbox.byUser[p] {
					mark(sub, id)
				}
			}
			for sub := range m.inbox.byConv[id] {
				mark(sub, id)
			}
			for sub := range m.inbox.unready {
				mark(sub, id)
			}
			continue
		}
		spaceMap := m.inbox.bySpace[*conv.Space]
		for sub := range m.inbox.subs {
			if _, ok := m.inbox.unready[sub]; ok {
				mark(sub, id)
				continue
			}
			if _, ok := m.inbox.byConv[id][sub]; ok {
				mark(sub, id)
				continue
			}
			canView, knownSpace := spaceMap[sub]
			if !knownSpace || canView {
				mark(sub, id)
			}
		}
	}
	for sub := range toPoke {
		pokeSub(sub)
	}
	return len(got) == watchBatch, nil
}

func advanceSafeSeq(h *inboxHub, now time.Time) {
	for {
		next := h.safeSeq + 1
		if _, ok := h.seenSeqs[next]; ok {
			delete(h.seenSeqs, next)
			h.safeSeq = next
			continue
		}
		oldest := time.Time{}
		for s, t := range h.seenSeqs {
			if s > next && (oldest.IsZero() || t.Before(oldest)) {
				oldest = t
			}
		}
		if !oldest.IsZero() && (now.Sub(oldest) > 10*time.Second || len(h.seenSeqs) >= watchBatch) {
			h.safeSeq = next
			continue
		}
		break
	}
}
