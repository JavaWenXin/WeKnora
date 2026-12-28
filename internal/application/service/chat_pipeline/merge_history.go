package chatpipeline

import (
	"context"
	"fmt"
	"strings"

	"github.com/Tencent/WeKnora/internal/searchutil"
	"github.com/Tencent/WeKnora/internal/types"
)

// filterHistoryResults retrieves history references and filters them by
// how much of the current query they cover. Only references whose token
// overlap with the query reaches a threshold are kept, and their scores are
// discounted to reflect that they were not directly retrieved for the
// current query. Results already present in currentResults (by chunk ID)
// are excluded.
//
// Overlap is measured against the smaller token set (in practice the query).
// Jaccard divided by the union, so a query of about 8 terms against a chunk of
// a few hundred never passed 0.05 and the 0.15 threshold kept nothing.
func (p *PluginMerge) filterHistoryResults(
	ctx context.Context,
	chatManage *types.ChatManage,
	currentResults []*types.SearchResult,
) []*types.SearchResult {
	const (
		// minSimilarity is the minimum share of query terms (overlap
		// coefficient) a history chunk must contain to be injected.
		minSimilarity = 0.3
		// historyScoreDiscount reduces the original score of history results
		// to rank them below freshly-retrieved results of similar relevance.
		historyScoreDiscount = 0.6
		// maxHistoryResults caps the number of history results injected to
		// avoid overwhelming the context with stale references.
		maxHistoryResults = 3
	)

	raw := getSearchResultFromHistory(chatManage)
	if len(raw) == 0 {
		return nil
	}

	var ids []string
	seen := make(map[string]bool)
	for _, r := range raw {
		if r != nil && r.MatchType != types.MatchTypeWebSearch && r.KnowledgeID != "" && !seen[r.KnowledgeID] {
			ids = append(ids, r.KnowledgeID)
			seen[r.KnowledgeID] = true
		}
	}
	allowed := make(map[string]bool, len(ids))
	if len(ids) > 0 {
		documents, err := p.knowledgeRepo.GetKnowledgeBatchByIDOnly(ctx, ids)
		if err != nil {
			pipelineWarn(ctx, "Merge", "history_lookup_failed", map[string]interface{}{"error": err.Error()})
		} else {
			for _, k := range documents {
				if k != nil && !searchutil.IsDisabledGitKnowledge(k) {
					allowed[k.ID] = true
				}
			}
		}
	}

	// Build a set of chunk IDs already in current results for fast dedup
	existingIDs := make(map[string]struct{}, len(currentResults))
	for _, r := range currentResults {
		existingIDs[r.ID] = struct{}{}
	}

	// Use RewriteQuery if available (it's the cleaned-up retrieval query),
	// otherwise fall back to the original query.
	query := chatManage.RewriteQuery
	if query == "" {
		query = chatManage.Query
	}
	queryTokens := searchutil.TokenizeSimple(query)

	var filtered []*types.SearchResult
	for _, r := range raw {
		if r == nil || (r.MatchType != types.MatchTypeWebSearch && r.KnowledgeID != "" && !allowed[r.KnowledgeID]) {
			continue
		}
		if _, exists := existingIDs[r.ID]; exists {
			continue
		}
		contentTokens := searchutil.TokenizeSimple(r.Content)
		sim := searchutil.TokenOverlapRatio(queryTokens, contentTokens)
		if sim < minSimilarity {
			pipelineInfo(ctx, "Merge", "history_filter_drop", map[string]interface{}{
				"chunk_id":   r.ID,
				"similarity": sim,
			})
			continue
		}
		r.MatchType = types.MatchTypeHistory
		r.Score = r.Score * historyScoreDiscount
		if r.Metadata == nil {
			r.Metadata = make(map[string]string)
		}
		r.Metadata["history_similarity"] = strings.TrimRight(strings.TrimRight(
			fmt.Sprintf("%.4f", sim), "0"), ".")
		existingIDs[r.ID] = struct{}{}
		filtered = append(filtered, r)

		pipelineInfo(ctx, "Merge", "history_filter_keep", map[string]interface{}{
			"chunk_id":   r.ID,
			"similarity": sim,
			"new_score":  r.Score,
		})

		if len(filtered) >= maxHistoryResults {
			break
		}
	}
	return filtered
}
