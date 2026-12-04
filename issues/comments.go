package issues

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
	"github.com/aiviarium/rookery/platform/internal/ids"
)

// Comment is a comment on an issue.
type Comment struct {
	ID        [16]byte
	Issue     [16]byte
	Parent    *[16]byte
	Body      string
	CreatedBy string
	CreatedAt time.Time
	EditedAt  *time.Time
}

const commentColumns = "id, issue, parent, body, created_by, created_at, edited_at"

func scanComment(r pgx.Row) (Comment, error) {
	var c Comment
	err := r.Scan(&c.ID, &c.Issue, &c.Parent, &c.Body, &c.CreatedBy, &c.CreatedAt, &c.EditedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, fmt.Errorf("no such comment: %w", api.ErrNotFound)
	}
	return c, err
}

func checkBody(b string) (string, error) {
	b = strings.TrimSpace(b)
	if b == "" || len(b) > MaxComment {
		return "", fmt.Errorf("a comment is 1 to %d bytes: %w", MaxComment, api.ErrInvalid)
	}
	return b, nil
}

// mention is a link to a person in Markdown: user://<32 hex>.
var mention = regexp.MustCompile(`user://([0-9a-f]{32})`)

// Mentions are the people a text links to, as user:// URIs, in order.
func Mentions(text string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range mention.FindAllString(text, -1) {
		if !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	return out
}

// GetComment is one comment.
func (s *Issues) GetComment(ctx context.Context, id [16]byte) (Comment, error) {
	return scanComment(s.q(ctx).QueryRow(ctx, "SELECT "+commentColumns+" FROM rookery.issue_comments WHERE id = $1", id))
}

// AddComment writes a comment, subscribes its writer and those it
// mentions, and tells those subscribed.
func (s *Issues) AddComment(ctx context.Context, issue [16]byte, parent *[16]byte, body, by string) (Comment, error) {
	body, err := checkBody(body)
	if err != nil {
		return Comment{}, err
	}
	people := s.people(ctx, Mentions(body))
	var c Comment
	var i Issue
	err = dbtx.Begin(ctx, s.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		if i, err = s.lock(ctx, tx, issue); err != nil {
			return err
		}
		if parent != nil {
			// Threads are one level deep: an answer to an answer joins
			// the thread of the comment it answers.
			var top *[16]byte
			err := tx.QueryRow(ctx, "SELECT parent FROM rookery.issue_comments WHERE id = $1 AND issue = $2", *parent, issue).Scan(&top)
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("the comment to answer is not one of this issue's: %w", api.ErrInvalid)
			}
			if err != nil {
				return err
			}
			if top != nil {
				parent = top
			}
		}
		id := ids.New()
		if c, err = scanComment(tx.QueryRow(ctx, `INSERT INTO rookery.issue_comments (id, issue, parent, body, created_by)
			VALUES ($1, $2, $3, $4, $5) RETURNING `+commentColumns, id, issue, parent, body, by)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE rookery.issues SET updated_at = now() WHERE id = $1", issue); err != nil {
			return err
		}
		if err := subscribe(ctx, tx, issue, append([]string{by}, people...)); err != nil {
			return err
		}
		return s.record(ctx, tx, issue, i.Space, by, "comment", nil, api.Values{"comment": ids.Hex(id)})
	})
	if err != nil {
		return Comment{}, err
	}
	s.tellComment(ctx, i, c, people)
	return c, nil
}

// EditComment changes a comment's text; the caller checked it is the
// writer's. People it newly mentions are told.
func (s *Issues) EditComment(ctx context.Context, id [16]byte, body, by string) (Comment, error) {
	body, err := checkBody(body)
	if err != nil {
		return Comment{}, err
	}
	var before, c Comment
	var i Issue
	err = dbtx.Begin(ctx, s.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		if before, err = scanComment(tx.QueryRow(ctx, "SELECT "+commentColumns+" FROM rookery.issue_comments WHERE id = $1 FOR UPDATE", id)); err != nil {
			return err
		}
		if i, err = s.lock(ctx, tx, before.Issue); err != nil {
			return err
		}
		if c, err = scanComment(tx.QueryRow(ctx, `UPDATE rookery.issue_comments SET body = $2, edited_at = now() WHERE id = $1
			RETURNING `+commentColumns, id, body)); err != nil {
			return err
		}
		return s.record(ctx, tx, i.ID, i.Space, by, "comment", api.Values{"comment": ids.Hex(id)}, api.Values{"comment": ids.Hex(id)})
	})
	if err != nil {
		return Comment{}, err
	}
	had := map[string]bool{}
	for _, m := range Mentions(before.Body) {
		had[m] = true
	}
	var fresh []string
	for _, m := range Mentions(body) {
		if !had[m] {
			fresh = append(fresh, m)
		}
	}
	if people := s.people(ctx, fresh); len(people) > 0 {
		if err := dbtx.Begin(ctx, s.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
			return subscribe(ctx, tx, i.ID, people)
		}); err != nil {
			return Comment{}, err
		}
		s.tellMentioned(ctx, i, c, people)
	}
	return c, nil
}

// DeleteComment deletes a comment and its answers. It reports whether
// there was one.
func (s *Issues) DeleteComment(ctx context.Context, id [16]byte, by string) (bool, error) {
	err := dbtx.Begin(ctx, s.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		c, err := scanComment(tx.QueryRow(ctx, "SELECT "+commentColumns+" FROM rookery.issue_comments WHERE id = $1 FOR UPDATE", id))
		if err != nil {
			return err
		}
		i, err := s.lock(ctx, tx, c.Issue)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM rookery.issue_comments WHERE id = $1", id); err != nil {
			return err
		}
		return s.record(ctx, tx, i.ID, i.Space, by, "comment", api.Values{"comment": ids.Hex(id)}, nil)
	})
	if errors.Is(err, api.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// Comments are an issue's comments, oldest first.
func (s *Issues) Comments(ctx context.Context, issue [16]byte) ([]Comment, error) {
	rows, err := s.q(ctx).Query(ctx, "SELECT "+commentColumns+" FROM rookery.issue_comments WHERE issue = $1 ORDER BY created_at, id", issue)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Comment{}
	for rows.Next() {
		c, err := scanComment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// people are the principals of the people user:// URIs name, leaving out
// those Rookery doesn't know or who are disabled.
func (s *Issues) people(ctx context.Context, uris []string) []string {
	var out []string
	for _, u := range uris {
		id, ok := ids.Parse(strings.TrimPrefix(u, "user://"))
		if !ok {
			continue
		}
		p, err := s.o.Platform.Users().Get(ctx, id)
		if err != nil || p.Disabled {
			continue
		}
		out = append(out, p.Principal)
	}
	return out
}
