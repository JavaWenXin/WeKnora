DROP TABLE git_publish_results;
ALTER TABLE git_preview_tasks DROP COLUMN commit_sha;
ALTER TABLE git_preview_tasks DROP COLUMN change_count;
ALTER TABLE git_preview_tasks DROP COLUMN publication_version;
ALTER TABLE git_preview_tasks DROP COLUMN scope_digest;
ALTER TABLE git_preview_tasks DROP COLUMN api_key_id;
ALTER TABLE git_preview_tasks DROP COLUMN generation;
DROP TABLE git_publications;
