package types

import (
	"errors"
	"time"
)

type GitSyncSettings struct {
	Name               string        `json:"name,omitempty"`
	PreviewID          string        `json:"preview_id,omitempty"`
	Branch             string        `json:"branch"`
	SnapshotAuthorized bool          `json:"snapshot_authorized"`
	Policy             GitSyncPolicy `json:"policy"`
}

type GitSyncPolicy struct {
	Mode          string   `json:"mode"`
	Schedule      string   `json:"schedule"`
	SyncDeletions *bool    `json:"sync_deletions"`
	Include       []string `json:"include"`
	Exclude       []string `json:"exclude"`
	AuthorizedBy  string   `json:"authorized_by"`
}

const GitPreviewEntryLimit = 20000

var ErrGitAuthorizationFailed = errors.New("git_authorization_failed")
var ErrGitPreviewInvalid = errors.New("git preview is stale or incomplete")
var ErrGitRemovalRequired = errors.New("pending disable requires explicit confirmation")

type GitPublishResult struct {
	FailedVersion        string `json:"-"`
	TaskID               string `json:"-"`
	Ordinal              int    `json:"ordinal"`
	Retryable            bool   `json:"retryable" gorm:"-"`
	RetrievalInterrupted bool   `json:"retrieval_interrupted" gorm:"-"`
	Status               string `json:"status"`
	Reason               string `json:"reason,omitempty"`
	KnowledgeID          string `json:"knowledge_id,omitempty"`
	PublishedSHA         string `json:"published_sha,omitempty"`
	SourceURL            string `json:"source_url,omitempty"`
	IntentID             string `json:"-"`
	ExternalID           string `json:"-"`
	PreviousID           string `json:"-"`
	Attempt              int    `json:"attempt,omitempty"`
	GitChange            `gorm:"-"`
}

func (r GitChange) RepairTarget() bool {
	return r.Kind == GitConflict && (r.Reason == "target_missing" || r.Reason == "target_unhealthy") && len(r.BlobID) == 40 && len(r.FileHash) == 32 && r.BindingVersion > 0
}

func (r GitPublishResult) RetryReason() string {
	if r.Reason == "submission_failed" || r.Reason == "invalid_content" {
		if r.FailedVersion != "" && r.IntentID != "" && r.Attempt > 0 {
			return "native_failed"
		}
		if r.RepairTarget() && r.IntentID == "" && r.Attempt > 0 {
			return r.GitChange.Reason
		}
	}
	return r.Reason
}

func (r GitPublishResult) CanRetry() bool {
	if r.Status != "failed" || (r.Kind != GitAdded && r.Kind != GitUpdated && !r.RepairTarget()) {
		return false
	}
	switch r.RetryReason() {
	case "native_failed":
		return r.KnowledgeID != "" && r.IntentID != "" && r.ExternalID != "" && r.Attempt > 0
	case "target_missing", "target_unhealthy":
		return r.RepairTarget() && r.RetryReason() == r.GitChange.Reason && r.KnowledgeID != "" && r.IntentID == ""
	case "write_rejected", "submission_failed", "claim_failed", "invalid_content":
		return r.IntentID == "" && (r.RecoveryTaskID != "" || r.Attempt == 0 && (r.KnowledgeID == "" || r.RepairTarget()))
	}
	return false
}

type GitTaskView struct {
	PreviousFailedPreviewID string `json:"previous_failed_preview_id,omitempty"`
	GitPreviewTask
	SHA      string             `json:"sha"`
	Results  []GitPublishResult `json:"results"`
	Total    int                `json:"total"`
	Page     int                `json:"page"`
	PageSize int                `json:"page_size"`
}

type GitHistory struct {
	Tasks  []GitHistoryTask `json:"tasks"`
	Total  int64            `json:"total"`
	Alerts []string         `json:"alerts"`
}

type GitHistoryTask struct {
	ID            string         `json:"id"`
	PreviewID     string         `json:"preview_id"`
	Status        string         `json:"status"`
	CreatedAt     time.Time      `json:"created_at"`
	Trigger       string         `json:"trigger"`
	AuthorizedBy  string         `json:"authorized_by"`
	SHA           string         `json:"sha"`
	FromSHA       string         `json:"from_sha"`
	FinishedAt    *time.Time     `json:"finished_at"`
	Counts        map[string]int `json:"counts" gorm:"-"`
	Results       map[string]int `json:"results" gorm:"-"`
	RewrittenFrom string         `json:"rewritten_from,omitempty"`
}

type GitPreviewTask struct {
	TriggerType        string     `json:"-"`
	AuthorizedBy       string     `json:"-" gorm:"column:authorized_by"`
	FromSHA            string     `json:"-" gorm:"column:from_sha"`
	FinishedAt         *time.Time `json:"-" gorm:"column:finished_at"`
	CommitSHA          string     `json:"-" gorm:"<-:create"`
	ChangeCount        int        `json:"-" gorm:"<-:create"`
	PublicationVersion int        `json:"-" gorm:"<-:create"`
	ScopeDigest        string     `json:"-" gorm:"<-:create"`
	Generation         int        `json:"generation"`
	APIKeyID           uint64     `json:"-"`

	ID             string    `json:"id"`
	PreviewID      string    `json:"preview_id"`
	Status         string    `json:"status"`
	ConfirmRemoval bool      `json:"confirm_removal"`
	CreatedAt      time.Time `json:"created_at"`
}

