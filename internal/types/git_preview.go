package types

import (
	"errors"
	"time"
)

const GitPreviewEntryLimit = 20000

var ErrGitPreviewInvalid = errors.New("git preview is stale or incomplete")
var ErrGitRemovalRequired = errors.New("pending disable requires explicit confirmation")

type GitPublishResult struct {
	TaskID       string `json:"-"`
	Ordinal      int    `json:"-"`
	Status       string `json:"status"`
	Reason       string `json:"reason,omitempty"`
	KnowledgeID  string `json:"knowledge_id,omitempty"`
	PublishedSHA string `json:"published_sha,omitempty"`
	SourceURL    string `json:"source_url,omitempty"`
	IntentID     string `json:"-"`
	ExternalID   string `json:"-"`
	PreviousID   string `json:"-"`
	Attempt      int    `json:"attempt,omitempty"`
	GitChange    `gorm:"-"`
}
type GitTaskView struct {
	GitPreviewTask
	SHA      string             `json:"sha"`
	Results  []GitPublishResult `json:"results"`
	Total    int                `json:"total"`
	Page     int                `json:"page"`
	PageSize int                `json:"page_size"`
}
type GitPreviewTask struct {
	CommitSHA          string `json:"-" gorm:"<-:create"`
	ChangeCount        int    `json:"-" gorm:"<-:create"`
	PublicationVersion int    `json:"-" gorm:"<-:create"`
	ScopeDigest        string `json:"-" gorm:"<-:create"`
	Generation         int    `json:"-"`
	APIKeyID           uint64 `json:"-"`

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

var ErrGitSourceOccupied = errors.New("git source has active bindings or publication intents")
var ErrGitNativeFailed = errors.New("git native processing failed")
var ErrGitProcessing = errors.New("git native processing incomplete")
var ErrGitClaimInvalid = errors.New("invalid git publication claim")

type GitClaim struct {
	TargetUpdatedAt                                                  time.Time
	TenantID                                                         uint64
	KnowledgeBaseID, DataSourceID, ExternalID, IntentID, KnowledgeID string
}

type GitDocuments struct {
	Names, Hashes map[string]bool
	External      map[string][]string
	ByID          map[string]GitDocument
}
type GitDocument struct {
	EditedChunks, ManuallyEdited             bool
	SourceID, ExternalID, FileHash, FileName string
	UpdatedAt                                time.Time
}

type GitBinding struct {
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
	FileHash       string `json:"file_hash,omitempty"`
	CreateSeparate bool   `json:"create_separate,omitempty"`
	Path           string `json:"path"`
	Kind           string `json:"kind"`
	Reason         string `json:"reason,omitempty"`
	BlobID         string `json:"blob_id,omitempty"`
	Size           int64  `json:"size"`
	BindingVersion uint64 `json:"binding_version,omitempty"`
}

type GitPreview struct {
	PublicationVersion int       `json:"publication_version,omitempty"`
	CreateSeparate     []string  `json:"create_separate,omitempty"`
	ID                 string    `json:"id"`
	ExpiresAt          time.Time `json:"expires_at"`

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
