package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/internal/dbtx"
	"github.com/aiviarium/magpie/internal/dyn"
	"github.com/aiviarium/magpie/internal/ids"
	"github.com/aiviarium/magpie/internal/names"
	"github.com/aiviarium/magpie/internal/signal"
	"github.com/aiviarium/magpie/jobs"
)

func (s *Store) Jobs() api.Jobs       { return s.jobs }
func (s *Store) Leases() api.Leases   { return leases{s} }
func (s *Store) Topics() api.Topics   { return topics{s} }
func (s *Store) Events() api.Events   { return s.bus }
func (s *Store) Notify() api.Notify   { return notify{s} }
func (s *Store) Storage() api.Storage { return storage{s} }
func (s *Store) Secrets() api.Secrets { return secrets{s} }
func (s *Store) Access() api.Access   { return access{s} }
func (s *Store) Audit() api.Audit     { return audit{s} }
func (s *Store) Users() api.Users     { return users{s} }

func valueArg(v api.Value) (string, error) {
	b, err := dyn.Marshal(v)
	return string(b), err
}

// ---- leases

type leases struct{ s *Store }

func checkTTL(ttl time.Duration) error {
	if ttl <= 0 || ttl > 24*time.Hour {
		return fmt.Errorf("a lease lasts from a millisecond to a day: %w", api.ErrInvalid)
	}
	return nil
}

func scanLease(row pgx.Row) (api.FencedLease, error) {
	var l api.FencedLease
	var fence int64
	err := row.Scan(&l.Name, &l.Holder, &fence, &l.ExpiresAt)
	l.Fence = uint64(fence)
	return l, err
}

func (x leases) Acquire(ctx context.Context, name, holder string, ttl time.Duration) (api.FencedLease, error) {
	if err := checkTTL(ttl); err != nil {
		return api.FencedLease{}, err
	}
	if name == "" || holder == "" {
		return api.FencedLease{}, fmt.Errorf("a lease has a name and a holder: %w", api.ErrInvalid)
	}
	l, err := scanLease(dbtx.On(ctx, x.s.pool).QueryRow(ctx, `INSERT INTO magpie.leases AS l (name, holder, fence, expires_at)
		VALUES ($1, $2, 1, now() + make_interval(secs => $3))
		ON CONFLICT (name) DO UPDATE SET
			fence = CASE WHEN l.holder = $2 AND l.expires_at > now() THEN l.fence ELSE l.fence + 1 END,
			holder = $2, expires_at = now() + make_interval(secs => $3)
		WHERE l.holder IS NULL OR l.expires_at <= now() OR l.holder = $2
		RETURNING name, holder, fence, expires_at`, name, holder, secs(ttl)))
	if errors.Is(err, pgx.ErrNoRows) {
		return l, fmt.Errorf("lease %s is held by another: %w", name, api.ErrConflict)
	}
	return l, err
}

func (x leases) Renew(ctx context.Context, name, holder string, fence uint64, ttl time.Duration) (api.FencedLease, error) {
	if err := checkTTL(ttl); err != nil {
		return api.FencedLease{}, err
	}
	l, err := scanLease(dbtx.On(ctx, x.s.pool).QueryRow(ctx, `UPDATE magpie.leases SET expires_at = now() + make_interval(secs => $4)
		WHERE name = $1 AND holder = $2 AND fence = $3 AND expires_at > now()
		RETURNING name, holder, fence, expires_at`, name, holder, int64(fence), secs(ttl)))
	if errors.Is(err, pgx.ErrNoRows) {
		return l, fmt.Errorf("lease %s at fence %d is not the holder's any more: %w", name, fence, api.ErrConflict)
	}
	return l, err
}

func (x leases) Release(ctx context.Context, name, holder string, fence uint64) error {
	_, err := dbtx.On(ctx, x.s.pool).Exec(ctx, `UPDATE magpie.leases SET holder = NULL, expires_at = NULL
		WHERE name = $1 AND holder = $2 AND fence = $3`, name, holder, int64(fence))
	return err
}

func (x leases) Inspect(ctx context.Context, name string) (*api.FencedLease, error) {
	l, err := scanLease(dbtx.On(ctx, x.s.pool).QueryRow(ctx, `SELECT name, holder, fence, expires_at FROM magpie.leases
		WHERE name = $1 AND holder IS NOT NULL AND expires_at > now()`, name))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &l, err
}

// ---- topics

type topics struct{ s *Store }

// topicLock serializes publishers of one topic, so its seqs commit in
// order and a consumer never passes one that commits later.
const topicLock = 1128370324

func (x topics) Publish(ctx context.Context, topic, by string, payloads []api.Value) (first, last uint64, err error) {
	if len(payloads) == 0 || len(payloads) > 500 {
		return 0, 0, fmt.Errorf("publish 1 to 500 messages: %w", api.ErrInvalid)
	}
	vals := make([]string, len(payloads))
	for i, p := range payloads {
		if vals[i], err = valueArg(p); err != nil {
			return 0, 0, err
		}
	}
	err = dbtx.Begin(ctx, x.s.pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, $2))", topic, int64(topicLock)); err != nil {
			return err
		}
		var f, l int64
		err := tx.QueryRow(ctx, `WITH ins AS (
				INSERT INTO magpie.topic_messages (topic, payload, published_by)
				SELECT $1, p::jsonb, $2 FROM unnest($3::text[]) WITH ORDINALITY AS t(p, n) ORDER BY n
				RETURNING seq)
			SELECT min(seq), max(seq) FROM ins`, topic, by, vals).Scan(&f, &l)
		first, last = uint64(f), uint64(l)
		return err
	})
	return first, last, err
}

func (x topics) Subscribe(ctx context.Context, topic, sub string, fromStart bool) error {
	_, err := dbtx.On(ctx, x.s.pool).Exec(ctx, `INSERT INTO magpie.topic_subscriptions (topic, subscription, acked)
		VALUES ($1, $2, CASE WHEN $3 THEN 0 ELSE coalesce((SELECT max(seq) FROM magpie.topic_messages WHERE topic = $1), 0) END)
		ON CONFLICT DO NOTHING`, topic, sub, fromStart)
	return err
}

func scanMessage(row pgx.Row) (*api.TopicMessage, error) {
	var m api.TopicMessage
	var seq int64
	var attempt int32
	var payload []byte
	if err := row.Scan(&seq, &m.PublishedAt, &m.PublishedBy, &payload, &attempt); err != nil {
		return nil, err
	}
	m.Seq, m.Attempt = uint64(seq), int(attempt)
	var err error
	m.Payload, err = dyn.Unmarshal(payload)
	return &m, err
}

func (x topics) Next(ctx context.Context, topic, sub string) (*api.TopicMessage, time.Time, error) {
	m, err := scanMessage(dbtx.On(ctx, x.s.pool).QueryRow(ctx, `SELECT m.seq, m.published_at, m.published_by, m.payload, d.attempts + 1
		FROM magpie.dead_letters d JOIN magpie.topic_messages m ON m.seq = d.seq
		WHERE d.topic = $1 AND d.subscription = $2 AND d.retry ORDER BY d.seq LIMIT 1`, topic, sub))
	if err == nil {
		return m, time.Time{}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, time.Time{}, err
	}
	var acked int64
	var attempts int32
	var notBefore *time.Time
	var waiting bool
	err = dbtx.On(ctx, x.s.pool).QueryRow(ctx, `SELECT acked, attempts, not_before, coalesce(not_before > now(), false) FROM magpie.topic_subscriptions
		WHERE topic = $1 AND subscription = $2`, topic, sub).Scan(&acked, &attempts, &notBefore, &waiting)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, time.Time{}, fmt.Errorf("no subscription %s of %s: %w", sub, topic, api.ErrNotFound)
	}
	if err != nil {
		return nil, time.Time{}, err
	}
	m, err = scanMessage(dbtx.On(ctx, x.s.pool).QueryRow(ctx, `SELECT seq, published_at, published_by, payload, $3::int + 1
		FROM magpie.topic_messages WHERE topic = $1 AND seq > $2 ORDER BY seq LIMIT 1`, topic, acked, attempts))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, time.Time{}, nil
	}
	if err != nil {
		return nil, time.Time{}, err
	}
	if waiting && notBefore != nil {
		return nil, *notBefore, nil
	}
	return m, time.Time{}, nil
}