const GitProcessingVersion = "markdown-v1"

const (
	GitRenamed        = "renamed"
	GitAdded          = "added"
	GitUpdated        = "updated"
	GitRestore        = "restore"
	GitUnchanged      = "unchanged"
	GitPendingDisable = "pending_disable"
	GitConflict       = "conflict"
	GitSkipped        = "skipped"
)

var ErrGitReconcileAfterSave = errors.New("git settings saved but reconciliation failed")
var ErrGitSourceOccupied = errors.New("git source has active bindings or publication intents")
var ErrGitNativeFailed = errors.New("git native processing failed")
var ErrGitProcessing = errors.New("git native processing incomplete")
var ErrGitClaimInvalid = errors.New("invalid git publication claim")

type GitClaim struct {
	ReplacementID                                                    string
	Missing                                                          bool
	TaskID                                                           string
	Generation                                                       int
	TargetUpdatedAt                                                  time.Time
	TenantID                                                         uint64
	KnowledgeBaseID, DataSourceID, ExternalID, IntentID, KnowledgeID string
}

type GitDocuments struct {
	Recoveries    map[string]GitPublishResult
	Names, Hashes map[string]bool
	External      map[string][]string
	ByID          map[string]GitDocument
}
type GitDocument struct {
	Enabled, Disabled, IndexReady, Rebuildable                      bool
	EditedChunks, ManuallyEdited, Healthy                           bool
	Channel, PublishedSHA, BlobID, SourceURL, RepoURL, Branch, Path string
	SourceID, ExternalID, FileHash, FileName                        string
	UpdatedAt                                                       time.Time
}

type GitBinding struct {
	DisableApprovalPending                       bool   `json:"disable_approval_pending,omitempty" gorm:"-"`
	AutoDisabled                                 bool   `json:"auto_disabled,omitempty" gorm:"-"`
	DisabledTaskID                               string `json:"disabled_task_id,omitempty" gorm:"-"`
	FingerprintVerified                          bool   `json:"-" gorm:"-"`
	SourceURL                                    string
	TargetVersion                                string
	ExternalID, IntentID, FileHash, PublishedSHA string
	DataSourceID                                 string
	KnowledgeID                                  string
	Path                                         string
	BlobID                                       string
	ProcessingVersion                            string
	Owned                                        bool
	ManuallyModified                             bool
	Version                                      uint64
}

type GitChange struct {
	PreviousPath   string `json:"previous_path,omitempty"`
	RestoreTaskID  string `json:"restore_task_id,omitempty"`
	RecoveryTaskID string `json:"recovery_task_id,omitempty"`
	FileHash       string `json:"file_hash,omitempty"`
	CreateSeparate bool   `json:"create_separate,omitempty"`
	Path           string `json:"path"`
	Kind           string `json:"kind"`
	Reason         string `json:"reason,omitempty"`
	BlobID         string `json:"blob_id,omitempty"`
	Size           int64  `json:"size"`
	BindingVersion uint64 `json:"binding_version,omitempty"`
}

type GitCommit struct {
	SHA     string   `json:"sha"`
	Parents []string `json:"parents,omitempty"`
	Root    bool     `json:"root,omitempty"`
}

type GitPreview struct {
	ScopeRemoved        []string    `json:"scope_removed,omitempty"`
	Guarded             bool        `json:"guarded,omitempty"`
	BranchScope         string      `json:"branch_scope,omitempty"`
	History             []GitCommit `json:"history,omitempty"`
	RewrittenFrom       string      `json:"rewritten_from,omitempty"`
	Automatic           bool        `json:"automatic,omitempty"`
	PublicationCount    int64       `json:"publication_count,omitempty"`
	DisableVersion      int         `json:"disable_version,omitempty"`
	ExecutionGeneration int         `json:"-" gorm:"-"`
	PublicationVersion  int         `json:"publication_version,omitempty"`
	CreateSeparate      []string    `json:"create_separate,omitempty"`
	ID                  string      `json:"id"`
	ExpiresAt           time.Time   `json:"expires_at"`

	TenantID         uint64         `json:"-"`
	UserID           string         `json:"-"`
	KnowledgeBaseID  string         `json:"-"`
	DataSourceID     string         `json:"-"`
	ConfigVersion    string         `json:"-"`
	BindingVersion   string         `json:"-"`
	RulesDigest      string         `json:"rules_digest"`
	SHA              string         `json:"sha"`
	Include          []string       `json:"include"`
	Exclude          []string       `json:"exclude"`
	UnmatchedInclude []string       `json:"unmatched_include"`
	UnmatchedExclude []string       `json:"unmatched_exclude"`
	ZeroMatches      bool           `json:"zero_matches"`
	Confirmable      bool           `json:"confirmable"`
	Counts           map[string]int `json:"counts"`
	Changes          []GitChange    `json:"changes"`
}

func (p *GitPreview) Page(page, size int) []GitChange {
	if page < 1 || size < 1 || size > 100 || page-1 > len(p.Changes)/size {
		return []GitChange{}
	}
	start := (page - 1) * size
	return p.Changes[start:min(start+size, len(p.Changes))]
}

type GitConflictError struct{ Reason string }

func (e *GitConflictError) Error() string { return "git publication conflict: " + e.Reason }
func (e *GitConflictError) Is(target error) bool {
	return target == ErrGitSourceOccupied && (e.Reason == "other_source" || e.Reason == "publication_in_progress")
}
