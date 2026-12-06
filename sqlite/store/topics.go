package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/internal/dyn"
	"github.com/aiviarium/magpie/internal/signal"
)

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

func scanLease(row scanner) (api.FencedLease, error) {
	var l api.FencedLease
	var fence int64
	var expires sql.NullInt64
	err := row.Scan(&l.Name, &l.Holder, &fence, &expires)
	l.Fence = uint64(fence)
	if expires.Valid {
		l.ExpiresAt = at(expires.Int64)
	}
	return l, err
}

func (x leases) Acquire(ctx context.Context, name, holder string, ttl time.Duration) (api.FencedLease, error) {
	if err := checkTTL(ttl); err != nil {
		return api.FencedLease{}, err
	}
	if name == "" || holder == "" {
		return api.FencedLease{}, fmt.Errorf("a lease has a name and a holder: %w", api.ErrInvalid)
	}
	tx, err := x.s.w.BeginTx(ctx, nil)
	if err != nil {
		return api.FencedLease{}, err
	}
	defer func() { _ = tx.Rollback() }()
	nowm := now()
	until := nowm + int64(ttl/time.Microsecond)
	var fence int64
	var held sql.NullString
	var expires sql.NullInt64
	err = tx.QueryRowContext(ctx, "SELECT fence, holder, expires_at FROM leases WHERE name = ?", name).Scan(&fence, &held, &expires)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		fence = 1
		if _, err := tx.ExecContext(ctx, "INSERT INTO leases (name, holder, fence, expires_at) VALUES (?, ?, ?, ?)", name, holder, fence, until); err != nil {
			return api.FencedLease{}, err
		}
	case err != nil:
		return api.FencedLease{}, err
	case !held.Valid || !expires.Valid || expires.Int64 <= nowm || held.String == holder:
		if !held.Valid || held.String != holder || (expires.Valid && expires.Int64 <= nowm) {
			fence++
		}
		if _, err := tx.ExecContext(ctx, "UPDATE leases SET holder = ?, fence = ?, expires_at = ? WHERE name = ?", holder, fence, until, name); err != nil {
			return api.FencedLease{}, err
		}
	default:
		return api.FencedLease{}, fmt.Errorf("lease %s is held by another: %w", name, api.ErrConflict)
	}
	if err := tx.Commit(); err != nil {
		return api.FencedLease{}, err
	}
	return api.FencedLease{Name: name, Holder: holder, Fence: uint64(fence), ExpiresAt: at(until)}, nil
}

func (x leases) Renew(ctx context.Context, name, holder string, fence uint64, ttl time.Duration) (api.FencedLease, error) {
	if err := checkTTL(ttl); err != nil {
		return api.FencedLease{}, err
	}
	until := now() + int64(ttl/time.Microsecond)
	var got int64
	err := x.s.w.QueryRowContext(ctx, `UPDATE leases SET expires_at = ? WHERE name = ? AND holder = ? AND fence = ? AND expires_at > ?
		RETURNING expires_at`, until, name, holder, int64(fence), now()).Scan(&got)
	if errors.Is(err, sql.ErrNoRows) {
		return api.FencedLease{}, fmt.Errorf("lease %s at fence %d is not the holder's any more: %w", name, fence, api.ErrConflict)
	}
	return api.FencedLease{Name: name, Holder: holder, Fence: fence, ExpiresAt: at(got)}, err
}

func (x leases) Release(ctx context.Context, name, holder string, fence uint64) error {
	_, err := x.s.w.ExecContext(ctx, `UPDATE leases SET holder = NULL, expires_at = NULL WHERE name = ? AND holder = ? AND fence = ?`,
		name, holder, int64(fence))
	return err
}

func (x leases) Inspect(ctx context.Context, name string) (*api.FencedLease, error) {
	l, err := scanLease(x.s.w.QueryRowContext(ctx, `SELECT name, holder, fence, expires_at FROM leases
		WHERE name = ? AND holder IS NOT NULL AND expires_at > ?`, name, now()))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &l, nil
}

