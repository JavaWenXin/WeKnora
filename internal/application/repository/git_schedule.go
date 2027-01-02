package repository

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/Tencent/WeKnora/internal/datasource"
	gitrepo "github.com/Tencent/WeKnora/internal/datasource/connector/git_repo"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/utils"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (r *DataSourceRepository) CheckGitActor(ctx context.Context, ds *types.DataSource, user string, key uint64) error {
	p := &types.GitPreview{TenantID: ds.TenantID, UserID: user, ConfigVersion: gitrepo.ConfigVersion(ds, utils.GetMaxFileSize())}
	return authorizeGitActor(ctx, r.db.WithContext(ctx), ds, p, key)
}

func (r *DataSourceRepository) GitScheduleCaller(ctx context.Context, ds *types.DataSource, user string) (types.Caller, error) {
	member, err := NewTenantMemberRepository(r.db).Get(ctx, user, ds.TenantID)
	if err != nil {
		return types.Caller{}, err
	}
	if member == nil || member.Status != types.TenantMemberStatusActive || !member.Role.HasPermission(types.TenantRoleAdmin) {
		return types.Caller{}, ErrGitAuthorization
	}
	return types.Caller{TenantID: member.TenantID, UserID: member.UserID, Role: member.Role}, nil
}

func scheduleGitRetry(st *types.GitCheckState, now time.Time, retry types.GitRetry) string {
	delays := [...]time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute}
	if st.Retry != nil {
		retry.Count = st.Retry.Count
	}
	if retry.Count < 0 || retry.Count >= len(delays) {
		st.Retry = nil
		return "git_retry_exhausted"
	}
	retry.At = now.UTC().Add(delays[retry.Count])
	retry.Count++
	st.Retry = &retry
	return "git_retry_pending"
}

const GitCheckTimeout = 5 * time.Minute

func saveGitCheck(tx *gorm.DB, ds *types.DataSource, state types.GitCheckState) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return gitCAS(tx.Model(&types.DataSource{}).Where("id=? AND tenant_id=? AND type=?", ds.ID, ds.TenantID, types.ConnectorTypeGitRepo).UpdateColumns(map[string]any{"last_sync_result": types.JSON(data), "status": ds.Status, "error_message": ds.ErrorMessage}))
}