const headOf = `(SELECT min(seq) FROM magpie.topic_messages WHERE topic = $1 AND seq > magpie.topic_subscriptions.acked)`

func notWaiting(seq uint64, sub string) error {
	return fmt.Errorf("message %d is not waiting for %s: %w", seq, sub, api.ErrNotFound)
}

func (x topics) Ack(ctx context.Context, topic, sub string, seq uint64) error {
	t, err := dbtx.On(ctx, x.s.pool).Exec(ctx, "DELETE FROM magpie.dead_letters WHERE topic = $1 AND subscription = $2 AND seq = $3 AND retry", topic, sub, int64(seq))
	if err != nil || t.RowsAffected() > 0 {
		return err
	}
	t, err = dbtx.On(ctx, x.s.pool).Exec(ctx, `UPDATE magpie.topic_subscriptions SET acked = $3, attempts = 0, not_before = NULL
		WHERE topic = $1 AND subscription = $2 AND $3 = `+headOf, topic, sub, int64(seq))
	if err == nil && t.RowsAffected() == 0 {
		return notWaiting(seq, sub)
	}
	return err
}

const topicBackoff = time.Second

func (x topics) Nack(ctx context.Context, topic, sub string, seq uint64, why api.Failure, retryAfter time.Duration) (bool, error) {
	fb := string(failureBytes(&why))
	var dead bool
	err := dbtx.Begin(ctx, x.s.pool, func(ctx context.Context, tx pgx.Tx) error {
		t, err := tx.Exec(ctx, `UPDATE magpie.dead_letters SET retry = false, attempts = attempts + 1, failure = $4::jsonb, at = now()
			WHERE topic = $1 AND subscription = $2 AND seq = $3 AND retry`, topic, sub, int64(seq), fb)
		if err != nil {
			return err
		}
		if t.RowsAffected() > 0 {
			dead = true
			return nil
		}
		var attempts int32
		err = tx.QueryRow(ctx, `UPDATE magpie.topic_subscriptions SET attempts = attempts + 1
			WHERE topic = $1 AND subscription = $2 AND $3 = `+headOf+` RETURNING attempts`, topic, sub, int64(seq)).Scan(&attempts)
		if errors.Is(err, pgx.ErrNoRows) {
			return notWaiting(seq, sub)
		}
		if err != nil {
			return err
		}
		if int(attempts) >= api.MaxDeliveries {
			dead = true
			if _, err := tx.Exec(ctx, `INSERT INTO magpie.dead_letters (topic, subscription, seq, attempts, failure)
				VALUES ($1, $2, $3, $4, $5::jsonb)
				ON CONFLICT (topic, subscription, seq) DO UPDATE SET attempts = EXCLUDED.attempts, failure = EXCLUDED.failure, at = now()`,
				topic, sub, int64(seq), attempts, fb); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `UPDATE magpie.topic_subscriptions SET acked = $3, attempts = 0, not_before = NULL
				WHERE topic = $1 AND subscription = $2`, topic, sub, int64(seq))
			return err
		}
		wait := retryAfter
		if wait <= 0 {
			wait = min(topicBackoff<<min(int(attempts)-1, 10), time.Minute)
		}
		_, err = tx.Exec(ctx, `UPDATE magpie.topic_subscriptions SET not_before = now() + make_interval(secs => $3)
			WHERE topic = $1 AND subscription = $2`, topic, sub, secs(wait))
		return err
	})
	return dead, err
}

func (x topics) Inspect(ctx context.Context, topic string) (api.TopicInfo, error) {
	info := api.TopicInfo{Topic: topic}
	var head *int64
	if err := dbtx.On(ctx, x.s.pool).QueryRow(ctx, "SELECT max(seq) FROM magpie.topic_messages WHERE topic = $1", topic).Scan(&head); err != nil {
		return info, err
	}
	if head != nil {
		info.Head = uint64(*head)
	}
	rows, err := dbtx.On(ctx, x.s.pool).Query(ctx, `SELECT s.subscription, s.acked,
			(SELECT count(*) FROM magpie.topic_messages m WHERE m.topic = s.topic AND m.seq > s.acked),
			(SELECT count(*) FROM magpie.dead_letters d WHERE d.topic = s.topic AND d.subscription = s.subscription)
		FROM magpie.topic_subscriptions s WHERE s.topic = $1 ORDER BY s.subscription COLLATE "C"`, topic)
	if err != nil {
		return info, err
	}
	info.Subscriptions, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.SubscriptionInfo, error) {
		var si api.SubscriptionInfo
		var acked, lag, dead int64
		err := r.Scan(&si.Name, &acked, &lag, &dead)
		si.Acked, si.Lag, si.DeadLetters = uint64(acked), uint64(lag), uint64(dead)
		return si, err
	})
	if err == nil && head == nil && len(info.Subscriptions) == 0 {
		return info, fmt.Errorf("topic %s: %w", topic, api.ErrNotFound)
	}
	return info, err
}

func (x topics) DeadLetters(ctx context.Context, q api.DeadLetterQuery) ([]api.DeadLetter, error) {
	limit := q.Limit
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	rows, err := dbtx.On(ctx, x.s.pool).Query(ctx, `SELECT d.subscription, d.seq, m.payload, d.failure, d.attempts, d.at
		FROM magpie.dead_letters d JOIN magpie.topic_messages m ON m.seq = d.seq
		WHERE d.topic = $1 AND ($2 = '' OR d.subscription = $2) AND d.seq > $3
		ORDER BY d.seq, d.subscription COLLATE "C" LIMIT $4`, q.Topic, q.Subscription, int64(q.After), limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.DeadLetter, error) {
		var d api.DeadLetter
		var seq int64
		var attempts int32
		var payload, failure []byte
		if err := r.Scan(&d.Subscription, &seq, &payload, &failure, &attempts, &d.At); err != nil {
			return d, err
		}
		d.Seq, d.Attempts = uint64(seq), int(attempts)
		if f := parseFailure(failure); f != nil {
			d.Failure = *f
		}
		var err error
		d.Payload, err = dyn.Unmarshal(payload)
		return d, err
	})
}

func (x topics) Retry(ctx context.Context, topic, sub string, seq uint64) error {
	t, err := dbtx.On(ctx, x.s.pool).Exec(ctx, "UPDATE magpie.dead_letters SET retry = true WHERE topic = $1 AND subscription = $2 AND seq = $3", topic, sub, int64(seq))
	if err == nil && t.RowsAffected() == 0 {
		return fmt.Errorf("no dead letter %d of %s: %w", seq, sub, api.ErrNotFound)
	}
	return err
}

func (x topics) Discard(ctx context.Context, topic, sub string, seq uint64) error {
	_, err := dbtx.On(ctx, x.s.pool).Exec(ctx, "DELETE FROM magpie.dead_letters WHERE topic = $1 AND subscription = $2 AND seq = $3", topic, sub, int64(seq))
	return err
}

