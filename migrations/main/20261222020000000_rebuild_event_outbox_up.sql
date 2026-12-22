-- The event outbox moves to the table of go-x outbox (outbox.Schema, v0.4.0).
-- Every row keeps its id: pending events are published with the id that
-- earlier attempts used, so the bus still drops a repeated one, and failed
-- events stay as dead ones.
--
-- The relay publishes in the order of created_at, then rowid; the old table
-- was read in the order of seq. occurred_at is taken before the write lock, so
-- it can run slightly against seq: a pending row gets the earliest time of the
-- pending rows from it on, which never puts it behind a later row. The event's
-- own time is in the payload and stays as it was.
CREATE TABLE event_outbox_new (
    id              TEXT    PRIMARY KEY,
    subject         TEXT    NOT NULL,
    type            TEXT    NOT NULL DEFAULT '',
    headers         TEXT    NOT NULL DEFAULT '{}',
    payload         BLOB    NOT NULL,
    created_at      INTEGER NOT NULL,
    next_attempt_at INTEGER NOT NULL,
    attempts        INTEGER NOT NULL DEFAULT 0,
    last_error      TEXT    NOT NULL DEFAULT '',
    published_at    INTEGER,
    dead_at         INTEGER
) STRICT;

INSERT INTO event_outbox_new (id, subject, type, payload, created_at, next_attempt_at, attempts, last_error, published_at, dead_at)
    SELECT id, subject, type, CAST(payload AS BLOB),
        CASE WHEN published_at IS NULL AND failed_at IS NULL
            THEN min(occurred_at) OVER (PARTITION BY published_at IS NULL AND failed_at IS NULL
                ORDER BY seq ROWS BETWEEN CURRENT ROW AND UNBOUNDED FOLLOWING)
            ELSE occurred_at END,
        next_attempt, attempts, coalesce(last_error, ''), published_at,
        CASE WHEN published_at IS NULL THEN failed_at END
    FROM event_outbox ORDER BY seq;

DROP TABLE event_outbox;
ALTER TABLE event_outbox_new RENAME TO event_outbox;

CREATE INDEX event_outbox_pending ON event_outbox (created_at)
    WHERE published_at IS NULL AND dead_at IS NULL;
CREATE INDEX event_outbox_failing ON event_outbox (created_at)
    WHERE published_at IS NULL AND last_error <> '';
CREATE INDEX event_outbox_published ON event_outbox (published_at)
    WHERE published_at IS NOT NULL;
CREATE INDEX event_outbox_dead ON event_outbox (dead_at)
    WHERE dead_at IS NOT NULL;
CREATE INDEX event_outbox_settled ON event_outbox (COALESCE(published_at, dead_at))
    WHERE published_at IS NOT NULL OR dead_at IS NOT NULL;
