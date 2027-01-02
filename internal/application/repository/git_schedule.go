package repository

import (
	"context"
	"encoding/json"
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
		var active []string
		if err := tx.Table("git_preview_tasks t").Joins("JOIN git_previews p ON p.id=t.preview_id").Where(`t.status IN ('queued','running','processing') OR (t.status IN ('partial','failed') AND EXISTS (SELECT 1 FROM git_publications gp WHERE gp.task_id=t.id AND `+pendingGitClaim(tx)+`))`).Distinct().Pluck("p.data_source_id", &active).Error; err != nil {
			return err
		}
		busy := map[string]bool{}
		for _, id := range active {
			busy[id] = true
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
			if json.Unmarshal(ds.Config, &cfg) != nil || cfg.GitSync == nil || cfg.GitSync.Mode != "automatic" {
				continue
			}
			policy := cfg.GitSync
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
			} else if manual == "" && datasource.GitScheduleDue(policy.Schedule, since, now) {
				st.Pending = true
			}
			requested := manual == ds.ID || manual == "" && st.Pending
			if requested && !busy[ds.ID] && len(busy) < 2 {
				st.Pending = false
				st.Trigger = "system"
				user, key := st.PendingUser, st.PendingKey
				if user != "" {
					st.Trigger = "manual"
				}
				st.PendingUser, st.PendingKey = "", 0
				st.AuthorizedBy = policy.AuthorizedBy
				st.CheckedAt = now.UTC()
				st.Lease = uuid.NewString()
				if st.Status != "completed" || st.Reconcile {
					st.Version = ""
				}
				st.Reconcile = false
				st.Status = "checking"
				busy[ds.ID] = true
				checks = append(checks, types.GitCheck{Source: ds, State: st, User: user, Key: key})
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
		if ds.UpdatedAt.Equal(check.Source.UpdatedAt) {
			ds.ErrorMessage = reason
			if reason == "git_authorization_failed" {
				ds.Status = types.DataSourceStatusPaused
			}
		}
		return saveGitCheck(tx, &ds, st)
	})
}

func recordGitSyncSuccess(tx *gorm.DB, id string) error {
	source := tx.Table("git_previews p").Select("p.data_source_id").Joins("JOIN git_preview_tasks t ON t.preview_id=p.id").Where("t.id=? AND t.publication_version=1", id)
	return tx.Model(&types.DataSource{}).Where("type=? AND id IN (?)", types.ConnectorTypeGitRepo, source).UpdateColumn("last_sync_at", time.Now().UTC()).Error
}