func (x topics) Changed(ctx context.Context, topic string) <-chan struct{} {
	return x.s.sig.Subscribe(ctx, signal.Topic(topic))
}

// ---- notify

type notify struct{ s *Store }

type actionJSON struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

const notificationCols = "id, recipient, kind, title, body, link, data, actions, sender, created_at, read_at, coalesce(answer, '')"

func scanNotification(row pgx.Row) (api.Notification, error) {
	var n api.Notification
	var data, actions []byte
	if err := row.Scan(&n.ID, &n.To, &n.Kind, &n.Title, &n.Body, &n.Link, &data, &actions, &n.From, &n.CreatedAt, &n.ReadAt, &n.Answer); err != nil {
		return n, err
	}
	var as []actionJSON
	_ = json.Unmarshal(actions, &as)
	n.Actions = make([]api.NotifyAction, len(as))
	for i, a := range as {
		n.Actions[i] = api.NotifyAction{ID: a.ID, Label: a.Label}
	}
	var err error
	if n.Data, err = dyn.UnmarshalValues(data); n.Data == nil {
		n.Data = api.Values{}
	}
	return n, err
}

func (x notify) Send(ctx context.Context, n api.Notification) (*api.Notification, error) {
	if err := checkNotification(n); err != nil {
		return nil, err
	}
	data, err := dyn.MarshalValues(n.Data)
	if err != nil {
		return nil, err
	}
	as := make([]actionJSON, len(n.Actions))
	for i, a := range n.Actions {
		as[i] = actionJSON{a.ID, a.Label}
	}
	actions, _ := json.Marshal(as)
	out, err := scanNotification(dbtx.On(ctx, x.s.pool).QueryRow(ctx, `INSERT INTO magpie.notifications
		(id, recipient, kind, title, body, link, data, actions, sender)
		SELECT $1, $2, $3, $4, $5, $6, $7::jsonb, $8::jsonb, $9
		WHERE NOT EXISTS (SELECT 1 FROM magpie.notification_prefs WHERE recipient = $2 AND kind = $3 AND muted)
		RETURNING `+notificationCols, ids.New(), n.To, n.Kind, n.Title, n.Body, n.Link, string(data), string(actions), n.From))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if isForeignKey(err) {
		return nil, fmt.Errorf("person %s: %w", n.To, api.ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func checkNotification(n api.Notification) error {
	if strings.TrimSpace(n.Title) == "" || len(n.Title) > 500 {
		return fmt.Errorf("a notification's title is 1 to 500 bytes: %w", api.ErrInvalid)
	}
	if n.Kind == "" || len(n.Kind) > 200 {
		return fmt.Errorf("a notification's kind is 1 to 200 bytes: %w", api.ErrInvalid)
	}
	seen := map[string]bool{}
	for _, a := range n.Actions {
		if a.ID == "" || seen[a.ID] {
			return fmt.Errorf("each answer has an id of its own: %w", api.ErrInvalid)
		}
		seen[a.ID] = true
	}
	return nil
}

func (x notify) List(ctx context.Context, person string, q api.NotifyQuery) (api.NotificationPage, error) {
	limit := q.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	var after *[16]byte
	if q.After != "" {
		a, ok := ids.Parse(q.After)
		if !ok {
			return api.NotificationPage{}, fmt.Errorf("a bad cursor: %w", api.ErrInvalid)
		}
		after = &a
	}
	page := api.NotificationPage{}
	rows, err := dbtx.On(ctx, x.s.pool).Query(ctx, `SELECT `+notificationCols+` FROM magpie.notifications
		WHERE recipient = $1 AND (NOT $2 OR read_at IS NULL) AND ($3::uuid IS NULL OR id < $3)
		ORDER BY id DESC LIMIT $4`, person, q.UnreadOnly, after, limit+1)
	if err != nil {
		return page, err
	}
	ns, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.Notification, error) { return scanNotification(r) })
	if err != nil {
		return page, err
	}
	if len(ns) > limit {
		ns = ns[:limit]
		page.Next = ids.Hex(ns[limit-1].ID)
	}
	page.Notifications = ns
	var unread int64
	err = dbtx.On(ctx, x.s.pool).QueryRow(ctx, "SELECT count(*) FROM magpie.notifications WHERE recipient = $1 AND read_at IS NULL", person).Scan(&unread)
	page.Unread = uint64(unread)
	return page, err
}

func (x notify) MarkRead(ctx context.Context, person string, list [][16]byte) (int, error) {
	var arr any
	if len(list) > 0 {
		arr = list
	}
	t, err := dbtx.On(ctx, x.s.pool).Exec(ctx, `UPDATE magpie.notifications SET read_at = now()
		WHERE recipient = $1 AND read_at IS NULL AND ($2::uuid[] IS NULL OR id = ANY($2))`, person, arr)
	if err != nil {
		return 0, err
	}
	return int(t.RowsAffected()), nil
}

func (x notify) Answer(ctx context.Context, person string, id [16]byte, action string) (api.Notification, error) {
	var out api.Notification
	err := dbtx.Begin(ctx, x.s.pool, func(ctx context.Context, tx pgx.Tx) error {
		n, err := scanNotification(tx.QueryRow(ctx, "SELECT "+notificationCols+" FROM magpie.notifications WHERE id = $1 AND recipient = $2 FOR UPDATE", id, person))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("notification %s: %w", ids.Hex(id), api.ErrNotFound)
		}
		if err != nil {
			return err
		}
		offered := false
		for _, a := range n.Actions {
			offered = offered || a.ID == action
		}
		if !offered {
			return fmt.Errorf("%q is not one of the notification's answers: %w", action, api.ErrInvalid)
		}
		if n.Answer != "" {
			return fmt.Errorf("the notification was answered already: %w", api.ErrPrecondition)
		}
		out, err = scanNotification(tx.QueryRow(ctx, `UPDATE magpie.notifications SET answer = $2, answered_at = now(),
			read_at = coalesce(read_at, now()) WHERE id = $1 RETURNING `+notificationCols, id, action))
		return err
	})
	return out, err
}

func (x notify) SetPreference(ctx context.Context, person string, p api.NotifyPreference) error {
	if p.Kind == "" {
		return fmt.Errorf("a preference names a kind: %w", api.ErrInvalid)
	}
	_, err := dbtx.On(ctx, x.s.pool).Exec(ctx, `INSERT INTO magpie.notification_prefs (recipient, kind, muted, native) VALUES ($1, $2, $3, $4)
		ON CONFLICT (recipient, kind) DO UPDATE SET muted = EXCLUDED.muted, native = EXCLUDED.native`, person, p.Kind, p.Muted, p.Native)
	if isForeignKey(err) {
		return fmt.Errorf("person %s: %w", person, api.ErrNotFound)
	}
	return err
}

func (x notify) Preferences(ctx context.Context, person string) ([]api.NotifyPreference, error) {
	rows, err := dbtx.On(ctx, x.s.pool).Query(ctx, `SELECT kind, muted, native FROM magpie.notification_prefs WHERE recipient = $1 ORDER BY kind COLLATE "C"`, person)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.NotifyPreference, error) {
		var p api.NotifyPreference
		err := r.Scan(&p.Kind, &p.Muted, &p.Native)
		return p, err
	})
	if out == nil {
		out = []api.NotifyPreference{}
	}
	return out, err
}

