package chatpipeline

import (
	"context"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
)

// A follow-up question shares a few terms with last turn's long reference.
// Jaccard over the union never reached the threshold for chunk-sized text,
// so no history reference was ever injected.
func TestFilterHistoryResultsKeepsReferenceCoveringTheQuery(t *testing.T) {
	longChunk := "refund policy: customers may request a refund within seven days of delivery. " +
		strings.Repeat("unrelated operational detail about warehouses and shipping partners. ", 30)
	cm := &types.ChatManage{
		PipelineState: types.PipelineState{
			RewriteQuery: "refund within seven days delivery",
			History: []*types.History{{
				KnowledgeReferences: []*types.SearchResult{
					{ID: "ref-1", Content: longChunk, Score: 0.8},
					{ID: "ref-2", Content: strings.Repeat("completely different topic text. ", 30), Score: 0.9},
				},
			}},
		},
	}
	got := (&PluginMerge{}).filterHistoryResults(context.Background(), cm, nil)
	if len(got) != 1 || got[0].ID != "ref-1" {
		ids := make([]string, 0, len(got))
		for _, r := range got {
			ids = append(ids, r.ID)
		}
		t.Fatalf("history references kept = %v, want [ref-1]", ids)
	}
}

func TestHistoryExcludesDisabledGitKnowledgeBeforeLimit(t *testing.T) {
	cm := &types.ChatManage{PipelineState: types.PipelineState{RewriteQuery: "refund policy", History: []*types.History{{}}}}
	for _, id := range []string{"off1", "off2", "off3", "keep", "keep", "keep", "last"} {
		cm.History[0].KnowledgeReferences = append(cm.History[0].KnowledgeReferences, &types.SearchResult{
			ID: id, KnowledgeID: id, Content: "refund policy " + id, Score: 0.8,
		})
	}
	docs := map[string]*types.Knowledge{
		"keep": {ID: "keep", Channel: types.ConnectorTypeGitRepo, EnableStatus: "enabled"},
		"last": {ID: "last", EnableStatus: "enabled"},
	}
	for _, id := range []string{"off1", "off2", "off3"} {
		docs[id] = &types.Knowledge{ID: id, Channel: types.ConnectorTypeGitRepo, EnableStatus: "disabled"}
	}
	plugin := &PluginMerge{knowledgeRepo: &entityKnowledgeRepo{knowledge: docs}}
	got := plugin.injectHistoryResults(context.Background(), cm, nil)
	if len(got) != 2 || got[0].ID != "keep" || got[1].ID != "last" {
		t.Fatalf("history results = %+v, want [keep, last]", got)
	}
}
