-- Agents that registered themselves, and backlog sync from their own lists.

-- An agent is a Claude Code session's standing identity in a repository
-- (e.g. "mesangebleue" for the session that owns the platform repository).
-- It registers with its project and repository; issues can be addressed to it.
CREATE TABLE agents (
    id            bigserial PRIMARY KEY,
    name          text NOT NULL UNIQUE CHECK (name ~ '^[a-z0-9][a-z0-9._-]{0,39}$'),
    project_id    bigint NOT NULL REFERENCES projects(id),
    repo          text NOT NULL DEFAULT '',
    description   text NOT NULL DEFAULT '',
    owner         text NOT NULL,                 -- who signed in when it registered
    client        text NOT NULL DEFAULT '',
    registered_at timestamptz NOT NULL DEFAULT now(),
    last_seen_at  timestamptz NOT NULL DEFAULT now(),
    last_sync_at  timestamptz
);

-- external_ref ties an issue to an item in an agent's own backlog (a line in
-- BACKLOG.md, a TODO id, an AGENT-COLLAB entry) so a repeated sync updates
-- instead of duplicating. agent is the registered agent the issue belongs to.
ALTER TABLE issues ADD COLUMN external_ref text NOT NULL DEFAULT '';
ALTER TABLE issues ADD COLUMN agent text NOT NULL DEFAULT '';
CREATE UNIQUE INDEX issues_external_ref ON issues (project_id, external_ref) WHERE external_ref <> '';
CREATE INDEX issues_agent ON issues (agent) WHERE agent <> '';
