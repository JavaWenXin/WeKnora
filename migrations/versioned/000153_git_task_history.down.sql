DROP INDEX git_history_publication;
DROP TABLE git_retired_publications;
DROP INDEX git_history_expiry;
DROP INDEX git_history_source;
ALTER TABLE git_preview_tasks DROP COLUMN from_sha;
ALTER TABLE git_preview_tasks DROP COLUMN authorized_by;
ALTER TABLE git_preview_tasks DROP COLUMN trigger_type;
ALTER TABLE git_preview_tasks DROP COLUMN finished_at;
