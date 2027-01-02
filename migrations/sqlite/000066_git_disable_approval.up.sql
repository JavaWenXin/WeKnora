ALTER TABLE git_publications ADD COLUMN disable_approval_pending boolean NOT NULL DEFAULT false;

UPDATE git_publications SET disable_approval_pending = true
WHERE knowledge_id <> '' AND disabled_task_id = '' AND EXISTS (
    SELECT 1 FROM git_publish_results r
    JOIN git_preview_tasks t ON t.id = r.task_id
    JOIN git_previews p ON p.id = t.preview_id
    WHERE p.tenant_id = git_publications.tenant_id
      AND p.knowledge_base_id = git_publications.knowledge_base_id
      AND p.data_source_id = git_publications.data_source_id
      AND r.knowledge_id = git_publications.knowledge_id
      AND r.published_sha = git_publications.published_sha
      AND r.reason = 'approval_required' AND r.status = 'skipped'
);
