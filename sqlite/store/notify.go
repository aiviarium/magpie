package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/internal/dyn"
	"github.com/aiviarium/magpie/internal/ids"
	"github.com/aiviarium/magpie/internal/signal"
)

// ---- notify

type notify struct{ s *Store }

type actionJSON struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

const notificationCols = "id, recipient, kind, title, body, link, data, actions, sender, created_at, read_at, coalesce(answer, '')"

func scanNotification(row scanner) (api.Notification, error) {
	var n api.Notification
	var id []byte
	var data, actions string
	var created int64
	var read sql.NullInt64
	if err := row.Scan(&id, &n.To, &n.Kind, &n.Title, &n.Body, &n.Link, &data, &actions, &n.From, &created, &read, &n.Answer); err != nil {
		return n, err
	}
	n.ID, n.CreatedAt, n.ReadAt = idOf(id), at(created), atp(read)
	var as []actionJSON
	_ = json.Unmarshal([]byte(actions), &as)
	n.Actions = make([]api.NotifyAction, len(as))
	for i, a := range as {
		n.Actions[i] = api.NotifyAction{ID: a.ID, Label: a.Label}
	}
	var err error
	if n.Data, err = dyn.UnmarshalValues([]byte(data)); n.Data == nil {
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
	out, err := scanNotification(x.s.w.QueryRowContext(ctx, `INSERT INTO notifications
		(id, recipient, kind, title, body, link, data, actions, sender, created_at)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
		WHERE NOT EXISTS (SELECT 1 FROM notification_prefs WHERE recipient = ? AND kind = ? AND muted)
		RETURNING `+notificationCols, idArg(ids.New()), n.To, n.Kind, n.Title, n.Body, n.Link, string(data), string(actions), n.From, now(),
		n.To, n.Kind))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if IsForeignKey(err) {
		return nil, fmt.Errorf("person %s: %w", n.To, api.ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	x.s.sig.Notify(signal.Inbox(n.To))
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
	where := "recipient = ?"
	args := []any{person}
	if q.UnreadOnly {
		where += " AND read_at IS NULL"
	}
	if q.After != "" {
		a, ok := ids.Parse(q.After)
		if !ok {
			return api.NotificationPage{}, fmt.Errorf("a bad cursor: %w", api.ErrInvalid)
		}
		where += " AND id < ?"
		args = append(args, idArg(a))
	}
	args = append(args, limit+1)
	page := api.NotificationPage{}
	rows, err := x.s.w.QueryContext(ctx, `SELECT `+notificationCols+` FROM notifications
		WHERE `+where+` ORDER BY id DESC LIMIT ?`, args...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	for rows.Next() {
		n, err := scanNotification(rows)
		if err != nil {
			return page, err
		}
		page.Notifications = append(page.Notifications, n)
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	if len(page.Notifications) > limit {
		page.Notifications = page.Notifications[:limit]
		page.Next = ids.Hex(page.Notifications[limit-1].ID)
	}
	var unread int64
	if err := x.s.w.QueryRowContext(ctx, "SELECT count(*) FROM notifications WHERE recipient = ? AND read_at IS NULL", person).Scan(&unread); err != nil {
		return page, err
	}
	page.Unread = uint64(unread)
	return page, nil
}

func (x notify) MarkRead(ctx context.Context, person string, list [][16]byte) (int, error) {
	where := "recipient = ? AND read_at IS NULL"
	args := []any{now(), person}
	if len(list) > 0 {
		where += " AND id IN (" + inClause(len(list)) + ")"
		for _, id := range list {
			args = append(args, idArg(id))
		}
	}
	t, err := x.s.w.ExecContext(ctx, "UPDATE notifications SET read_at = ? WHERE "+where, args...)
	if err != nil {
		return 0, err
	}
	n, _ := t.RowsAffected()
	if n > 0 {
		x.s.sig.Notify(signal.Inbox(person))
	}
	return int(n), nil
}

func (x notify) Answer(ctx context.Context, person string, id [16]byte, action string) (api.Notification, error) {
	tx, err := x.s.w.BeginTx(ctx, nil)
	if err != nil {
		return api.Notification{}, err
	}
	defer func() { _ = tx.Rollback() }()
	n, err := scanNotification(tx.QueryRowContext(ctx, "SELECT "+notificationCols+" FROM notifications WHERE id = ? AND recipient = ?", idArg(id), person))
	if errors.Is(err, sql.ErrNoRows) {
		return api.Notification{}, fmt.Errorf("notification %s: %w", ids.Hex(id), api.ErrNotFound)
	}
	if err != nil {
		return api.Notification{}, err
	}
	offered := false
	for _, a := range n.Actions {
		offered = offered || a.ID == action
	}
	if !offered {
		return api.Notification{}, fmt.Errorf("%q is not one of the notification's answers: %w", action, api.ErrInvalid)
	}
	if n.Answer != "" {
		return api.Notification{}, fmt.Errorf("the notification was answered already: %w", api.ErrPrecondition)
	}
	nowm := now()
	out, err := scanNotification(tx.QueryRowContext(ctx, `UPDATE notifications SET answer = ?, answered_at = ?,
		read_at = coalesce(read_at, ?) WHERE id = ? RETURNING `+notificationCols, action, nowm, nowm, idArg(id)))
	if err != nil {
		return api.Notification{}, err
	}
	if err := tx.Commit(); err != nil {
		return api.Notification{}, err
	}
	x.s.sig.Notify(signal.Inbox(person))
	return out, nil
}

func (x notify) SetPreference(ctx context.Context, person string, p api.NotifyPreference) error {
	if p.Kind == "" {
		return fmt.Errorf("a preference names a kind: %w", api.ErrInvalid)
	}
	_, err := x.s.w.ExecContext(ctx, `INSERT INTO notification_prefs (recipient, kind, muted, native) VALUES (?, ?, ?, ?)
		ON CONFLICT (recipient, kind) DO UPDATE SET muted = EXCLUDED.muted, native = EXCLUDED.native`,
		person, p.Kind, boolValue(p.Muted), boolValue(p.Native))
	if IsForeignKey(err) {
		return fmt.Errorf("person %s: %w", person, api.ErrNotFound)
	}
	return err
}

func (x notify) Preferences(ctx context.Context, person string) ([]api.NotifyPreference, error) {
	rows, err := x.s.w.QueryContext(ctx, `SELECT kind, muted, native FROM notification_prefs WHERE recipient = ? ORDER BY kind`, person)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.NotifyPreference{}
	for rows.Next() {
		var p api.NotifyPreference
		if err := rows.Scan(&p.Kind, &p.Muted, &p.Native); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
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
			rows, err := x.s.w.QueryContext(ctx, `SELECT `+notificationCols+` FROM notifications
				WHERE recipient = ? AND id > ? ORDER BY id LIMIT 100`, person, idArg(last))
			if err != nil {
				continue
			}
			for rows.Next() {
				n, err := scanNotification(rows)
				if err != nil {
					break
				}
				select {
				case ch <- n:
					last = n.ID
				case <-ctx.Done():
					rows.Close()
					return
				}
			}
			rows.Close()
		}
	}()
	return ch
}
