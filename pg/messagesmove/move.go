// Package messagesmove moves the messages app's rows from the tables it
// had into its collections, once, and drops the tables. It is Postgres
// backend code: no app sees the database.
package messagesmove

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/magpie/data"
	"github.com/aiviarium/magpie/pg/dbtx"
)

// Move moves magpie's message tables into the messages collections and
// drops them, in one transaction. It does nothing once they are gone, so
// every start may call it.
//
// The rows keep their ids, their created times and their sequence numbers.
// data.Import keeps none of those, which is why this writes the collection
// tables directly, as backend code may.
func Move(ctx context.Context, pool *pgxpool.Pool, _ data.Storage) error {
	var exists bool
	if err := pool.QueryRow(ctx, "SELECT to_regclass('magpie.conversations') IS NOT NULL").Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return nil
	}
	return dbtx.Begin(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, "SELECT to_regclass('magpie.conversations') IS NOT NULL").Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return nil
		}
		if err := tx.QueryRow(ctx, "SELECT to_regclass('p_messages.conversations') IS NOT NULL").Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("messagesmove: the messages collections are not installed")
		}
		for i, q := range statements {
			if _, err := tx.Exec(ctx, q); err != nil {
				return fmt.Errorf("messagesmove: statement %d: %w", i, err)
			}
		}
		return nil
	})
}

var statements = []string{
	// Conversations: the space as hex, the pair as it was, and a member key
	// for unnamed groups, the first of any duplicates keeping it.
	`WITH conv AS (
  SELECT c.*, CASE WHEN c.kind = 'group' AND c.name = '' THEN (
      SELECT string_agg(x.principal, ' ' ORDER BY x.principal)
      FROM (SELECT DISTINCT conversation, principal FROM magpie.conversation_members) x
      WHERE x.conversation = c.id) END AS mkey
  FROM magpie.conversations c),
keyed AS (
  SELECT conv.*, CASE WHEN mkey IS NULL THEN NULL
      WHEN row_number() OVER (PARTITION BY mkey ORDER BY created_at, id) = 1 THEN mkey END AS members_key
  FROM conv)
INSERT INTO p_messages.conversations
  (id, created_at, updated_at, created_by, updated_by, rev,
   "kind", "space", "name", "topic", "madeBy", "pair", "membersKey", "archived", "lastSeq", "lastAt")
SELECT id, created_at, coalesce(last_at, created_at), created_by, created_by, 1,
  kind, replace(space_id::text, '-', ''), name, topic, created_by, pair, members_key, archived,
  last_seq, coalesce(last_at, created_at)
FROM keyed`,

	// Members.
	`INSERT INTO p_messages.members (id, created_at, created_by, rev, "conversation", "principal", "joinedAt")
SELECT gen_random_uuid(), coalesce(joined_at, now()), '', 1,
  'conversation://' || replace(conversation::text, '-', ''), principal, joined_at
FROM magpie.conversation_members`,

	// Messages: the thread as a message URI, the attachments kept as they
	// were, their blob ids as references, the mentions as JSON.
	`INSERT INTO p_messages.messages
  (id, created_at, updated_at, created_by, updated_by, rev,
   "conversation", "number", "thread", "author", "body", "attachments", "attach", "mentions",
   "replies", "lastReplyAt", "editedAt", "deleted")
SELECT x.id, x.created_at, coalesce(x.edited_at, x.created_at), x.author, x.author, 1,
  'conversation://' || replace(x.conversation::text, '-', ''),
  x.seq,
  CASE WHEN x.thread IS NULL THEN NULL ELSE 'message://' || replace(x.thread::text, '-', '') END,
  x.author, x.body, x.attachments::jsonb,
  (SELECT coalesce(array_agg('blob://' || (a->>'blob')), ARRAY[]::text[]) FROM jsonb_array_elements(x.attachments) a),
  (SELECT coalesce(jsonb_agg(e), '[]'::jsonb) FROM unnest(x.mentions) e),
  x.replies, x.last_reply_at, x.edited_at, x.deleted
FROM magpie.messages x`,

	// Reactions.
	`INSERT INTO p_messages.reactions (id, created_at, created_by, rev, "message", "emoji", "principal")
SELECT gen_random_uuid(), created_at, principal, 1,
  'message://' || replace(message::text, '-', ''), emoji, principal
FROM magpie.message_reactions`,

	// Reads: one row per person and conversation.
	`INSERT INTO p_messages.reads (id, created_at, created_by, rev, "conversation", "principal", "readSeq")
SELECT gen_random_uuid(), now(), principal, 1,
  'conversation://' || replace(conversation::text, '-', ''), principal, read_seq
FROM magpie.message_reads`,

	// The changes log keeps the old positions.
	`INSERT INTO p_messages.changes (seq, id, created_at, created_by, "conversation", "kind", "message", "principal")
SELECT seq, gen_random_uuid(), at, coalesce(principal, ''),
  replace(conversation::text, '-', ''), kind,
  CASE WHEN message IS NULL THEN NULL ELSE replace(message::text, '-', '') END, principal
FROM magpie.message_changes`,
	`SELECT setval('p_messages.changes__seq',
  coalesce((SELECT max(seq) FROM p_messages.changes), 1),
  (SELECT max(seq) FROM p_messages.changes) IS NOT NULL)`,

	// Each conversation's message counter.
	`INSERT INTO magpie.sequences (app, collection, field, scope_key, value)
SELECT 'messages', 'messages', 'number', 'g:conversation://' || replace(id::text, '-', ''), last_seq
FROM magpie.conversations WHERE last_seq > 0
ON CONFLICT (app, collection, field, scope_key)
DO UPDATE SET value = greatest(magpie.sequences.value, EXCLUDED.value)`,

	// The tables, and the sequence message_changes took its positions from.
	`DROP TABLE magpie.message_changes, magpie.message_reactions, magpie.message_reads,
  magpie.messages, magpie.conversation_members, magpie.conversations`,
	`DROP SEQUENCE magpie.message_change_seq`,
}
