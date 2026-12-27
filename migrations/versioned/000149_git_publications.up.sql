CREATE TEMP TABLE git_binding_check (
    duplicates bigint CONSTRAINT git_bindings_duplicate CHECK (duplicates = 0)
);
INSERT INTO git_binding_check (duplicates)
SELECT count(*) FROM git_bindings
GROUP BY tenant_id, knowledge_base_id, repo_url, branch, path
HAVING count(*) > 1 LIMIT 1;
DROP TABLE git_binding_check;

CREATE TABLE git_publications (
    tenant_id bigint NOT NULL,
    knowledge_base_id text NOT NULL,
    external_id text NOT NULL CHECK (length(external_id) = 64),
    data_source_id text NOT NULL,
    repo_url text NOT NULL,
    branch text NOT NULL,
    path text NOT NULL,
    knowledge_id text NOT NULL DEFAULT '',
    target_version text NOT NULL DEFAULT '',
    source_url text NOT NULL DEFAULT '',
    file_hash text NOT NULL DEFAULT '',
    published_sha text NOT NULL DEFAULT '',
    intent_id text NOT NULL DEFAULT '',
    task_id text NOT NULL,
    intent_sha text NOT NULL,
    intent_blob text NOT NULL,
    intent_hash text NOT NULL,
    binding_version bigint NOT NULL,
    CHECK (intent_id <> '' OR knowledge_id <> ''),
    PRIMARY KEY (tenant_id, knowledge_base_id, external_id)
);
CREATE INDEX git_publications_source ON git_publications (tenant_id, knowledge_base_id, data_source_id, external_id);

ALTER TABLE git_preview_tasks ADD COLUMN generation bigint NOT NULL DEFAULT 0;
ALTER TABLE git_preview_tasks ADD COLUMN api_key_id bigint NOT NULL DEFAULT 0;
ALTER TABLE git_preview_tasks ADD COLUMN commit_sha text NOT NULL DEFAULT '';
ALTER TABLE git_preview_tasks ADD COLUMN change_count integer NOT NULL DEFAULT 0;
ALTER TABLE git_preview_tasks ADD COLUMN publication_version integer NOT NULL DEFAULT 0;
ALTER TABLE git_preview_tasks ADD COLUMN scope_digest text NOT NULL DEFAULT '';
CREATE TABLE git_publish_results (
    task_id text NOT NULL REFERENCES git_preview_tasks(id),
    ordinal integer NOT NULL,
    path_digest text NOT NULL,
    change_data text NOT NULL,
    change_digest text NOT NULL,
    status text NOT NULL,
    reason text NOT NULL DEFAULT '',
    knowledge_id text NOT NULL DEFAULT '',
    source_url text NOT NULL DEFAULT '',
    published_sha text NOT NULL DEFAULT '',
    intent_id text NOT NULL DEFAULT '',
    external_id text NOT NULL DEFAULT '',
    previous_id text NOT NULL DEFAULT '',
    attempt integer NOT NULL DEFAULT 0,
    chunks_manually_edited boolean NOT NULL DEFAULT false,
    tags_manually_edited boolean NOT NULL DEFAULT false,
    PRIMARY KEY(task_id, ordinal)
);
CREATE INDEX git_publish_results_intent ON git_publish_results (task_id, intent_id);
CREATE UNIQUE INDEX git_publish_results_document ON git_publish_results (knowledge_id) WHERE intent_id <> '' AND knowledge_id <> '';
CREATE UNIQUE INDEX git_publish_results_path ON git_publish_results (task_id, path_digest) WHERE path_digest <> '';
