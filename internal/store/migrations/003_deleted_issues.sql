-- Deleted issues leave a tombstone. The issue row goes (with its comments,
-- links and activity); the tombstone keeps the id, the agent's ref and what
-- the issue said, so a later sync from the agent does not bring the issue
-- back and the agent is told to drop it from its own list.
CREATE TABLE deleted_issues (
    id           bigserial PRIMARY KEY,
    project_id   bigint NOT NULL REFERENCES projects(id),
    number       integer NOT NULL,
    title        text NOT NULL,
    description  text NOT NULL DEFAULT '',
    status       text NOT NULL,
    external_ref text NOT NULL DEFAULT '',
    agent        text NOT NULL DEFAULT '',
    reason       text NOT NULL DEFAULT '',
    deleted_by   text NOT NULL,
    deleted_at   timestamptz NOT NULL DEFAULT now(),
    UNIQUE (project_id, number)
);
CREATE INDEX deleted_issues_ref ON deleted_issues (project_id, external_ref) WHERE external_ref <> '';
