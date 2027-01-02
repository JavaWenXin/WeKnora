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
		return types.GitRetryExhausted
	}
	retry.At = now.UTC().Add(delays[retry.Count])
	retry.Count++
	st.Retry = &retry
	return types.GitRetryPending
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
func (r *DataSourceRepository) ReserveGitChecks(ctx context.Context, now time.Time, manualSourceID string, forceReconcile bool) ([]types.GitCheck, error) {
	var checks []types.GitCheck
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		capacity, err := lockGitCapacity(tx, now, manualSourceID, "")
		if err != nil {
			return err
		}
		if manualSourceID == "" {
			checks, err = capacity.reserveWaiting(tx)
			if err != nil {
				return err
			}
		}
		sources, states, versions, busy := capacity.sources, capacity.states, capacity.versions, capacity.busy
		for i, ds := range sources {
			st := states[i]
			old := st
			if !busy[ds.ID] {
				if err := recoverGitCheck(tx, &st, versions[ds.ID]); err != nil {
					return err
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
				} else if manualSourceID == "" && len(busy) < gitSourceLimit && !now.Before(retry.At) {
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
						ds.ErrorMessage = types.GitCheckFailure
					} else {
						busy[ds.ID] = true
						st.Status = types.GitCheckPublishing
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
			if policy == nil && manualSourceID != ds.ID && st.PendingUser == "" && (st.Retry == nil || st.Retry.TaskID != "" || st.Retry.User == "") {
				continue
			}
			since := st.CheckedAt
			if ds.UpdatedAt.After(since) {
				since = ds.UpdatedAt
			}
			if manualSourceID == ds.ID {
				mergeGitRequest(ctx, &st, forceReconcile)
			} else if ds.Status != types.DataSourceStatusActive && st.PendingUser == "" {
				st.Pending = false
			} else if manualSourceID == "" && policy != nil && policy.Mode == "automatic" && st.Retry == nil && datasource.GitScheduleDue(policy.Schedule, since, now) {
				st.Pending = true
			}
			retry := st.Retry
			if retry != nil && (retry.Version != versions[ds.ID] || ds.Status != types.DataSourceStatusActive && retry.User == "") {
				ds.ErrorMessage = ""
				st.Retry = nil
				retry = nil
			}
			requested := manualSourceID == ds.ID || manualSourceID == "" && st.Pending
			if retry != nil && (retry.TaskID != "" || manualSourceID != "" && retry.At.IsZero()) {
				requested = false
			} else if retry != nil && manualSourceID == "" {
				requested = !now.Before(retry.At)
			}
			if requested && !busy[ds.ID] && len(busy) < gitSourceLimit {
				checks = append(checks, claimGitCheck(&st, ds, policy, versions[ds.ID], now, manualSourceID == "" && retry != nil))
				busy[ds.ID] = true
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
		st.Active = nil
		st.Lease = ""
		st.Reconcile = current.Reconcile
		st.Pending, st.PendingUser, st.PendingKey = current.Pending, current.PendingUser, current.PendingKey
		if reason != "" {
			st.Status = types.GitCheckFailed
		}
		if reason == types.GitRetryPending && ds.UpdatedAt.Equal(check.Source.UpdatedAt) {
			reason = scheduleGitRetry(&st, time.Now(), types.GitRetry{GitCheckActor: check.GitCheckActor, Target: check.Target, Version: gitrepo.ConfigVersion(&ds, utils.GetMaxFileSize())})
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
	st = types.GitCheckState{Status: types.GitCheckFailed, CheckedAt: st.CheckedAt, SHA: st.SHA, TaskID: st.TaskID, Trigger: st.Trigger, AuthorizedBy: st.AuthorizedBy}
	return saveGitCheck(tx, ds, st)
}

func mergeGitRequest(ctx context.Context, st *types.GitCheckState, forceReconcile bool) {
	key, _ := types.TenantAPIKeyScopeFromContext(ctx)
	st.Pending = true
	st.Reconcile = st.Reconcile || forceReconcile
	st.PendingUser, st.PendingKey = types.CallerFromContext(ctx).UserID, key.KeyID
}

func clearGitRequest(st *types.GitCheckState) {
	if st.Reconcile {
		st.Version = ""
	}
	st.Pending, st.PendingUser, st.PendingKey, st.Reconcile = false, "", 0, false
	st.Retry = nil
}

func claimGitCheck(st *types.GitCheckState, ds types.DataSource, policy *types.GitSyncPolicy, version string, now time.Time, retrying bool) types.GitCheck {
	request := types.GitRetry{GitCheckActor: types.GitCheckActor{User: st.PendingUser, Key: st.PendingKey}, Version: version}
	if retrying {
		request = *st.Retry
	} else {
		clearGitRequest(st)
	}
	st.Active = &request
	st.Trigger = types.GitTriggerSystem
	if request.User != "" {
		st.Trigger = types.GitTriggerManual
	}
	st.PreviewID = ""
	st.AuthorizedBy = request.User
	if policy != nil {
		st.AuthorizedBy = policy.AuthorizedBy
	}
	st.CheckedAt = now.UTC()
	st.Lease = uuid.NewString()
	if st.Status != types.GitCheckCompleted {
		st.Version = ""
	}
	st.Status = types.GitChecking
	return types.GitCheck{Target: request.Target, Source: ds, State: *st, GitCheckActor: request.GitCheckActor}
}

func (r *DataSourceRepository) PinGitTarget(ctx context.Context, check *types.GitCheck) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		ds, err := lockGitPublication(tx, check.Source.TenantID, check.Source.KnowledgeBaseID, check.Source.ID)
		if err != nil {
			return err
		}
		var state types.GitCheckState
		if json.Unmarshal(ds.LastSyncResult, &state) != nil || state.Lease == "" || state.Lease != check.State.Lease || state.Active == nil || state.Active.Version != gitrepo.ConfigVersion(ds, utils.GetMaxFileSize()) || state.Active.Target != "" {
			return types.ErrGitClaimInvalid
		}
		state.Active.Target = check.Target
		return saveGitCheck(tx, ds, state)
	})
}

const gitSourceLimit = 2

type gitCapacity struct {
	sources  []types.DataSource
	states   []types.GitCheckState
	versions map[string]string
	busy     map[string]bool
	pinned   map[string]bool
}

func lockGitCapacity(tx *gorm.DB, now time.Time, sourceID, retryPreviewID string) (*gitCapacity, error) {
	if err := gitWriteLock(tx, sourceID); err != nil {
		return nil, err
	}
	var sources []types.DataSource
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("type=?", types.ConnectorTypeGitRepo).Order("id").Find(&sources).Error; err != nil {
		return nil, err
	}

	var active []struct{ DataSourceID, Status, ConfigVersion string }
	if err := tx.Table("git_preview_tasks t").Where("t.preview_id <> ?", retryPreviewID).Joins("JOIN git_previews p ON p.id=t.preview_id").Where(`t.status IN ('queued','running','processing') OR (t.status IN ('partial','failed') AND EXISTS (SELECT 1 FROM git_publications gp WHERE gp.task_id=t.id AND ` + pendingGitClaim(tx) + `))`).Distinct("p.data_source_id,t.status,p.config_version").Find(&active).Error; err != nil {
		return nil, err
	}
	versions := make(map[string]string, len(sources))
	for i := range sources {
		ds := &sources[i]
		versions[ds.ID] = gitrepo.ConfigVersion(ds, utils.GetMaxFileSize())
	}
	busy := map[string]bool{}
	for _, task := range active {
		// 已变更授权或配置的旧任务无法续租，保留原路径占用供冲突检查。
		if (task.Status == types.GitCheckFailed || task.Status == "partial") && task.ConfigVersion != versions[task.DataSourceID] {
			continue
		}
		busy[task.DataSourceID] = true
	}
	pinned := map[string]bool{}
	states := make([]types.GitCheckState, len(sources))
	for i, ds := range sources {
		st := &states[i]
		if len(ds.LastSyncResult) > 0 && json.Unmarshal(ds.LastSyncResult, st) != nil {
			continue
		}
		if st.Lease != "" && now.Before(st.CheckedAt.Add(GitCheckTimeout)) {
			busy[ds.ID] = true
			continue
		}
		// 固定目标恢复前，同源发布必须等待。恢复本身仍需竞争全局名额。
		request := st.Retry
		if st.Lease != "" && st.Active != nil {
			request = st.Active
		}
		if request != nil && request.TaskID == "" && request.Target != "" && request.Version == versions[ds.ID] &&
			ds.ErrorMessage != GitAuthorizationFailed && (ds.Status == types.DataSourceStatusActive || request.User != "") {
			pinned[ds.ID] = true
		}
	}

	return &gitCapacity{sources: sources, states: states, versions: versions, busy: busy, pinned: pinned}, nil
}

func gitShouldWait(tx *gorm.DB, sourceID, retryPreviewID string) (bool, error) {
	slots, err := lockGitCapacity(tx, time.Now(), sourceID, retryPreviewID)
	if err != nil {
		return false, err
	}
	if slots.busy[sourceID] || slots.pinned[sourceID] || len(slots.busy) >= gitSourceLimit {
		return true, nil
	}
	var waiting int64
	err = tx.Table("git_preview_tasks t").Joins("JOIN git_previews p ON p.id=t.preview_id").Where("t.status=? AND p.data_source_id=?", types.GitTaskWaiting, sourceID).Count(&waiting).Error
	return waiting > 0, err
}

func deferGitTask(tx *gorm.DB, t *types.GitPreviewTask) error {
	if err := gitCAS(tx.Model(&types.GitPreviewTask{}).Where("id=? AND status='queued' AND generation=?", t.ID, t.Generation).UpdateColumn("status", types.GitTaskWaiting)); err != nil {
		return err
	}
	t.Status = types.GitTaskWaiting
	return nil
}

func (slots *gitCapacity) reserveWaiting(tx *gorm.DB) ([]types.GitCheck, error) {
	if len(slots.busy) >= gitSourceLimit {
		return nil, nil
	}
	var rows []struct {
		types.GitPreviewTask
		DataSourceID string
	}
	if err := tx.Table("git_preview_tasks t").Select("t.*,p.data_source_id").Joins("JOIN git_previews p ON p.id=t.preview_id").Where("t.status=?", types.GitTaskWaiting).Order("t.created_at,t.id").Find(&rows).Error; err != nil {
		return nil, err
	}
	var checks []types.GitCheck
	for _, row := range rows {
		if slots.busy[row.DataSourceID] || slots.pinned[row.DataSourceID] {
			continue
		}
		task := row.GitPreviewTask
		if err := gitCAS(tx.Model(&types.GitPreviewTask{}).Where("id=? AND status=? AND generation=?", task.ID, types.GitTaskWaiting, task.Generation).UpdateColumn("status", types.GitTaskQueued)); err != nil {
			return nil, err
		}
		if task.PublicationVersion == 1 {
			if err := acquireGitLease(tx, task.ID); err != nil {
				return nil, err
			}
		}
		task.Status = types.GitTaskQueued
		slots.busy[row.DataSourceID] = true
		checks = append(checks, types.GitCheck{Publication: &task})
		if len(slots.busy) >= gitSourceLimit {
			break
		}
	}
	return checks, nil
}

func recoverGitCheck(tx *gorm.DB, st *types.GitCheckState, version string) error {
	if st.Lease != "" {
		st.Lease = ""
		if st.Active != nil {
			if st.Active.Version == version {
				st.Active.At = time.Time{}
				st.Retry = st.Active
			}
			st.Active = nil
		} else if st.Status == types.GitChecking {
			st.Pending = true
		}
		if st.Status == types.GitChecking {
			st.Status = types.GitCheckFailed
		}
	}
	if st.Status != types.GitCheckPublishing {
		return nil
	}
	var task types.GitPreviewTask
	if err := tx.Select("status").Where("id=?", st.TaskID).Find(&task).Error; err != nil {
		return err
	}
	st.Status = types.GitCheckFailed
	if task.Status == types.GitCheckCompleted {
		st.Status = types.GitCheckCompleted
	}
	return nil
}