func (x notify) Watch(ctx context.Context, person string) <-chan api.Notification {
	ch := make(chan api.Notification, 64)
	changed := x.s.sig.Subscribe(ctx, signal.Inbox(person))
	start := ids.New()
	go func() {
		defer close(ch)
		last := start
		for {
			select {
			case <-ctx.Done():
				return
			case <-changed:
			}
			rows, err := dbtx.On(ctx, x.s.pool).Query(ctx, `SELECT `+notificationCols+` FROM magpie.notifications
				WHERE recipient = $1 AND id > $2 ORDER BY id LIMIT 100`, person, last)
			if err != nil {
				continue
			}
			ns, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.Notification, error) { return scanNotification(r) })
			if err != nil {
				continue
			}
			for _, n := range ns {
				select {
				case ch <- n:
					last = n.ID
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return ch
}

// ---- storage

type storage struct{ s *Store }

func checkStorageKey(k api.StorageKey) error {
	switch k.Scope {
	case api.StorageGlobal:
		if k.Owner != "" {
			return fmt.Errorf("a global value has no owner: %w", api.ErrInvalid)
		}
	case api.StorageSpace, api.StorageUser:
		if k.Owner == "" {
			return fmt.Errorf("a %s value names its owner: %w", k.Scope, api.ErrInvalid)
		}
	default:
		return fmt.Errorf("scope %q is global, space or user: %w", k.Scope, api.ErrInvalid)
	}
	if k.Namespace == "" || len(k.Key) == 0 || len(k.Key) > 500 {
		return fmt.Errorf("a stored value has a namespace and a key of 1 to 500 bytes: %w", api.ErrInvalid)
	}
	return nil
}

func scanEntry(row pgx.Row) (api.Entry, error) {
	var e api.Entry
	var v []byte
	var rev int64
	if err := row.Scan(&e.Key, &v, &rev, &e.UpdatedAt); err != nil {
		return e, err
	}
	e.Revision = uint64(rev)
	var err error
	e.Value, err = dyn.Unmarshal(v)
	return e, err
}

func (x storage) Get(ctx context.Context, k api.StorageKey) (*api.Entry, error) {
	if err := checkStorageKey(k); err != nil {
		return nil, err
	}
	e, err := scanEntry(dbtx.On(ctx, x.s.pool).QueryRow(ctx, `SELECT key, value, revision, updated_at FROM magpie.storage
		WHERE namespace = $1 AND scope = $2 AND owner = $3 AND key = $4`, k.Namespace, string(k.Scope), k.Owner, k.Key))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &e, err
}

func (x storage) Set(ctx context.Context, k api.StorageKey, v api.Value, ifRevision *uint64) (uint64, error) {
	if err := checkStorageKey(k); err != nil {
		return 0, err
	}
	val, err := valueArg(v)
	if err != nil {
		return 0, err
	}
	if len(val) > 1<<20 {
		return 0, fmt.Errorf("a stored value is at most 1 MiB: %w", api.ErrInvalid)
	}
	var rev int64
	if ifRevision == nil {
		err = dbtx.On(ctx, x.s.pool).QueryRow(ctx, `INSERT INTO magpie.storage AS s (namespace, scope, owner, key, value, revision)
			VALUES ($1, $2, $3, $4, $5::jsonb, 1)
			ON CONFLICT (namespace, scope, owner, key) DO UPDATE SET value = EXCLUDED.value, revision = s.revision + 1, updated_at = now()
			RETURNING revision`, k.Namespace, string(k.Scope), k.Owner, k.Key, val).Scan(&rev)
		return uint64(rev), err
	}
	if *ifRevision == 0 {
		err = dbtx.On(ctx, x.s.pool).QueryRow(ctx, `INSERT INTO magpie.storage (namespace, scope, owner, key, value, revision)
			VALUES ($1, $2, $3, $4, $5::jsonb, 1) ON CONFLICT DO NOTHING RETURNING revision`,
			k.Namespace, string(k.Scope), k.Owner, k.Key, val).Scan(&rev)
	} else {
		err = dbtx.On(ctx, x.s.pool).QueryRow(ctx, `UPDATE magpie.storage SET value = $5::jsonb, revision = revision + 1, updated_at = now()
			WHERE namespace = $1 AND scope = $2 AND owner = $3 AND key = $4 AND revision = $6 RETURNING revision`,
			k.Namespace, string(k.Scope), k.Owner, k.Key, val, int64(*ifRevision)).Scan(&rev)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("%s is not at revision %d: %w", k.Key, *ifRevision, api.ErrConflict)
	}
	return uint64(rev), err
}

func (x storage) Delete(ctx context.Context, k api.StorageKey, ifRevision *uint64) (bool, error) {
	if err := checkStorageKey(k); err != nil {
		return false, err
	}
	if ifRevision == nil {
		t, err := dbtx.On(ctx, x.s.pool).Exec(ctx, `DELETE FROM magpie.storage WHERE namespace = $1 AND scope = $2 AND owner = $3 AND key = $4`,
			k.Namespace, string(k.Scope), k.Owner, k.Key)
		return err == nil && t.RowsAffected() > 0, err
	}
	var rev int64
	err := dbtx.On(ctx, x.s.pool).QueryRow(ctx, `SELECT revision FROM magpie.storage WHERE namespace = $1 AND scope = $2 AND owner = $3 AND key = $4`,
		k.Namespace, string(k.Scope), k.Owner, k.Key).Scan(&rev)
	if errors.Is(err, pgx.ErrNoRows) {
		if *ifRevision == 0 {
			return false, nil
		}
		return false, fmt.Errorf("%s is not at revision %d: %w", k.Key, *ifRevision, api.ErrConflict)
	}
	if err != nil {
		return false, err
	}
	t, err := dbtx.On(ctx, x.s.pool).Exec(ctx, `DELETE FROM magpie.storage WHERE namespace = $1 AND scope = $2 AND owner = $3 AND key = $4 AND revision = $5`,
		k.Namespace, string(k.Scope), k.Owner, k.Key, int64(*ifRevision))
	if err == nil && t.RowsAffected() == 0 {
		return false, fmt.Errorf("%s is at revision %d, not %d: %w", k.Key, rev, *ifRevision, api.ErrConflict)
	}
	return err == nil, err
}

func (x storage) List(ctx context.Context, l api.StorageList) ([]api.Entry, string, error) {
	if err := checkStorageKey(api.StorageKey{Namespace: l.Namespace, Scope: l.Scope, Owner: l.Owner, Key: "-"}); err != nil {
		return nil, "", err
	}
	limit := l.Limit
	if limit <= 0 {
		limit = 100
	}
	limit = min(limit, 1000)
	rows, err := dbtx.On(ctx, x.s.pool).Query(ctx, `SELECT key, value, revision, updated_at FROM magpie.storage
		WHERE namespace = $1 AND scope = $2 AND owner = $3 AND starts_with(key, $4) AND key COLLATE "C" > $5
		ORDER BY key COLLATE "C" LIMIT $6`, l.Namespace, string(l.Scope), l.Owner, l.Prefix, l.After, limit+1)
	if err != nil {
		return nil, "", err
	}
	es, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.Entry, error) { return scanEntry(r) })
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(es) > limit {
		es = es[:limit]
		next = es[limit-1].Key
	}
	return es, next, nil
}

// ---- access

type access struct{ s *Store }

func checkPrincipal(p string) error {
	if _, _, guest := api.GuestOf(p); p == "*" || guest {
		return nil
	}
	kind, id, ok := strings.Cut(p, ":")
	if !ok || id == "" || kind != "user" && kind != "group" && kind != "node" {
		return fmt.Errorf("%q is not a principal such as user:<sub>, group:<name>, node:<id>, peer:<hub>/user:<sub> or *: %w", p, api.ErrInvalid)
	}
	return nil
}