// Reserve across replicas, including the asynchronous publication phase. Never hold row locks during Git I/O.
func (r *DataSourceRepository) ReserveGitChecks(ctx context.Context, now time.Time, manual string, force bool) ([]types.GitCheck, error) {
	var checks []types.GitCheck
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := gitWriteLock(tx, manual); err != nil {
			return err
		}
		var sources []types.DataSource
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("type=?", types.ConnectorTypeGitRepo).Order("id").Find(&sources).Error; err != nil {
			return err
		}
		if len(sources) == 0 {
			return nil
		}
		var active []struct{ DataSourceID, Status, ConfigVersion string }
		if err := tx.Table("git_preview_tasks t").Joins("JOIN git_previews p ON p.id=t.preview_id").Where(`t.status IN ('queued','running','processing') OR (t.status IN ('partial','failed') AND EXISTS (SELECT 1 FROM git_publications gp WHERE gp.task_id=t.id AND ` + pendingGitClaim(tx) + `))`).Distinct("p.data_source_id,t.status,p.config_version").Find(&active).Error; err != nil {
			return err
		}
		versions := make(map[string]string, len(sources))
		for i := range sources {
			ds := &sources[i]
			versions[ds.ID] = gitrepo.ConfigVersion(ds, utils.GetMaxFileSize())
		}
		busy := map[string]bool{}
		for _, task := range active {
			// 已变更授权或配置的旧任务无法续租，保留原路径占用供冲突检查。
			if (task.Status == "failed" || task.Status == "partial") && task.ConfigVersion != versions[task.DataSourceID] {
				continue
			}
			busy[task.DataSourceID] = true
		}
		states := make([]types.GitCheckState, len(sources))
		for i, ds := range sources {
			st := &states[i]
			if len(ds.LastSyncResult) > 0 && json.Unmarshal(ds.LastSyncResult, st) != nil {
				continue
			}
			if st.Lease != "" && now.Before(st.CheckedAt.Add(GitCheckTimeout)) {
				busy[ds.ID] = true
			}
		}
		for i, ds := range sources {
			st := states[i]
			old := st
			if !busy[ds.ID] && st.Lease != "" {
				st.Lease = ""
				st.Pending = true
				st.Status = "failed"
			}
			if !busy[ds.ID] && st.Status == "publishing" {
				var task types.GitPreviewTask
				if err := tx.Select("status").Where("id=?", st.TaskID).Find(&task).Error; err != nil {
					return err
				}
				st.Status = "failed"
				if task.Status == "completed" {
					st.Status = "completed"
				}
			}
			var cfg types.DataSourceConfig
			if ds.ErrorMessage == GitAuthorizationFailed || json.Unmarshal(ds.Config, &cfg) != nil {
				continue
			}
			if retry := st.Retry; retry != nil && retry.TaskID != "" && !busy[ds.ID] {
				if retry.Version != versions[ds.ID] {
					st.Retry = nil
					ds.ErrorMessage = ""
				} else if manual == "" && len(busy) < 2 && !now.Before(retry.At) {
					var task *types.GitPreviewTask
					err := tx.Transaction(func(batch *gorm.DB) error {
						var err error
						task, err = reserveGitRetry(ctx, batch, &ds, retry)
						return err
					})
					if errors.Is(err, ErrGitAuthorization) {
						if err := pauseGitSource(tx, &ds); err != nil {
							return err
						}
						continue
					}
					if err != nil && !errors.Is(err, types.ErrGitClaimInvalid) && !errors.Is(err, types.ErrGitPreviewInvalid) && !errors.Is(err, datasource.ErrDataSourceNotFound) {
						return err
					}
					if task == nil {
						st.Retry = nil
						ds.ErrorMessage = "git_check_failed"
					} else {
						busy[ds.ID] = true
						st.Status = "publishing"
						ds.ErrorMessage = ""
						st.TaskID = task.ID
						checks = append(checks, types.GitCheck{Publication: task})
					}
				}
				if old != st {
					if err := saveGitCheck(tx, &ds, st); err != nil {
						return err
					}
					old = st
				}
			}
			policy := cfg.GitSync
			if policy == nil && manual != ds.ID && st.PendingUser == "" && (st.Retry == nil || st.Retry.TaskID != "" || st.Retry.User == "") {
				continue
			}
			since := st.CheckedAt
			if ds.UpdatedAt.After(since) {
				since = ds.UpdatedAt
			}
			if manual == ds.ID {
				st.Pending = true
				st.Reconcile = st.Reconcile || force
				st.PendingUser = types.CallerFromContext(ctx).UserID
				key, _ := types.TenantAPIKeyScopeFromContext(ctx)
				st.PendingKey = key.KeyID
			} else if ds.Status != types.DataSourceStatusActive && st.PendingUser == "" {
				st.Pending = false
			} else if manual == "" && policy != nil && policy.Mode == "automatic" && st.Retry == nil && datasource.GitScheduleDue(policy.Schedule, since, now) {
				st.Pending = true
			}
			retry := st.Retry
			if retry != nil && (retry.Version != versions[ds.ID] || ds.Status != types.DataSourceStatusActive && retry.User == "") {
				ds.ErrorMessage = ""
				st.Retry = nil
				retry = nil
			}
			requested := manual == ds.ID || manual == "" && st.Pending
			if retry != nil && retry.TaskID != "" {
				requested = false
			} else if retry != nil && manual == "" {
				requested = !now.Before(retry.At)
			}
			if requested && !busy[ds.ID] && len(busy) < 2 {
				st.Trigger = "system"
				user, key := st.PendingUser, st.PendingKey
				target := ""
				if retry != nil && manual == "" {
					user, key, target = retry.User, retry.Key, retry.Target
				} else {
					st.Pending = false
					st.PendingUser, st.PendingKey = "", 0
					st.Retry = nil
				}
				if user != "" {
					st.Trigger = "manual"
				}

				st.PreviewID = ""
				st.AuthorizedBy = user
				if policy != nil {
					st.AuthorizedBy = policy.AuthorizedBy
				}
				st.CheckedAt = now.UTC()
				st.Lease = uuid.NewString()
				if st.Status != "completed" || st.Reconcile {
					st.Version = ""
				}
				if st.Retry == nil {
					st.Reconcile = false
				}
				st.Status = "checking"
				busy[ds.ID] = true
				checks = append(checks, types.GitCheck{Target: target, Source: ds, State: st, User: user, Key: key})
			}
			if old != st {
				if err := saveGitCheck(tx, &ds, st); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return checks, err
}

func (r *DataSourceRepository) FinishGitCheck(ctx context.Context, check types.GitCheck, reason string) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := gitWriteLock(tx, check.Source.ID); err != nil {
			return err
		}
		var ds types.DataSource
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=? AND tenant_id=? AND type=?", check.Source.ID, check.Source.TenantID, types.ConnectorTypeGitRepo).Take(&ds).Error; err != nil {
			return err
		}
		var current types.GitCheckState
		if json.Unmarshal(ds.LastSyncResult, &current) != nil || current.Lease != check.State.Lease {
			return types.ErrGitClaimInvalid
		}
		st := check.State
		st.Lease = ""
		st.Reconcile = current.Reconcile
		st.Pending, st.PendingUser, st.PendingKey = current.Pending, current.PendingUser, current.PendingKey
		if reason != "" {
			st.Status = "failed"
		}
		if reason == "git_retry_pending" && ds.UpdatedAt.Equal(check.Source.UpdatedAt) {
			reason = scheduleGitRetry(&st, st.CheckedAt, types.GitRetry{User: check.User, Key: check.Key, Target: check.Target, Version: gitrepo.ConfigVersion(&ds, utils.GetMaxFileSize())})
		} else {
			st.Retry = nil
		}
		if current.Retry != nil && current.Retry.TaskID != "" && current.Retry.TaskID == st.TaskID {
			st.Retry = current.Retry
			reason = ds.ErrorMessage
			st.Status = current.Status
		}
		if ds.UpdatedAt.Equal(check.Source.UpdatedAt) {
			ds.ErrorMessage = reason
			if reason == GitAuthorizationFailed {
				return pauseGitSource(tx, &ds)
			}
		}
		return saveGitCheck(tx, &ds, st)
	})
}

