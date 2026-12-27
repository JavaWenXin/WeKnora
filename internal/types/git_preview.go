package types

import (
	"errors"
	"time"
)

const GitPreviewEntryLimit = 20000

var ErrGitPreviewInvalid = errors.New("git preview is stale or incomplete")
var ErrGitRemovalRequired = errors.New("pending disable requires explicit confirmation")

type GitPreviewTask struct {
	ID             string    `json:"id"`
	PreviewID      string    `json:"preview_id"`
	Status         string    `json:"status"`
	ConfirmRemoval bool      `json:"confirm_removal"`
	CreatedAt      time.Time `json:"created_at"`
}

const GitProcessingVersion = "markdown-v1"

const (
	GitAdded          = "added"
	GitUpdated        = "updated"
	GitUnchanged      = "unchanged"
	GitPendingDisable = "pending_disable"
	GitConflict       = "conflict"
	GitSkipped        = "skipped"
)

type GitBinding struct {
	DataSourceID      string
	KnowledgeID       string
	Path              string
	BlobID            string
	ProcessingVersion string
	Owned             bool
	ManuallyModified  bool
	Version           uint64
}

type GitChange struct {
	Path           string `json:"path"`
	Kind           string `json:"kind"`
	Reason         string `json:"reason,omitempty"`
	BlobID         string `json:"blob_id,omitempty"`
	Size           int64  `json:"size"`
	BindingVersion uint64 `json:"binding_version,omitempty"`
}

type GitPreview struct {
	ID        string    `json:"id"`
	ExpiresAt time.Time `json:"expires_at"`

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
