package types

import "time"

type GitRetry struct {
	TaskID     string    `json:"task_id,omitempty"`
	Generation int       `json:"generation,omitempty"`
	At         time.Time `json:"at"`
	Count      int       `json:"count"`
	User       string    `json:"user,omitempty"`
	Key        uint64    `json:"key,omitempty"`
	Target     string    `json:"target,omitempty"`
	Version    string    `json:"version"`
}

type GitCheckState struct {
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
	Publication *GitPreviewTask
	Target      string
	User        string
	Key         uint64
	Source      DataSource
	State       GitCheckState
}
