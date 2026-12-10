-- Tags (labels in the API): colours, renames and merges per project, and
-- which tags an agent's sync put on an issue, so a re-sync merges with the
-- tags people added instead of replacing them.
ALTER TABLE issues ADD COLUMN synced_labels text[] NOT NULL DEFAULT '{}';
UPDATE issues SET synced_labels = labels WHERE external_ref <> '';

CREATE TABLE project_labels (
    project_id bigint NOT NULL REFERENCES projects(id),
    name       text NOT NULL,
    color      text NOT NULL DEFAULT '',
    PRIMARY KEY (project_id, name)
);

-- A renamed or merged tag: alias is rewritten to name wherever tags come in
-- (sync, create, update), so an agent still sending the old name lands on
-- the new one.
CREATE TABLE label_aliases (
    project_id bigint NOT NULL REFERENCES projects(id),
    alias      text NOT NULL,
    name       text NOT NULL,
    PRIMARY KEY (project_id, alias)
);
