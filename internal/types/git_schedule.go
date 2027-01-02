package types

import "time"

type GitCheckState struct {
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
	User   string
	Key    uint64
	Source DataSource
	State  GitCheckState
}