func scanGrant(row pgx.Row) (api.ResourceGrant, error) {
	var g api.ResourceGrant
	var level int16
	err := row.Scan(&g.Resource, &g.Principal, &level, &g.CreatedBy, &g.CreatedAt)
	g.Level = api.Level(level)
	return g, err
}

func (x access) Grant(ctx context.Context, g api.ResourceGrant) (api.ResourceGrant, error) {
	if err := jobs.CheckResource(g.Resource); err != nil {
		return g, err
	}
	if err := checkPrincipal(g.Principal); err != nil {
		return g, err
	}
	if g.Level < api.LevelView || g.Level > api.LevelManage {
		return g, fmt.Errorf("a level is view, use or manage: %w", api.ErrInvalid)
	}
	return scanGrant(dbtx.On(ctx, x.s.pool).QueryRow(ctx, `INSERT INTO magpie.grants (resource, principal, level, created_by) VALUES ($1, $2, $3, $4)
		ON CONFLICT (resource, principal) DO UPDATE SET level = EXCLUDED.level, created_by = EXCLUDED.created_by, created_at = now()
		RETURNING resource, principal, level, created_by, created_at`, g.Resource, g.Principal, int16(g.Level), g.CreatedBy))
}

func (x access) Revoke(ctx context.Context, resource, principal string) error {
	t, err := dbtx.On(ctx, x.s.pool).Exec(ctx, "DELETE FROM magpie.grants WHERE resource = $1 AND principal = $2", resource, principal)
	if err == nil && t.RowsAffected() == 0 {
		return fmt.Errorf("no grant of %s on %s: %w", principal, resource, api.ErrNotFound)
	}
	return err
}

// ancestors is the SQL of a resource ($1) and the ones it is in, with
// their depth.
const ancestors = `WITH RECURSIVE up(resource, depth) AS (
		SELECT $1::text, 0
		UNION ALL
		SELECT p.parent, up.depth + 1 FROM magpie.parents p JOIN up ON p.resource = up.resource WHERE up.depth < 16)`

func (x access) Grants(ctx context.Context, resource string) (api.ResourceGrants, error) {
	out := api.ResourceGrants{Grants: []api.ResourceGrant{}, Inherited: []api.ResourceGrant{}}
	var owner *string
	if err := dbtx.On(ctx, x.s.pool).QueryRow(ctx, "SELECT principal FROM magpie.owners WHERE resource = $1", resource).Scan(&owner); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	if owner != nil {
		out.Owner = *owner
	}
	rows, err := dbtx.On(ctx, x.s.pool).Query(ctx, ancestors+`
		SELECT g.resource, g.principal, g.level, g.created_by, g.created_at FROM magpie.grants g JOIN up ON g.resource = up.resource
		ORDER BY up.depth, g.level DESC, g.principal COLLATE "C"`, resource)
	if err != nil {
		return out, err
	}
	all, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.ResourceGrant, error) { return scanGrant(r) })
	for _, g := range all {
		if g.Resource == resource {
			out.Grants = append(out.Grants, g)
		} else {
			out.Inherited = append(out.Inherited, g)
		}
	}
	return out, err
}

// levelSQL is the level of the principals $2 (the owner's principal is
// $3) on the resource $1, with what it is in.
const levelSQL = ancestors + `
	SELECT CASE WHEN EXISTS (SELECT 1 FROM magpie.owners o JOIN up ON o.resource = up.resource WHERE o.principal = $3) THEN 3
	       ELSE coalesce((SELECT max(g.level) FROM magpie.grants g JOIN up ON g.resource = up.resource WHERE g.principal = ANY($2)), 0) END`

func (x access) principals(ctx context.Context, principal string) (ps []string, all bool, err error) {
	if principal == api.System.Principal {
		return nil, true, nil
	}
	ps, err = users(x).PrincipalsOf(ctx, principal)
	if err != nil {
		return nil, false, err
	}
	for _, p := range ps {
		if p == "group:"+api.AdminsGroup {
			return ps, true, nil
		}
	}
	return ps, false, nil
}

func (x access) Level(ctx context.Context, principal, resource string) (api.Level, error) {
	ps, all, err := x.principals(ctx, principal)
	if err != nil || all {
		return api.LevelManage, err
	}
	var l int32
	err = dbtx.On(ctx, x.s.pool).QueryRow(ctx, levelSQL, resource, ps, principal).Scan(&l)
	return api.Level(l), err
}

func (x access) Filter(ctx context.Context, principal string, resources []string, level api.Level) ([]string, error) {
	if len(resources) > 1000 {
		return nil, fmt.Errorf("filter at most 1000 resources: %w", api.ErrInvalid)
	}
	ps, all, err := x.principals(ctx, principal)
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, r := range resources {
		if all {
			out = append(out, r)
			continue
		}
		var l int32
		if err := dbtx.On(ctx, x.s.pool).QueryRow(ctx, levelSQL, r, ps, principal).Scan(&l); err != nil {
			return nil, err
		}
		if api.Level(l) >= level {
			out = append(out, r)
		}
	}
	return out, nil
}

func (x access) SetOwner(ctx context.Context, resource, principal string) error {
	if err := jobs.CheckResource(resource); err != nil {
		return err
	}
	if principal == "" {
		_, err := dbtx.On(ctx, x.s.pool).Exec(ctx, "DELETE FROM magpie.owners WHERE resource = $1", resource)
		return err
	}
	_, err := dbtx.On(ctx, x.s.pool).Exec(ctx, `INSERT INTO magpie.owners (resource, principal) VALUES ($1, $2)
		ON CONFLICT (resource) DO UPDATE SET principal = EXCLUDED.principal`, resource, principal)
	return err
}

func (x access) SetParent(ctx context.Context, resource, parent string) error {
	if err := jobs.CheckResource(resource); err != nil {
		return err
	}
	if parent == "" {
		_, err := dbtx.On(ctx, x.s.pool).Exec(ctx, "DELETE FROM magpie.parents WHERE resource = $1", resource)
		return err
	}
	if err := jobs.CheckResource(parent); err != nil {
		return err
	}
	return dbtx.Begin(ctx, x.s.pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "LOCK TABLE magpie.parents IN SHARE ROW EXCLUSIVE MODE"); err != nil {
			return err
		}
		var cycle bool
		if err := tx.QueryRow(ctx, ancestors+" SELECT EXISTS (SELECT 1 FROM up WHERE resource = $2)", parent, resource).Scan(&cycle); err != nil {
			return err
		}
		if cycle {
			return fmt.Errorf("%s is inside %s already: %w", parent, resource, api.ErrInvalid)
		}
		_, err := tx.Exec(ctx, `INSERT INTO magpie.parents (resource, parent) VALUES ($1, $2)
			ON CONFLICT (resource) DO UPDATE SET parent = EXCLUDED.parent`, resource, parent)
		return err
	})
}

func (x access) Forget(ctx context.Context, resource string) error {
	_, err := dbtx.On(ctx, x.s.pool).Exec(ctx, `DELETE FROM magpie.grants WHERE resource = $1;`, resource)
	if err == nil {
		_, err = dbtx.On(ctx, x.s.pool).Exec(ctx, `DELETE FROM magpie.owners WHERE resource = $1`, resource)
	}
	if err == nil {
		_, err = dbtx.On(ctx, x.s.pool).Exec(ctx, `DELETE FROM magpie.parents WHERE resource = $1`, resource)
	}
	return err
}

