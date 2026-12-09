-- issuer schema v1: projects, issues, comments, activity, and the
-- token/OAuth tables behind the API and MCP.

CREATE EXTENSION IF NOT EXISTS pg_trgm;

CREATE TABLE users (
    email        text PRIMARY KEY,
    name         text NOT NULL DEFAULT '',
    is_admin     boolean NOT NULL DEFAULT false,
    created_at   timestamptz NOT NULL DEFAULT now(),
    last_seen_at timestamptz NOT NULL DEFAULT now()
);

-- A project is a backlog with its own issue numbers (KEY-12). repos holds
-- normalised git remotes (host/owner/name) so a Claude Code session can find
-- its project from the directory it works in.
CREATE TABLE projects (
    id          bigserial PRIMARY KEY,
    key         text NOT NULL UNIQUE CHECK (key ~ '^[A-Z][A-Z0-9]{1,7}$'),
    name        text NOT NULL,
    description text NOT NULL DEFAULT '',
    repos       text[] NOT NULL DEFAULT '{}',
    next_number integer NOT NULL DEFAULT 1,
    archived    boolean NOT NULL DEFAULT false,
    created_by  text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX projects_repos ON projects USING gin (repos);

CREATE TABLE issues (
    id             bigserial PRIMARY KEY,
    project_id     bigint NOT NULL REFERENCES projects(id),
    number         integer NOT NULL,
    title          text NOT NULL,
    description    text NOT NULL DEFAULT '',
    status         text NOT NULL DEFAULT 'backlog'
                   CHECK (status IN ('triage','backlog','todo','in_progress','in_review','done','canceled')),
    priority       smallint NOT NULL DEFAULT 0 CHECK (priority BETWEEN 0 AND 4), -- 0 none, 1 urgent … 4 low
    assignee       text NOT NULL DEFAULT '',      -- the person who owns it
    delegate       boolean NOT NULL DEFAULT false, -- a Claude Code session may pick it up
    estimate       smallint,
    labels         text[] NOT NULL DEFAULT '{}',
    parent_id      bigint REFERENCES issues(id) ON DELETE SET NULL,
    rank           double precision NOT NULL DEFAULT 0, -- backlog order, low first
    claimed_by     text NOT NULL DEFAULT '',      -- the session working on it
    claimed_at     timestamptz,
    branch         text NOT NULL DEFAULT '',
    created_by     text NOT NULL,
    created_actor  text NOT NULL DEFAULT 'human', -- human | agent | api
    created_client text NOT NULL DEFAULT '',
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now(),
    started_at     timestamptz,
    completed_at   timestamptz,
    search         tsvector,
    UNIQUE (project_id, number)
);

CREATE FUNCTION issues_search_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.search :=
        setweight(to_tsvector('english', coalesce(NEW.title, '')), 'A') ||
        setweight(to_tsvector('english', array_to_string(NEW.labels, ' ')), 'B') ||
        setweight(to_tsvector('english', coalesce(NEW.description, '')), 'C');
    RETURN NEW;
END $$;

CREATE TRIGGER issues_search BEFORE INSERT OR UPDATE ON issues
    FOR EACH ROW EXECUTE FUNCTION issues_search_update();

CREATE INDEX issues_search_idx ON issues USING gin (search);
CREATE INDEX issues_title_trgm ON issues USING gin (title gin_trgm_ops);
CREATE INDEX issues_project_status ON issues (project_id, status, rank);
CREATE INDEX issues_assignee ON issues (assignee) WHERE assignee <> '';
CREATE INDEX issues_parent ON issues (parent_id) WHERE parent_id IS NOT NULL;
CREATE INDEX issues_labels ON issues USING gin (labels);

CREATE TABLE comments (
    id         bigserial PRIMARY KEY,
    issue_id   bigint NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
    author     text NOT NULL,
    actor      text NOT NULL DEFAULT 'human',
    client     text NOT NULL DEFAULT '',
    body       text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX comments_issue ON comments (issue_id, id);

-- One row per changed field, so the issue page can show who (or which
-- session) did what.
CREATE TABLE activity (
    id         bigserial PRIMARY KEY,
    issue_id   bigint NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
    author     text NOT NULL,
    actor      text NOT NULL DEFAULT 'human',
    client     text NOT NULL DEFAULT '',
    field      text NOT NULL,
    old        text NOT NULL DEFAULT '',
    new        text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX activity_issue ON activity (issue_id, id);

-- blocker must be finished before blocked can start.
CREATE TABLE blocks (
    blocker_id bigint NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
    blocked_id bigint NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
    PRIMARY KEY (blocker_id, blocked_id),
    CHECK (blocker_id <> blocked_id)
);
CREATE INDEX blocks_blocked ON blocks (blocked_id);

-- Where the work is: commits, pull requests, branches, other URLs.
CREATE TABLE links (
    id         bigserial PRIMARY KEY,
    issue_id   bigint NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
    kind       text NOT NULL CHECK (kind IN ('commit','pr','branch','url')),
    ref        text NOT NULL,
    title      text NOT NULL DEFAULT '',
    author     text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (issue_id, kind, ref)
);

-- OAuth clients for MCP: registered dynamically (DCR) or by metadata URL (CIMD).
CREATE TABLE oauth_clients (
    client_id     text PRIMARY KEY,
    client_name   text NOT NULL DEFAULT '',
    redirect_uris text[] NOT NULL,
    kind          text NOT NULL,   -- dcr | cimd
    created_at    timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE oauth_codes (
    code_hash    bytea PRIMARY KEY,
    client_id    text NOT NULL,
    user_email   text NOT NULL,
    redirect_uri text NOT NULL,
    challenge    text NOT NULL,
    scope        text NOT NULL,
    expires_at   timestamptz NOT NULL,
    used_at      timestamptz
);

-- access / refresh (OAuth, for MCP clients) and pat (personal API tokens).
-- Only hashes are stored.
CREATE TABLE tokens (
    token_hash   bytea PRIMARY KEY,
    kind         text NOT NULL CHECK (kind IN ('access','refresh','pat')),
    user_email   text NOT NULL,
    client_id    text NOT NULL DEFAULT '',
    client_name  text NOT NULL DEFAULT '',
    name         text NOT NULL DEFAULT '',
    scope        text NOT NULL,
    family       uuid,             -- refresh rotation family; revoke all on reuse
    created_at   timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz,
    last_used_at timestamptz,
    revoked_at   timestamptz
);

CREATE INDEX tokens_user ON tokens (user_email, kind);
CREATE INDEX tokens_family ON tokens (family);
