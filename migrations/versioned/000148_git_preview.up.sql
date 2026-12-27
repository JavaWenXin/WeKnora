CREATE TABLE git_previews (
    id text NOT NULL PRIMARY KEY,
    tenant_id bigint NOT NULL,
    knowledge_base_id text NOT NULL,
    data_source_id text NOT NULL,
    user_id text NOT NULL,
    config_version text NOT NULL,
    binding_version text NOT NULL,
    payload text NOT NULL,
    digest text NOT NULL,
    expires_at timestamptz NOT NULL,
    consumed_at timestamptz
);
CREATE INDEX git_previews_expiry ON git_previews (expires_at) WHERE consumed_at IS NULL;

CREATE TABLE git_preview_tasks (
    id text NOT NULL PRIMARY KEY,
    preview_id text NOT NULL UNIQUE REFERENCES git_previews(id),
    status text NOT NULL,
    confirm_removal boolean NOT NULL,
    created_at timestamptz NOT NULL
);

CREATE TABLE git_bindings (
    tenant_id bigint NOT NULL,
    knowledge_base_id text NOT NULL,
    data_source_id text NOT NULL,
    repo_url text NOT NULL,
    branch text NOT NULL,
    path text NOT NULL,
    knowledge_id text NOT NULL,
    blob_id text NOT NULL,
    processing_version text NOT NULL,
    manually_modified boolean NOT NULL,
    version bigint NOT NULL CHECK (version > 0),
    PRIMARY KEY (tenant_id, knowledge_base_id, knowledge_id)
);
CREATE INDEX git_bindings_source ON git_bindings (tenant_id, knowledge_base_id, data_source_id);
