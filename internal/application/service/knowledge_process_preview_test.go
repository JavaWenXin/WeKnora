package service

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/hibiken/asynq"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

func TestCutLogPreviewCutsOnRuneBoundary(t *testing.T) {
	// 34 three-byte characters are 102 bytes, so the old s[:100] cut landed
	// inside the 34th character.
	caption := strings.Repeat("图", 34)
	if old := caption[:100] + "..."; utf8.ValidString(old) {
		t.Fatal("fixture no longer reproduces the old byte cut")
	}
	got := cutLogPreview(caption, 100)
	if !utf8.ValidString(got) {
		t.Fatalf("preview is not valid UTF-8: %q", got)
	}
	if want := strings.Repeat("图", 33) + "..."; got != want {
		t.Fatalf("preview = %q, want %q", got, want)
	}
}

func TestCutLogPreviewKeepsShortAndASCIIText(t *testing.T) {
	if got := cutLogPreview("短文本", 100); got != "短文本" {
		t.Fatalf("short preview = %q", got)
	}
	if got, want := cutLogPreview(strings.Repeat("a", 250), 200), strings.Repeat("a", 200)+"..."; got != want {
		t.Fatalf("len(preview) = %d, want %d", len(got), len(want))
	}
}

func TestGitProcessChunksLogs(t *testing.T) {
	ctx, logs := captureServiceLogs(t)
	logger.GetLogger(ctx).Logger.SetLevel(logrus.DebugLevel)
	ctx, svc, kb, k, chunks, _, _ := chunkIndexWindowFixture(ctx, 1)
	k.Channel = types.ConnectorTypeGitRepo
	chunks[0].Content = "synthetic-private-body"
	chunks[0].Images = []types.ParsedImage{{URL: "https://example.invalid/?token=synthetic-private-token", OriginalURL: "synthetic-private-origin", Caption: "synthetic-private-caption", OCRText: "synthetic-private-ocr"}}
	require.NoError(t, svc.processChunks(ctx, kb, k, chunks))
	require.Contains(t, logs.String(), k.ID)
	require.NotContains(t, logs.String(), "synthetic-private")
}

func TestGitImageWorkerLogs(t *testing.T) {
	ctx, logs := captureServiceLogs(t)
	logger.GetLogger(ctx).Logger.SetLevel(logrus.DebugLevel)
	raw, err := json.Marshal(types.ImageMultimodalPayload{ChunkID: "chunk-id", PendingOpID: 1, ImageURL: "https://example.invalid/?token=synthetic-private"})
	require.NoError(t, err)
	err = (&ImageMultimodalService{}).Handle(ctx, asynq.NewTask(types.TypeImageMultimodal, raw))
	require.ErrorContains(t, err, "missing image task store")
	require.Contains(t, logs.String(), "chunk-id")
	require.NotContains(t, logs.String(), "synthetic-private")
}