// ---- topics

type topics struct{ s *Store }

func (x topics) Publish(ctx context.Context, topic, by string, payloads []api.Value) (first, last uint64, err error) {
	if len(payloads) == 0 || len(payloads) > 500 {
		return 0, 0, fmt.Errorf("publish 1 to 500 messages: %w", api.ErrInvalid)
	}
	tx, err := x.s.w.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	atn := now()
	for _, p := range payloads {
		v, err := valueArg(p)
		if err != nil {
			return 0, 0, err
		}
		var seq int64
		if err := tx.QueryRowContext(ctx, "INSERT INTO topic_messages (topic, payload, published_by, published_at) VALUES (?, ?, ?, ?) RETURNING seq",
			topic, v, by, atn).Scan(&seq); err != nil {
			return 0, 0, err
		}
		if last == 0 {
			first = uint64(seq)
		}
		last = uint64(seq)
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	x.s.sig.Notify(signal.Topic(topic))
	return first, last, nil
}

func (x topics) Subscribe(ctx context.Context, topic, sub string, fromStart bool) error {
	acked := int64(0)
	if !fromStart {
		var max sql.NullInt64
		if err := x.s.w.QueryRowContext(ctx, "SELECT max(seq) FROM topic_messages WHERE topic = ?", topic).Scan(&max); err != nil {
			return err
		}
		if max.Valid {
			acked = max.Int64
		}
	}
	_, err := x.s.w.ExecContext(ctx, `INSERT INTO topic_subscriptions (topic, subscription, acked) VALUES (?, ?, ?)
		ON CONFLICT DO NOTHING`, topic, sub, acked)
	return err
}

func scanMessage(row scanner) (*api.TopicMessage, error) {
	var m api.TopicMessage
	var seq int64
	var attempt int64
	var published int64
	var payload string
	if err := row.Scan(&seq, &published, &m.PublishedBy, &payload, &attempt); err != nil {
		return nil, err
	}
	m.Seq, m.Attempt, m.PublishedAt = uint64(seq), int(attempt), at(published)
	var err error
	m.Payload, err = dyn.Unmarshal([]byte(payload))
	return &m, err
}

func (x topics) Next(ctx context.Context, topic, sub string) (*api.TopicMessage, time.Time, error) {
	m, err := scanMessage(x.s.w.QueryRowContext(ctx, `SELECT m.seq, m.published_at, m.published_by, m.payload, d.attempts + 1
		FROM dead_letters d JOIN topic_messages m ON m.seq = d.seq
		WHERE d.topic = ? AND d.subscription = ? AND d.retry ORDER BY d.seq LIMIT 1`, topic, sub))
	if err == nil {
		return m, time.Time{}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, time.Time{}, err
	}
	var acked, attempts int64
	var notBefore sql.NullInt64
	err = x.s.w.QueryRowContext(ctx, `SELECT acked, attempts, not_before FROM topic_subscriptions
		WHERE topic = ? AND subscription = ?`, topic, sub).Scan(&acked, &attempts, &notBefore)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, time.Time{}, fmt.Errorf("no subscription %s of %s: %w", sub, topic, api.ErrNotFound)
	}
	if err != nil {
		return nil, time.Time{}, err
	}
	m, err = scanMessage(x.s.w.QueryRowContext(ctx, `SELECT seq, published_at, published_by, payload, ? + 1
		FROM topic_messages WHERE topic = ? AND seq > ? ORDER BY seq LIMIT 1`, attempts, topic, acked))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, time.Time{}, nil
	}
	if err != nil {
		return nil, time.Time{}, err
	}
	if notBefore.Valid && notBefore.Int64 > now() {
		return nil, at(notBefore.Int64), nil
	}
	return m, time.Time{}, nil
}

