-- The messages app keeps its rows in collections now. A database that still
-- holds rows in its old tables waits for pg/messagesmove at start, which
-- moves them and drops the tables; an empty one drops them here.

DO $$
BEGIN
  IF to_regclass('magpie.conversations') IS NOT NULL
     AND NOT EXISTS (SELECT 1 FROM magpie.conversations)
     AND NOT EXISTS (SELECT 1 FROM magpie.messages) THEN
    DROP TABLE magpie.message_changes, magpie.message_reactions, magpie.message_reads,
      magpie.messages, magpie.conversation_members, magpie.conversations;
    DROP SEQUENCE IF EXISTS magpie.message_change_seq;
  END IF;
END $$;
