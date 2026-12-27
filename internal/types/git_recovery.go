package types

import "encoding/json"

type GitCheckpoint struct {
	TaskID         string `json:"task_id"`
	SHA            string `json:"sha"`
	RulesDigest    string `json:"rules_digest"`
	BindingVersion string `json:"binding_version"`
	NextOrdinal    int    `json:"next_ordinal"`
}

func (c GitCheckpoint) Cursor() *SyncCursor {
	return &SyncCursor{ConnectorCursor: map[string]any{
		"task_id": c.TaskID, "sha": c.SHA, "rules_digest": c.RulesDigest,
		"binding_version": c.BindingVersion, "next_ordinal": c.NextOrdinal,
	}}
}

func ParseGitCheckpoint(cursor *SyncCursor) (GitCheckpoint, error) {
	var c GitCheckpoint
	if cursor == nil || len(cursor.ConnectorCursor) != 5 || cursor.ConnectorCursor["next_ordinal"] == nil {
		return c, ErrGitPreviewInvalid
	}
	b, err := json.Marshal(cursor.ConnectorCursor)
	if err != nil || json.Unmarshal(b, &c) != nil || c.TaskID == "" || c.SHA == "" || c.NextOrdinal < 0 {
		return GitCheckpoint{}, ErrGitPreviewInvalid
	}
	for _, key := range []string{"task_id", "sha", "rules_digest", "binding_version"} {
		if _, ok := cursor.ConnectorCursor[key].(string); !ok {
			return GitCheckpoint{}, ErrGitPreviewInvalid
		}
	}
	return c, nil
}
