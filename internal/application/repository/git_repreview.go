package repository

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

const gitExpiredNativeFailure = `r.status='failed' AND r.reason IN ('native_failed','preview_required','submission_failed','invalid_content')
 AND r.intent_id<>'' AND r.failed_version<>'' AND r.attempt>0
 AND EXISTS (SELECT 1 FROM git_publish_results lost WHERE lost.task_id=r.task_id AND lost.status='failed' AND lost.reason='preview_required')`

func gitPreviewDocuments(ctx context.Context, tx *gorm.DB, ds *types.DataSource, bindings []types.GitBinding) (types.GitDocuments, error) {
	docs, err := gitDocuments(tx, ds.TenantID, ds.KnowledgeBaseID, preserveGitTags(ds))
	if err != nil || len(docs.External) == 0 {
		return docs, err
	}
	if preserveGitTags(ds) {
		byPath := make(map[string]*types.GitBinding, len(bindings))
		for i := range bindings {
			b := &bindings[i]
			if b.Owned {
				b.FingerprintVerified = false
				byPath[b.Path] = b
			}
		}
		scope := &types.GitPreview{TenantID: ds.TenantID, KnowledgeBaseID: ds.KnowledgeBaseID, DataSourceID: ds.ID}
		if err := verifiedGitPublications(tx, scope, func(name, sha string, version uint64) error {
			if b := byPath[name]; b != nil && b.PublishedSHA == sha && b.Version == version {
				b.FingerprintVerified = true
			}
			return nil
		}); err != nil {
			return docs, err
		}
		latest := tx.Table("git_preview_tasks t").Select("t.id").Joins("JOIN git_previews p ON p.id=t.preview_id").Where("p.tenant_id=? AND p.knowledge_base_id=? AND p.data_source_id=? AND t.publication_version=1", ds.TenantID, ds.KnowledgeBaseID, ds.ID).Order("t.created_at DESC,t.id DESC").Limit(1)
		var ids []string
		if err := tx.Table("git_publish_results").Where("task_id IN (?) AND reason='approval_required' AND knowledge_id<>''", latest).Pluck("knowledge_id", &ids).Error; err != nil {
			return docs, err
		}
		docs.PendingApproval = make(map[string]bool, len(ids))
		for _, id := range ids {
			docs.PendingApproval[id] = true
		}
	}
	user := types.CallerFromContext(ctx).UserID
	var candidates []struct{ TaskID, KnowledgeID, ExternalID string }
	err = tx.Table("git_publish_results r").Select("r.task_id,r.knowledge_id,r.external_id").
		Joins("JOIN git_preview_tasks t ON t.id=r.task_id").
		Joins("JOIN git_previews p ON p.id=t.preview_id").
		Joins("JOIN knowledges k ON k.id=r.knowledge_id AND k.tenant_id=p.tenant_id AND k.knowledge_base_id=p.knowledge_base_id AND k.deleted_at IS NULL").
		Where("p.tenant_id=? AND p.knowledge_base_id=? AND p.data_source_id=? AND p.user_id=? AND "+gitExpiredNativeFailure, ds.TenantID, ds.KnowledgeBaseID, ds.ID, user).
		Where(`NOT EXISTS (SELECT 1 FROM git_publish_results newer WHERE newer.knowledge_id=r.knowledge_id
 AND newer.knowledge_id<>'' AND newer.intent_id<>'' AND newer.attempt>r.attempt)`).
		Limit(types.GitPreviewEntryLimit + 1).Find(&candidates).Error
	if err != nil {
		return docs, err
	}
	if len(candidates) > types.GitPreviewEntryLimit {
		return docs, types.ErrGitPreviewInvalid
	}
	evidence := newGitRetryEvidence(bindings, docs)
	docs.Recoveries = make(map[string]types.GitPublishResult)
	for _, candidate := range candidates {
		doc, ok := docs.ByID[candidate.KnowledgeID]
		if !ok || doc.SourceID != ds.ID || doc.ExternalID != candidate.ExternalID {
			continue
		}
		origin, old, err := gitRecoveryRecord(tx, ds, user, candidate.TaskID, doc.Path, nil)
		if err != nil || old.KnowledgeID != candidate.KnowledgeID {
			continue
		}
		if _, _, err := checkGitRetry(tx, ds, origin, old, evidence); err == nil {
			docs.Recoveries[old.Path] = old
		}
	}
	return docs, nil
}