func recordGitSyncSuccess(tx *gorm.DB, id string) error {
	source := tx.Table("git_previews p").Select("p.data_source_id").Joins("JOIN git_preview_tasks t ON t.preview_id=p.id").Where("t.id=? AND t.publication_version=1", id)
	return tx.Model(&types.DataSource{}).Where("type=? AND id IN (?)", types.ConnectorTypeGitRepo, source).UpdateColumn("last_sync_at", time.Now().UTC()).Error
}

func pauseGitTask(tx *gorm.DB, id string) error {
	p, t, err := gitTaskHeader(tx.Where("t.id=?", id))
	if err != nil {
		return err
	}
	var ds types.DataSource
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=? AND tenant_id=?", p.DataSourceID, p.TenantID).Take(&ds).Error; err != nil {
		return err
	}
	if p.ConfigVersion != gitrepo.ConfigVersion(&ds, utils.GetMaxFileSize()) {
		return nil
	}
	if err := releaseUnwrittenGitClaims(tx, &gitAuthorization{p, t}); err != nil {
		return err
	}
	return pauseGitSource(tx, &ds)
}

func (r *DataSourceRepository) PauseGitAccess(ctx context.Context, source *types.DataSource) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		ds, err := lockGitPublication(tx, source.TenantID, source.KnowledgeBaseID, source.ID)
		if err != nil {
			return err
		}
		if !ds.UpdatedAt.Equal(source.UpdatedAt) || string(ds.Config) != string(source.Config) {
			return types.ErrGitClaimInvalid
		}
		return pauseGitSource(tx, ds)
	})
}

func pauseGitSource(tx *gorm.DB, ds *types.DataSource) error {
	ds.Status = types.DataSourceStatusPaused
	ds.ErrorMessage = GitAuthorizationFailed
	var st types.GitCheckState
	if len(ds.LastSyncResult) > 0 && json.Unmarshal(ds.LastSyncResult, &st) != nil {
		return types.ErrGitClaimInvalid
	}
	st.Status = "failed"
	st.Retry = nil
	st.Pending = false
	st.Reconcile = false
	st.PendingUser = ""
	st.PendingKey = 0
	st.Lease = ""
	return saveGitCheck(tx, ds, st)
}
