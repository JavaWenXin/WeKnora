CREATE TABLE IF NOT EXISTS git_disable_downgrade_check (remaining bigint NOT NULL CHECK (remaining = 0));
INSERT INTO git_disable_downgrade_check SELECT count(*) FROM git_disable_items;
DROP TABLE git_disable_downgrade_check;
DROP TABLE git_disable_items;
ALTER TABLE git_publications DROP COLUMN disabled_task_id;