// ---- audit

type audit struct{ s *Store }

const auditCols = "seq, at, actor, coalesce(via, ''), action, coalesce(subject, ''), details, outcome"

func scanAudit(row pgx.Row) (api.AuditEntry, error) {
	var e api.AuditEntry
	var seq int64
	var details, outcome []byte
	if err := row.Scan(&seq, &e.At, &e.Actor, &e.Via, &e.Action, &e.Subject, &details, &outcome); err != nil {
		return e, err
	}
	e.Seq, e.Outcome = uint64(seq), parseFailure(outcome)
	var err error
	if e.Details, err = dyn.UnmarshalValues(details); e.Details == nil {
		e.Details = api.Values{}
	}
	return e, err
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (x audit) Record(ctx context.Context, e api.AuditEntry) (uint64, error) {
	if e.Actor == "" || e.Action == "" {
		return 0, fmt.Errorf("an entry has an actor and an action: %w", api.ErrInvalid)
	}
	details, err := dyn.MarshalValues(e.Details)
	if err != nil {
		return 0, err
	}
	var seq int64
	err = dbtx.On(ctx, x.s.pool).QueryRow(ctx, `INSERT INTO magpie.audit (actor, via, action, subject, details, outcome)
		VALUES ($1, $2, $3, $4, $5::jsonb, $6::jsonb) RETURNING seq`,
		e.Actor, nullIfEmpty(e.Via), e.Action, nullIfEmpty(e.Subject), string(details), jsonArg(failureBytes(e.Outcome))).Scan(&seq)
	return uint64(seq), err
}

// actionsSQL matches action against names and prefixes ending in *.
func actionsSQL(arg func(any) string, actions []string) string {
	if len(actions) == 0 {
		return "true"
	}
	var exact, prefixes []string
	for _, a := range actions {
		if p, ok := strings.CutSuffix(a, "*"); ok {
			prefixes = append(prefixes, p)
		} else {
			exact = append(exact, a)
		}
	}
	return "(action = ANY(" + arg(exact) + ") OR EXISTS (SELECT 1 FROM unnest(" + arg(prefixes) + "::text[]) p WHERE starts_with(action, p)))"
}

func (x audit) List(ctx context.Context, q api.AuditQuery) (api.AuditPage, error) {
	limit := q.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	var args []any
	arg := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
	where := []string{actionsSQL(arg, q.Actions)}
	if q.After != "" {
		n, err := strconv.ParseUint(q.After, 10, 63)
		if err != nil {
			return api.AuditPage{}, fmt.Errorf("a bad cursor: %w", api.ErrInvalid)
		}
		where = append(where, "seq < "+arg(int64(n)))
	}
	if q.Actor != "" {
		where = append(where, "actor = "+arg(q.Actor))
	}
	if q.Subject != "" {
		where = append(where, "subject = "+arg(q.Subject))
	}
	if !q.Since.IsZero() {
		where = append(where, "at >= "+arg(q.Since))
	}
	if !q.Until.IsZero() {
		where = append(where, "at < "+arg(q.Until))
	}
	if q.FailedOnly {
		where = append(where, "outcome IS NOT NULL")
	}
	rows, err := dbtx.On(ctx, x.s.pool).Query(ctx, "SELECT "+auditCols+" FROM magpie.audit WHERE "+strings.Join(where, " AND ")+
		" ORDER BY seq DESC LIMIT "+arg(limit+1), args...)
	if err != nil {
		return api.AuditPage{}, err
	}
	es, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.AuditEntry, error) { return scanAudit(r) })
	if err != nil {
		return api.AuditPage{}, err
	}
	page := api.AuditPage{Entries: es}
	if page.Entries == nil {
		page.Entries = []api.AuditEntry{}
	}
	if len(es) > limit {
		page.Entries = es[:limit]
		page.Next = strconv.FormatUint(es[limit-1].Seq, 10)
	}
	return page, nil
}

func (x audit) Since(ctx context.Context, after uint64, actions []string, limit int) ([]api.AuditEntry, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	var args []any
	arg := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
	rows, err := dbtx.On(ctx, x.s.pool).Query(ctx, "SELECT "+auditCols+" FROM magpie.audit WHERE seq > "+arg(int64(after))+" AND "+
		actionsSQL(arg, actions)+" ORDER BY seq LIMIT "+arg(limit), args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.AuditEntry, error) { return scanAudit(r) })
}

func (x audit) Head(ctx context.Context) (uint64, error) {
	var h int64
	err := dbtx.On(ctx, x.s.pool).QueryRow(ctx, "SELECT coalesce(max(seq), 0) FROM magpie.audit").Scan(&h)
	return uint64(h), err
}

func (x audit) Changed(ctx context.Context) <-chan struct{} {
	return x.s.sig.Subscribe(ctx, signal.Audit)
}

// ---- users

type users struct{ s *Store }

const userCols = `u.id, u.principal, u.name, coalesce(u.login, ''), coalesce(u.email, ''), u.disabled, u.created_at, u.last_seen_at,
	coalesce(u.handle, ''), u.pronouns, u.avatar,
	coalesce((SELECT array_agg(m.group_id ORDER BY m.group_id) FROM magpie.group_members m WHERE m.user_id = u.id), '{}')`

func scanUser(row pgx.Row) (api.User, error) {
	var u api.User
	err := row.Scan(&u.ID, &u.Principal, &u.Name, &u.Login, &u.Email, &u.Disabled, &u.CreatedAt, &u.LastSeenAt, &u.Handle, &u.Pronouns, &u.Avatar, &u.Groups)
	if u.Groups == nil {
		u.Groups = [][16]byte{}
	}
	return u, err
}

func collectUsers(rows pgx.Rows, err error) ([]api.User, error) {
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.User, error) { return scanUser(r) })
	if out == nil {
		out = []api.User{}
	}
	return out, err
}

const seenEvery = time.Minute

// adminsLock serializes the first person joining admins.
const adminsLock int64 = 0x726f6f6b61646d6e // "rookadmn"

func (x users) Seen(ctx context.Context, principal string) (api.User, error) {
	kind, sub, ok := strings.Cut(principal, ":")
	if !ok || kind != "user" || sub == "" {
		return api.User{}, fmt.Errorf("%q is not a person's principal: %w", principal, api.ErrInvalid)
	}
	sub, _ = api.PersonSubject(principal) // a person is named for their subject, not the issuer
	var id [16]byte
	var fresh bool
	err := dbtx.On(ctx, x.s.pool).QueryRow(ctx, `UPDATE magpie.users SET last_seen_at = now()
		WHERE principal = $1 AND (last_seen_at IS NULL OR last_seen_at < now() - make_interval(secs => $2)) RETURNING id`,
		principal, secs(seenEvery)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = dbtx.Begin(ctx, x.s.pool, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", adminsLock); err != nil {
				return err
			}
			t, err := tx.Exec(ctx, `INSERT INTO magpie.users (id, principal, name, last_seen_at) VALUES ($1, $2, $3, now())
				ON CONFLICT (principal) DO NOTHING`, ids.New(), principal, sub)
			if err != nil || t.RowsAffected() == 0 {
				return err
			}
			fresh = true
			_, err = tx.Exec(ctx, `INSERT INTO magpie.group_members (group_id, user_id)
				SELECT g.id, u.id FROM magpie.groups g, magpie.users u
				WHERE g.name = 'admins' AND g.builtin AND u.principal = $1
				  AND NOT EXISTS (SELECT 1 FROM magpie.group_members m WHERE m.group_id = g.id)`, principal)
			return err
		})
	}
	if err != nil {
		return api.User{}, err
	}
	_ = fresh
	return x.GetByPrincipal(ctx, principal)
}

