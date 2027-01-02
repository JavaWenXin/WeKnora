package types

import "time"

type GitCheckActor struct {
	User string `json:"user,omitempty"`
	Key  uint64 `json:"key,omitempty"`
}

type GitRetry struct {
	GitCheckActor
	TaskID     string    `json:"task_id,omitempty"`
	Generation int       `json:"generation,omitempty"`
	At         time.Time `json:"at"`
	Count      int       `json:"count"`
	Target     string    `json:"target,omitempty"`
	Version    string    `json:"version"`
}

const (
	GitTaskWaiting     = "waiting"
	GitTaskQueued      = "queued"
	GitCheckUnchanged  = "unchanged"
	GitCheckFailed     = "failed"
	GitCheckCompleted  = "completed"
	GitCheckPublishing = "publishing"
	GitChecking        = "checking"
	GitCheckPreview    = "preview"
	GitTriggerManual   = "manual"
	GitTriggerSystem   = "system"
	GitRetryPending    = "git_retry_pending"
	GitRetryExhausted  = "git_retry_exhausted"
	GitCheckFailure    = "git_check_failed"
)

type GitCheckState struct {
	Active       *GitRetry `json:"active,omitempty"`
	PreviewID    string    `json:"preview_id,omitempty"`
	Retry        *GitRetry `json:"retry,omitempty"`
	CheckedAt    time.Time `json:"checked_at"`
	Trigger      string    `json:"trigger"`
	AuthorizedBy string    `json:"authorized_by"`
	Status       string    `json:"status"`
	SHA          string    `json:"sha,omitempty"`
	Version      string    `json:"version,omitempty"`
	TaskID       string    `json:"task_id,omitempty"`
	Lease        string    `json:"lease,omitempty"`
	Reconcile    bool      `json:"reconcile,omitempty"`
	PendingUser  string    `json:"pending_user,omitempty"`
	PendingKey   uint64    `json:"pending_key,omitempty"`
	Pending      bool      `json:"pending,omitempty"`
}

type GitCheck struct {
	GitCheckActor
	Publication *GitPreviewTask
	Target      string
	Source      DataSource
	State       GitCheckState
}
