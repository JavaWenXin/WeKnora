CREATE TEMP TABLE git_approval_downgrade_check (remaining bigint NOT NULL CHECK (remaining = 0));
INSERT INTO git_approval_downgrade_check SELECT count(*) FROM git_publications WHERE disable_approval_pending;
DROP TABLE git_approval_downgrade_check;
ALTER TABLE git_publications DROP COLUMN disable_approval_pending;
