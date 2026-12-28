package service

import (
	"context"
	"slices"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type scopedSearchEngine struct{ fakeRetrieveEngineService }

func (e *scopedSearchEngine) Retrieve(_ context.Context, p types.RetrieveParams) ([]*types.RetrieveResult, error) {
	hits := &types.RetrieveResult{RetrieverType: p.RetrieverType, RetrieverEngineType: e.engineType}
	for i, id := range []string{"off", "first", "first", "second"} {
		if len(p.KnowledgeIDs) > 0 && !slices.Contains(p.KnowledgeIDs, id) {
			continue
		}
		hits.Results = append(hits.Results, &types.IndexWithScore{
			KnowledgeBaseID: "kb", KnowledgeID: id, ChunkID: id + "-chunk", Score: .99 - float64(i)*.1,
		})
	}
	return []*types.RetrieveResult{hits}, nil
}

func TestSearchDisabledGitKnowledge(t *testing.T) {
	svc, db := newKnowledgeSharedAccessService(t, nil)
	require.NoError(t, db.AutoMigrate(&types.Chunk{}, &types.KnowledgeBase{}))
	storeID := "00000000-0000-0000-0000-000000000001"
	require.NoError(t, db.Create(&types.KnowledgeBase{
		ID: "kb", TenantID: 1, Type: types.KnowledgeBaseTypeDocument,
		EmbeddingModelID: "model", VectorStoreID: &storeID, IndexingStrategy: types.DefaultIndexingStrategy(),
	}).Error)
	engine := &scopedSearchEngine{fakeRetrieveEngineService{
		engineType: types.PostgresRetrieverEngineType,
		support:    []types.RetrieverType{types.VectorRetrieverType, types.KeywordsRetrieverType},
	}}
	search := &knowledgeBaseService{
		repo: repository.NewKnowledgeBaseRepository(db), kgRepo: svc.repo, chunkRepo: repository.NewChunkRepository(db),
		retrieveEngine: &fakeFanoutRegistry{byStore: map[string]interfaces.RetrieveEngineService{storeID: engine}},
		ownership:      &fakeOwnership{owned: map[string]uint64{storeID: 1}},
	}
	ctx := newSharedAccessContext()
	for _, id := range []string{"off", "first", "second"} {
		status := "enabled"
		if id == "off" {
			status = "disabled"
		}
		seedKnowledge(t, db, &types.Knowledge{
			ID: id, TenantID: 1, KnowledgeBaseID: "kb", Type: "file", Channel: types.ConnectorTypeGitRepo,
			ParseStatus: types.ParseStatusCompleted, EnableStatus: status,
		})
		chunk := &types.Chunk{ID: id + "-chunk", TenantID: 1, KnowledgeBaseID: "kb", KnowledgeID: id,
			Content: id, ChunkType: types.ChunkTypeText, IsEnabled: true}
		if id == "first" {
			chunk.NextChunkID = "off-chunk"
		}
		require.NoError(t, db.Create(chunk).Error)
	}
	for name, params := range map[string]types.SearchParams{
		"keyword": {DisableVectorMatch: true},
		"vector":  {DisableKeywordsMatch: true},
		"hybrid":  {},
	} {
		t.Run(name, func(t *testing.T) {
			params.QueryText, params.QueryEmbedding, params.MatchCount = "query", []float32{1}, 2
			for _, skip := range []bool{true, false} {
				params.SkipContextEnrichment = skip
				results, err := search.HybridSearch(ctx, "kb", params)
				require.NoError(t, err)
				require.Len(t, results, 2)
				require.Equal(t, "first", results[0].KnowledgeID)
				require.Equal(t, "second", results[1].KnowledgeID)
			}
			params.KnowledgeIDs = []string{"off"}
			results, err := search.HybridSearch(ctx, "kb", params)
			require.NoError(t, err)
			require.Empty(t, results)
		})
	}

	t.Run("rerank citation backfill", func(t *testing.T) {
		params := types.SearchParams{QueryText: "query", QueryEmbedding: []float32{1}, MatchCount: 2, SkipContextEnrichment: true}
		candidates, err := search.HybridSearch(ctx, "kb", params)
		require.NoError(t, err)
		require.Len(t, candidates, 2)
		pool, err := search.hybridSearchCandidates(ctx, "kb", params)
		require.NoError(t, err)
		require.NoError(t, db.Model(&types.Knowledge{}).Where("id = ?", "first").Update("enable_status", "disabled").Error)
		results, err := search.enrichRerankedResults(ctx, pool, candidates)
		require.NoError(t, err)
		require.Len(t, results, 1)
		require.Equal(t, "second", results[0].KnowledgeID)
	})
}