func (x users) Ensure(ctx context.Context, principal string, p api.Profile) (api.User, error) {
	sub, ok := api.PersonSubject(principal)
	if !ok {
		return api.User{}, fmt.Errorf("%q is not a person's principal: %w", principal, api.ErrInvalid)
	}
	name := p.Name
	if name == "" {
		name = sub
	}
	if _, err := dbtx.On(ctx, x.s.pool).Exec(ctx, `INSERT INTO magpie.users (id, principal, name, email) VALUES ($1, $2, $3, nullif($4, ''))
		ON CONFLICT (principal) DO NOTHING`, ids.New(), principal, name, p.Email); err != nil {
		return api.User{}, err
	}
	return x.GetByPrincipal(ctx, principal)
}

func (x users) Record(ctx context.Context, principal string, p api.Profile) (api.User, error) {
	kind, sub, ok := strings.Cut(principal, ":")
	if !ok || kind != "user" || sub == "" {
		return api.User{}, fmt.Errorf("%q is not a person's principal: %w", principal, api.ErrInvalid)
	}
	sub, _ = api.PersonSubject(principal) // a person is named for their subject, not the issuer
	name := p.Name
	if name == "" {
		name = sub
	}
	_, err := dbtx.On(ctx, x.s.pool).Exec(ctx, `INSERT INTO magpie.users AS u (id, principal, name, login, email) VALUES ($1, $2, $3, nullif($4, ''), nullif($5, ''))
		ON CONFLICT (principal) DO UPDATE SET name = CASE WHEN $6 = '' THEN u.name ELSE $6 END,
			login = coalesce(nullif($4, ''), u.login), email = coalesce(nullif($5, ''), u.email)`,
		ids.New(), principal, name, p.Login, p.Email, p.Name)
	if err != nil {
		return api.User{}, err
	}
	// A person without a handle gets one from how they sign in, when no
	// one has it.
	if h := handleFrom(p.Login); h != "" {
		if _, err := dbtx.On(ctx, x.s.pool).Exec(ctx, `UPDATE magpie.users SET handle = $2 WHERE principal = $1 AND handle IS NULL
			AND NOT EXISTS (SELECT 1 FROM magpie.users WHERE handle = $2)`, principal, h); err != nil {
			return api.User{}, err
		}
	}
	return x.GetByPrincipal(ctx, principal)
}

// CheckHandle reports whether h is a handle: 2 to 32 lowercase letters,
// digits, dots, dashes and underscores, starting with a letter or digit.
func CheckHandle(h string) error {
	if len(h) < 2 || len(h) > 32 {
		return fmt.Errorf("a handle is 2 to 32 characters: %w", api.ErrInvalid)
	}
	for i, r := range h {
		ok := r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || i > 0 && (r == '.' || r == '-' || r == '_')
		if !ok {
			return fmt.Errorf("a handle is lowercase letters, digits, dots, dashes and underscores, starting with a letter or digit: %w", api.ErrInvalid)
		}
	}
	return nil
}

// handleFrom makes a handle of a login's part before the @, or "".
func handleFrom(login string) string {
	local, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(login)), "@")
	var b strings.Builder
	for _, r := range local {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || b.Len() > 0 && (r == '.' || r == '-' || r == '_') {
			b.WriteRune(r)
		}
	}
	h := b.String()
	if len(h) > 32 {
		h = h[:32]
	}
	if CheckHandle(h) != nil {
		return ""
	}
	return h
}

func (x users) SetProfile(ctx context.Context, id [16]byte, ch api.ProfileChange) (api.User, error) {
	if ch.Name != nil {
		n, err := api.CheckName(*ch.Name)
		if err != nil {
			return api.User{}, err
		}
		if _, err := dbtx.On(ctx, x.s.pool).Exec(ctx, "UPDATE magpie.users SET name = $2 WHERE id = $1", id, n); err != nil {
			return api.User{}, err
		}
	}
	if ch.Handle != nil {
		h := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(*ch.Handle, "@")))
		var arg *string
		if h != "" {
			if err := CheckHandle(h); err != nil {
				return api.User{}, err
			}
			arg = &h
		}
		_, err := dbtx.On(ctx, x.s.pool).Exec(ctx, "UPDATE magpie.users SET handle = $2 WHERE id = $1", id, arg)
		if isUnique(err) {
			return api.User{}, fmt.Errorf("someone has the handle %s: %w", h, api.ErrExists)
		}
		if err != nil {
			return api.User{}, err
		}
	}
	if ch.Pronouns != nil {
		p := strings.TrimSpace(*ch.Pronouns)
		if len(p) > 40 {
			return api.User{}, fmt.Errorf("pronouns are at most 40 characters: %w", api.ErrInvalid)
		}
		if _, err := dbtx.On(ctx, x.s.pool).Exec(ctx, "UPDATE magpie.users SET pronouns = $2 WHERE id = $1", id, p); err != nil {
			return api.User{}, err
		}
	}
	if ch.Avatar != nil {
		var arg *[16]byte
		if *ch.Avatar != ([16]byte{}) {
			arg = ch.Avatar
		}
		if _, err := dbtx.On(ctx, x.s.pool).Exec(ctx, "UPDATE magpie.users SET avatar = $2 WHERE id = $1", id, arg); err != nil {
			return api.User{}, err
		}
	}
	return x.Get(ctx, id)
}

func (x users) IsAvatar(ctx context.Context, blob [16]byte) (bool, error) {
	var ok bool
	err := dbtx.On(ctx, x.s.pool).QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM magpie.users WHERE avatar = $1)", blob).Scan(&ok)
	return ok, err
}

func (x users) Get(ctx context.Context, id [16]byte) (api.User, error) {
	u, err := scanUser(dbtx.On(ctx, x.s.pool).QueryRow(ctx, "SELECT "+userCols+" FROM magpie.users u WHERE u.id = $1", id))
	return u, notFound(err, "person "+ids.Hex(id))
}

func (x users) GetByPrincipal(ctx context.Context, p string) (api.User, error) {
	u, err := scanUser(dbtx.On(ctx, x.s.pool).QueryRow(ctx, "SELECT "+userCols+" FROM magpie.users u WHERE u.principal = $1", p))
	return u, notFound(err, "person "+p)
}

func (x users) List(ctx context.Context, q api.UserQuery) (api.UserPage, error) {
	limit := q.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var after *[16]byte
	if q.After != "" {
		a, ok := ids.Parse(q.After)
		if !ok {
			return api.UserPage{}, fmt.Errorf("a bad cursor: %w", api.ErrInvalid)
		}
		after = &a
	}
	us, err := collectUsers(dbtx.On(ctx, x.s.pool).Query(ctx, `SELECT `+userCols+` FROM magpie.users u
		WHERE ($1 OR NOT u.disabled) AND ($2::uuid IS NULL OR u.id > $2) ORDER BY u.id LIMIT $3`, q.IncludeDisabled, after, limit+1))
	if err != nil {
		return api.UserPage{}, err
	}
	page := api.UserPage{Users: us}
	if len(us) > limit {
		page.Users = us[:limit]
		page.Next = ids.Hex(us[limit-1].ID)
	}
	return page, nil
}