func (x topics) headOf(ctx context.Context, topic, sub string) (uint64, error) {
	var seq sql.NullInt64
	err := x.s.w.QueryRowContext(ctx, `SELECT min(seq) FROM topic_messages
		WHERE topic = ? AND seq > (SELECT acked FROM topic_subscriptions WHERE topic = ? AND subscription = ?)`, topic, topic, sub).Scan(&seq)
	if err != nil || !seq.Valid {
		return 0, err
	}
	return uint64(seq.Int64), nil
}

func notWaiting(seq uint64, sub string) error {
	return fmt.Errorf("message %d is not waiting for %s: %w", seq, sub, api.ErrNotFound)
}

func (x topics) Ack(ctx context.Context, topic, sub string, seq uint64) error {
	t, err := x.s.w.ExecContext(ctx, "DELETE FROM dead_letters WHERE topic = ? AND subscription = ? AND seq = ? AND retry", topic, sub, int64(seq))
	if err != nil {
		return err
	}
	if n, _ := t.RowsAffected(); n > 0 {
		return nil
	}
	head, err := x.headOf(ctx, topic, sub)
	if err != nil {
		return err
	}
	if head != seq {
		return notWaiting(seq, sub)
	}
	_, err = x.s.w.ExecContext(ctx, `UPDATE topic_subscriptions SET acked = ?, attempts = 0, not_before = NULL
		WHERE topic = ? AND subscription = ?`, int64(seq), topic, sub)
	return err
}

const topicBackoff = time.Second

