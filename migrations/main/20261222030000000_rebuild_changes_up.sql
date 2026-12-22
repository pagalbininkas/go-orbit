-- The change feed moves to the table of go-x changefeed (changefeed.Schema,
-- v0.2.1): kind is now type, and scope replaces owner_id and visibility. scope
-- is empty for a change that everyone is told about, else the id of the only
-- user who is (users an item mentions are told as well).
--
-- Sequence numbers and the AUTOINCREMENT counter stay: open tabs resume from
-- the number they saw last, and a pruned number is never used again.
CREATE TABLE changes_new (
    seq     INTEGER PRIMARY KEY AUTOINCREMENT,
    at      INTEGER NOT NULL,
    scope   TEXT    NOT NULL DEFAULT '',
    type    TEXT    NOT NULL,
    id      TEXT    NOT NULL,
    action  TEXT    NOT NULL,
    version INTEGER NOT NULL DEFAULT 0
) STRICT;

INSERT INTO changes_new (seq, at, scope, type, id, action)
    SELECT seq, at, CASE WHEN visibility = 'household' THEN '' ELSE coalesce(owner_id, '') END, kind, id, action
    FROM changes ORDER BY seq;

DELETE FROM sqlite_sequence WHERE name = 'changes_new';
INSERT INTO sqlite_sequence (name, seq)
    SELECT 'changes_new', seq FROM sqlite_sequence WHERE name = 'changes';

DROP TABLE changes;
ALTER TABLE changes_new RENAME TO changes;