// 新确认只继承旧任务中能够核验的失败目标，旧提交不再用于读取文件。
func gitRecoveryOrigin(tx *gorm.DB, ds *types.DataSource, user, taskID, name string) (*gitAuthorization, types.GitPublishResult, error) {
	return gitHistoryAuth(nil).origin(tx, ds, user, taskID, name)
}

type gitHistoryAuth map[string]struct {
	auth *gitAuthorization
	err  error
}

func (cache gitHistoryAuth) origin(tx *gorm.DB, ds *types.DataSource, user, taskID, name string) (*gitAuthorization, types.GitPublishResult, error) {
	origin, old, err := gitRecoveryRecord(tx, ds, user, taskID, name, cache)
	if err != nil {
		return nil, old, err
	}
	// 只用最近的失败版本核对目标，祖先任务仍须满足原授权与来源约束。
	seen := map[string]bool{taskID: true}
	for parent := old.RecoveryTaskID; parent != ""; {
		if seen[parent] {
			return nil, old, types.ErrGitClaimInvalid
		}
		seen[parent] = true
		_, prior, err := gitRecoveryRecord(tx, ds, user, parent, name, cache)
		if err != nil {
			return nil, old, err
		}
		if prior.ExternalID != old.ExternalID || prior.BindingVersion != old.BindingVersion || prior.PreviousID != old.PreviousID {
			return nil, old, types.ErrGitClaimInvalid
		}
		parent = prior.RecoveryTaskID
	}
	return origin, old, nil
}

func gitRecoveryRecord(tx *gorm.DB, ds *types.DataSource, user, taskID, name string, cache gitHistoryAuth) (*gitAuthorization, types.GitPublishResult, error) {
	var old types.GitPublishResult
	entry, ok := cache[taskID]
	if !ok {
		entry.auth, entry.err = authorizeGitTask(tx.Statement.Context, tx, ds, taskID)
		if cache != nil {
			cache[taskID] = entry
		}
	}
	origin, err := entry.auth, entry.err
	if err != nil {
		return nil, old, err
	}
	if origin.UserID != user || (origin.task.Status != "partial" && origin.task.Status != "failed") {
		return nil, old, types.ErrGitClaimInvalid
	}
	change, ordinal, err := origin.change(tx, name)
	if err != nil {
		return nil, old, err
	}
	err = tx.Table("git_publish_results r").Select("r.*").Where("r.task_id=? AND r.ordinal=? AND "+gitExpiredNativeFailure, taskID, ordinal).Where(`EXISTS (SELECT 1 FROM git_publish_attempts f WHERE f.task_id=r.task_id AND f.ordinal=r.ordinal AND f.intent_id=r.intent_id AND f.attempt=r.attempt AND f.knowledge_id=r.knowledge_id AND f.status='failed' AND f.reason='native_failed' AND f.generation BETWEEN 1 AND ?)`, origin.task.Generation).Take(&old).Error
	if err != nil {
		return nil, old, err
	}
	old.GitChange = change
	old.Reason = "native_failed"
	return origin, old, nil
}

func gitRecoveryTarget(tx *gorm.DB, ds *types.DataSource, a *gitAuthorization, b types.GitBinding, docs types.GitDocuments, c types.GitChange, lock bool) (types.GitPublishResult, error) {
	origin, old, err := gitRecoveryRecord(tx, ds, a.UserID, c.RecoveryTaskID, c.Path, nil)
	if err != nil {
		return old, err
	}
	if c.RecoveryTaskID == a.task.ID || c.BindingVersion != old.BindingVersion || docs.Hashes[c.FileHash] || c.BlobID == old.BlobID && c.FileHash != old.FileHash {
		return old, types.ErrGitClaimInvalid
	}
	evidence := newGitRetryEvidence([]types.GitBinding{b}, docs)
	evidence.lock = lock
	_, _, err = checkGitRetry(tx, ds, origin, old, evidence)
	return old, err
}