func (x topics) Nack(ctx context.Context, topic, sub string, seq uint64, why api.Failure, retryAfter time.Duration) (bool, error) {
	fb := string(failureBytes(&why))
	tx, err := x.s.w.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	dead := false
	t, err := tx.ExecContext(ctx, `UPDATE dead_letters SET retry = 0, attempts = attempts + 1, failure = ?, at = ?
		WHERE topic = ? AND subscription = ? AND seq = ? AND retry`, fb, now(), topic, sub, int64(seq))
	if err != nil {
		return false, err
	}
	if n, _ := t.RowsAffected(); n > 0 {
		dead = true
	} else {
		head, err := x.headOfTx(ctx, tx, topic, sub)
		if err != nil {
			return false, err
		}
		if head != seq {
			return false, notWaiting(seq, sub)
		}
		var attempts int64
		if err := tx.QueryRowContext(ctx, `UPDATE topic_subscriptions SET attempts = attempts + 1
			WHERE topic = ? AND subscription = ? RETURNING attempts`, topic, sub).Scan(&attempts); err != nil {
			return false, err
		}
		if int(attempts) >= api.MaxDeliveries {
			dead = true
			if _, err := tx.ExecContext(ctx, `INSERT INTO dead_letters (topic, subscription, seq, attempts, failure, at)
				VALUES (?, ?, ?, ?, ?, ?)
				ON CONFLICT (topic, subscription, seq) DO UPDATE SET attempts = EXCLUDED.attempts, failure = EXCLUDED.failure, at = EXCLUDED.at`,
				topic, sub, int64(seq), attempts, fb, now()); err != nil {
				return false, err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE topic_subscriptions SET acked = ?, attempts = 0, not_before = NULL
				WHERE topic = ? AND subscription = ?`, int64(seq), topic, sub); err != nil {
				return false, err
			}
		} else {
			wait := retryAfter
			if wait <= 0 {
				wait = min(topicBackoff<<min(int(attempts)-1, 10), time.Minute)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE topic_subscriptions SET not_before = ?
				WHERE topic = ? AND subscription = ?`, now()+int64(wait/time.Microsecond), topic, sub); err != nil {
				return false, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	x.s.sig.Notify(signal.Topic(topic))
	return dead, nil
}

func (x topics) headOfTx(ctx context.Context, tx *sql.Tx, topic, sub string) (uint64, error) {
	var seq sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT min(seq) FROM topic_messages
		WHERE topic = ? AND seq > (SELECT acked FROM topic_subscriptions WHERE topic = ? AND subscription = ?)`, topic, topic, sub).Scan(&seq)
	if err != nil || !seq.Valid {
		return 0, err
	}
	return uint64(seq.Int64), nil
}

func (x topics) Inspect(ctx context.Context, topic string) (api.TopicInfo, error) {
	info := api.TopicInfo{Topic: topic}
	var head sql.NullInt64
	if err := x.s.w.QueryRowContext(ctx, "SELECT max(seq) FROM topic_messages WHERE topic = ?", topic).Scan(&head); err != nil {
		return info, err
	}
	if head.Valid {
		info.Head = uint64(head.Int64)
	}
	rows, err := x.s.w.QueryContext(ctx, `SELECT s.subscription, s.acked,
			(SELECT count(*) FROM topic_messages m WHERE m.topic = s.topic AND m.seq > s.acked),
			(SELECT count(*) FROM dead_letters d WHERE d.topic = s.topic AND d.subscription = s.subscription)
		FROM topic_subscriptions s WHERE s.topic = ? ORDER BY s.subscription`, topic)
	if err != nil {
		return info, err
	}
	defer rows.Close()
	for rows.Next() {
		var si api.SubscriptionInfo
		var acked, lag, dead int64
		if err := rows.Scan(&si.Name, &acked, &lag, &dead); err != nil {
			return info, err
		}
		si.Acked, si.Lag, si.DeadLetters = uint64(acked), uint64(lag), uint64(dead)
		info.Subscriptions = append(info.Subscriptions, si)
	}
	if err := rows.Err(); err != nil {
		return info, err
	}
	if !head.Valid && len(info.Subscriptions) == 0 {
		return info, fmt.Errorf("topic %s: %w", topic, api.ErrNotFound)
	}
	return info, nil
}

func (x topics) DeadLetters(ctx context.Context, q api.DeadLetterQuery) ([]api.DeadLetter, error) {
	limit := q.Limit
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	where := "d.topic = ? AND d.seq > ?"
	args := []any{q.Topic, int64(q.After)}
	if q.Subscription != "" {
		where += " AND d.subscription = ?"
		args = append(args, q.Subscription)
	}
	args = append(args, limit)
	rows, err := x.s.w.QueryContext(ctx, `SELECT d.subscription, d.seq, m.payload, d.failure, d.attempts, d.at
		FROM dead_letters d JOIN topic_messages m ON m.seq = d.seq
		WHERE `+where+` ORDER BY d.seq, d.subscription LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.DeadLetter{}
	for rows.Next() {
		var d api.DeadLetter
		var seq, attempts, atn int64
		var payload, failure string
		if err := rows.Scan(&d.Subscription, &seq, &payload, &failure, &attempts, &atn); err != nil {
			return nil, err
		}
		d.Seq, d.Attempts, d.At = uint64(seq), int(attempts), at(atn)
		if f := parseFailure([]byte(failure)); f != nil {
			d.Failure = *f
		}
		if d.Payload, err = dyn.Unmarshal([]byte(payload)); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (x topics) Retry(ctx context.Context, topic, sub string, seq uint64) error {
	t, err := x.s.w.ExecContext(ctx, "UPDATE dead_letters SET retry = 1 WHERE topic = ? AND subscription = ? AND seq = ?", topic, sub, int64(seq))
	if err != nil {
		return err
	}
	if n, _ := t.RowsAffected(); n == 0 {
		return fmt.Errorf("no dead letter %d of %s: %w", seq, sub, api.ErrNotFound)
	}
	x.s.sig.Notify(signal.Topic(topic))
	return nil
}

func (x topics) Discard(ctx context.Context, topic, sub string, seq uint64) error {
	_, err := x.s.w.ExecContext(ctx, "DELETE FROM dead_letters WHERE topic = ? AND subscription = ? AND seq = ?", topic, sub, int64(seq))
	return err
}

func (x topics) Changed(ctx context.Context, topic string) <-chan struct{} {
	return x.s.sig.Subscribe(ctx, signal.Topic(topic))
}
