CREATE TABLE git_disable_items (
    task_id text NOT NULL REFERENCES git_preview_tasks(id),
    ordinal integer NOT NULL,
    path text NOT NULL,
    external_id text NOT NULL,
    knowledge_id text NOT NULL,
    binding_version bigint NOT NULL CHECK (binding_version > 0),
    target_version text NOT NULL,
    published_sha text NOT NULL,
    status text NOT NULL,
    reason text NOT NULL DEFAULT '',
    disabled_at timestamptz,
    PRIMARY KEY (task_id, ordinal),
    UNIQUE (task_id, external_id)
);
CREATE UNIQUE INDEX git_disable_active ON git_disable_items (knowledge_id)
    WHERE status IN ('queued','processing','verifying','disabled','restoring');
ALTER TABLE git_publications ADD COLUMN disabled_task_id text NOT NULL DEFAULT '';
