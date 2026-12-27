CREATE TABLE git_recovery (
    task_id text PRIMARY KEY NOT NULL REFERENCES git_preview_tasks(id),
    cursor_json text NOT NULL,
    digest text NOT NULL,
    lease_until timestamptz,
    progressed_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE git_publish_attempts (
    task_id text NOT NULL,
    ordinal integer NOT NULL,
    generation bigint NOT NULL,
    attempt integer NOT NULL,
    knowledge_id text NOT NULL,
    intent_id text NOT NULL,
    status text NOT NULL,
    reason text NOT NULL,
    recorded_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (task_id, ordinal, generation, status),
    FOREIGN KEY (task_id, ordinal) REFERENCES git_publish_results(task_id, ordinal)
);
CREATE INDEX git_tasks_recoverable ON git_preview_tasks (created_at, id) WHERE publication_version=1 AND status IN ('queued','running','processing');
CREATE INDEX git_publications_task_intent ON git_publications (task_id) WHERE intent_id<>'';
ALTER TABLE git_publish_results ADD COLUMN failed_version text NOT NULL DEFAULT '';
DROP INDEX git_publish_results_document;
CREATE UNIQUE INDEX git_publish_results_document ON git_publish_results (knowledge_id, attempt) WHERE intent_id <> '' AND knowledge_id <> '';
CREATE UNIQUE INDEX git_publish_results_active ON git_publish_results (knowledge_id) WHERE intent_id <> '' AND knowledge_id <> '' AND status IN ('submitted','processing','uncertain','queued');
