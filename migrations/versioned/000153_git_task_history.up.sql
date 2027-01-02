ALTER TABLE git_preview_tasks ADD COLUMN finished_at timestamptz;
ALTER TABLE git_preview_tasks ADD COLUMN trigger_type text NOT NULL DEFAULT '';
ALTER TABLE git_preview_tasks ADD COLUMN authorized_by text NOT NULL DEFAULT '';
ALTER TABLE git_preview_tasks ADD COLUMN from_sha text NOT NULL DEFAULT '';
CREATE INDEX git_history_source ON git_previews (tenant_id, knowledge_base_id, data_source_id, user_id, consumed_at);
CREATE INDEX git_history_publication ON git_publications (task_id);
CREATE INDEX git_history_expiry ON git_preview_tasks ((COALESCE(finished_at, created_at))) WHERE status IN ('completed','failed','partial');
CREATE TABLE git_retired_publications (
    tenant_id bigint NOT NULL,
    knowledge_base_id text NOT NULL,
    data_source_id text NOT NULL,
    retired_count bigint NOT NULL,
    PRIMARY KEY (tenant_id, knowledge_base_id, data_source_id)
);