func (x users) Search(ctx context.Context, text string, limit int) ([]api.User, error) {
	if limit <= 0 || limit > 100 {
		limit = 10
	}
	text = strings.TrimPrefix(strings.TrimSpace(strings.ToLower(text)), "@")
	words := strings.Fields(text)
	if len(words) == 0 {
		return []api.User{}, nil
	}
	return collectUsers(dbtx.On(ctx, x.s.pool).Query(ctx, `SELECT `+userCols+` FROM magpie.users u
		WHERE NOT u.disabled AND (SELECT bool_and(strpos(lower(coalesce(u.handle, '') || ' ' || u.name || ' ' || coalesce(u.login, '') || ' ' || coalesce(u.email, '')), w) > 0) FROM unnest($1::text[]) w)
		ORDER BY CASE WHEN u.handle = $3 THEN 0 WHEN starts_with(u.handle, $3) THEN 1 WHEN starts_with(lower(u.name), $3) THEN 2
			WHEN lower(u.name) LIKE '% ' || $3 || '%' THEN 3 ELSE 4 END, lower(u.name), u.id LIMIT $2`, words, limit, text))
}

func (x users) SetDisabled(ctx context.Context, id [16]byte, disabled bool) (api.User, error) {
	err := dbtx.Begin(ctx, x.s.pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", adminsLock); err != nil {
			return err
		}
		var was, admin bool
		err := tx.QueryRow(ctx, `SELECT u.disabled, EXISTS (SELECT 1 FROM magpie.group_members m JOIN magpie.groups g ON g.id = m.group_id
				WHERE m.user_id = u.id AND g.name = 'admins' AND g.builtin)
			FROM magpie.users u WHERE u.id = $1`, id).Scan(&was, &admin)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("person %s: %w", ids.Hex(id), api.ErrNotFound)
		}
		if err != nil {
			return err
		}
		if disabled && !was && admin {
			var enabled int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM magpie.group_members m JOIN magpie.groups g ON g.id = m.group_id
				JOIN magpie.users u ON u.id = m.user_id WHERE g.name = 'admins' AND g.builtin AND NOT u.disabled`).Scan(&enabled); err != nil {
				return err
			}
			if enabled <= 1 {
				return fmt.Errorf("they are the last administrator: %w", api.ErrPrecondition)
			}
		}
		_, err = tx.Exec(ctx, "UPDATE magpie.users SET disabled = $2 WHERE id = $1", id, disabled)
		return err
	})
	if err != nil {
		return api.User{}, err
	}
	return x.Get(ctx, id)
}

func (x users) IsAdmin(ctx context.Context, principal string) (bool, error) {
	var ok bool
	err := dbtx.On(ctx, x.s.pool).QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM magpie.users u JOIN magpie.group_members m ON m.user_id = u.id
		JOIN magpie.groups g ON g.id = m.group_id WHERE u.principal = $1 AND NOT u.disabled AND g.name = 'admins' AND g.builtin)`, principal).Scan(&ok)
	return ok, err
}

func (x users) PrincipalsOf(ctx context.Context, principal string) ([]string, error) {
	rows, err := dbtx.On(ctx, x.s.pool).Query(ctx, `SELECT 'group:' || g.name FROM magpie.users u JOIN magpie.group_members m ON m.user_id = u.id
		JOIN magpie.groups g ON g.id = m.group_id WHERE u.principal = $1 AND NOT u.disabled`, principal)
	if err != nil {
		return nil, err
	}
	groups, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	out := []string{principal}
	if strings.HasPrefix(principal, "user:") || strings.HasPrefix(principal, "node:") {
		out = append(out, "*")
	}
	out = append(out, groups...)
	sort.Strings(out[1:])
	return out, nil
}

const groupCols = `g.id, g.name, g.description, g.builtin, (SELECT count(*) FROM magpie.group_members m WHERE m.group_id = g.id)`

func scanGroup(row pgx.Row) (api.Group, error) {
	var g api.Group
	var n int64
	err := row.Scan(&g.ID, &g.Name, &g.Description, &g.Builtin, &n)
	g.Members, g.Principal = int(n), "group:"+g.Name
	return g, err
}

func (x users) Groups(ctx context.Context) ([]api.Group, error) {
	rows, err := dbtx.On(ctx, x.s.pool).Query(ctx, "SELECT "+groupCols+` FROM magpie.groups g ORDER BY g.name COLLATE "C"`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.Group, error) { return scanGroup(r) })
}

func (x users) CreateGroup(ctx context.Context, name, description string) (api.Group, error) {
	if err := names.Group(name); err != nil {
		return api.Group{}, err
	}
	g, err := scanGroup(dbtx.On(ctx, x.s.pool).QueryRow(ctx, `INSERT INTO magpie.groups AS g (id, name, description) VALUES ($1, $2, $3)
		RETURNING `+groupCols, ids.New(), name, description))
	if isUnique(err) {
		return g, fmt.Errorf("group %s: %w", name, api.ErrExists)
	}
	return g, err
}

func (x users) DeleteGroup(ctx context.Context, id [16]byte) error {
	return dbtx.Begin(ctx, x.s.pool, func(ctx context.Context, tx pgx.Tx) error {
		var name string
		var builtin bool
		err := tx.QueryRow(ctx, "SELECT name, builtin FROM magpie.groups WHERE id = $1", id).Scan(&name, &builtin)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if builtin {
			return fmt.Errorf("group %s is built in: %w", name, api.ErrPrecondition)
		}
		if _, err := tx.Exec(ctx, "DELETE FROM magpie.grants WHERE principal = $1", "group:"+name); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "DELETE FROM magpie.groups WHERE id = $1", id)
		return err
	})
}

func (x users) AddMember(ctx context.Context, group, user [16]byte) error {
	_, err := dbtx.On(ctx, x.s.pool).Exec(ctx, "INSERT INTO magpie.group_members (group_id, user_id) VALUES ($1, $2) ON CONFLICT DO NOTHING", group, user)
	if isForeignKey(err) {
		return fmt.Errorf("the group or the person: %w", api.ErrNotFound)
	}
	return err
}

func (x users) RemoveMember(ctx context.Context, group, user [16]byte) error {
	return dbtx.Begin(ctx, x.s.pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", adminsLock); err != nil {
			return err
		}
		var admins, member bool
		var count int
		err := tx.QueryRow(ctx, `SELECT g.name = 'admins' AND g.builtin,
				EXISTS (SELECT 1 FROM magpie.group_members m WHERE m.group_id = g.id AND m.user_id = $2),
				(SELECT count(*) FROM magpie.group_members m WHERE m.group_id = g.id)
			FROM magpie.groups g WHERE g.id = $1`, group, user).Scan(&admins, &member, &count)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && !member {
			return nil
		}
		if err != nil {
			return err
		}
		if admins && count <= 1 {
			return fmt.Errorf("they are the last administrator: %w", api.ErrPrecondition)
		}
		_, err = tx.Exec(ctx, "DELETE FROM magpie.group_members WHERE group_id = $1 AND user_id = $2", group, user)
		return err
	})
}

func (x users) Members(ctx context.Context, group [16]byte) ([]api.User, error) {
	var ok bool
	if err := dbtx.On(ctx, x.s.pool).QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM magpie.groups WHERE id = $1)", group).Scan(&ok); err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("group %s: %w", ids.Hex(group), api.ErrNotFound)
	}
	return collectUsers(dbtx.On(ctx, x.s.pool).Query(ctx, `SELECT `+userCols+` FROM magpie.users u
		WHERE EXISTS (SELECT 1 FROM magpie.group_members m WHERE m.group_id = $1 AND m.user_id = u.id) ORDER BY u.id`, group))
}
