-- Phase-2 manager hot paths. These indexes support predicates that previously could not use the existing
-- leading-key indexes; all are additive and safe to create on a live schema (each migration runs in its own
-- transaction, so a failed build rolls the creation back).

-- NodeSessions asks for recent starts, live creation ids, and recently updated rows with a user/exit stop marker
-- in one OR predicate. The started_at index covers only the first branch; the other two forced a scan of every
-- session the machine had ever kept.
CREATE INDEX IF NOT EXISTS node_sessions_creation_recovery
    ON node_sessions (machine_id) WHERE creation_id <> '';
CREATE INDEX IF NOT EXISTS node_sessions_updated
    ON node_sessions (machine_id, updated_at);

-- Model-pick and session lookup can name a logical session without its machine. The primary key leads with
-- machine_id, so a session-only lookup otherwise read every logical conversation. Deleted rows are never returned
-- by these reads.
CREATE INDEX IF NOT EXISTS logical_conversations_session
    ON logical_conversations (session_id) WHERE deleted_at IS NULL;

-- The logical sweep only has work for segments whose retirement is still pending. The partial index lets its
-- existence check skip the much larger set of settled segments.
CREATE INDEX IF NOT EXISTS conversation_segments_close_pending
    ON conversation_segments (logical_machine, logical_session) WHERE close_pending;

-- Started plan lookups by execution binding, automatic-start failure, and write scope all contain a task object
-- inside the JSONB array. jsonb_path_ops supports the containment predicates used by those reads without
-- detoasting and scanning every started plan.
CREATE INDEX IF NOT EXISTS task_plans_tasks_containment
    ON task_plans USING gin (tasks jsonb_path_ops);
