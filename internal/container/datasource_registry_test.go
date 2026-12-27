package container

import (
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"go.uber.org/dig"
	"os"
	"path/filepath"
	"testing"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
)

func TestConnectorRegistryIncludesDingTalk(t *testing.T) {
	registry, err := initConnectorRegistry()
	if err != nil {
		t.Fatalf("initConnectorRegistry() error = %v", err)
	}
	connector, err := registry.Get(types.ConnectorTypeDingTalk)
	if err != nil {
		t.Fatalf("DingTalk connector is not registered: %v", err)
	}
	if connector.Type() != types.ConnectorTypeDingTalk {
		t.Fatalf("connector.Type() = %q", connector.Type())
	}
}

func TestConnectorRegistryIncludesWecomDrive(t *testing.T) {
	registry, err := initConnectorRegistry()
	if err != nil {
		t.Fatal(err)
	}
	connector, err := registry.Get(types.ConnectorTypeWecomDrive)
	if err != nil {
		t.Fatalf("WeCom Drive connector is not registered: %v", err)
	}
	if stream, ok := connector.(datasource.ItemFailureIsolatingConnector); !ok || !stream.IsolatesItemIngestFailures() {
		t.Fatal("WeCom Drive must retry rejected items independently")
	}
}

func TestConnectorRegistryIncludesSeafile(t *testing.T) {
	registry, err := initConnectorRegistry()
	if err != nil {
		t.Fatalf("initConnectorRegistry() error = %v", err)
	}
	connector, err := registry.Get(types.ConnectorTypeSeafile)
	if err != nil {
		t.Fatalf("Seafile connector is not registered: %v", err)
	}
	if connector.Type() != types.ConnectorTypeSeafile {
		t.Fatalf("connector.Type() = %q", connector.Type())
	}
	if _, ok := connector.(datasource.FullStreamingConnector); !ok {
		t.Fatal("Seafile connector must implement datasource.FullStreamingConnector")
	}
}

func TestConnectorRegistryIncludesNextcloud(t *testing.T) {
	registry, err := initConnectorRegistry()
	if err != nil {
		t.Fatal(err)
	}
	connector, err := registry.Get(types.ConnectorTypeNextcloud)
	if err != nil {
		t.Fatalf("Nextcloud connector is not registered: %v", err)
	}
	if _, ok := connector.(datasource.FullStreamingConnector); !ok {
		t.Fatal("Nextcloud must support resumable full sync with deletion reconciliation")
	}
}

func TestGitRepoRegistry(t *testing.T) {
	registry, err := initConnectorRegistry()
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"git_repo", "gitlab"} {
		c, err := registry.Get(kind)
		if err != nil || c.Type() != kind {
			t.Fatalf("missing connector %q: %v", kind, err)
		}
	}
}

func TestGitRepoCacheProvider(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Chmod(root, 0700))
	for _, dir := range []string{"", root} {
		t.Setenv("GIT_SNAPSHOT_CACHE_ROOT", dir)
		c := dig.New()
		require.NoError(t, c.Provide(NewResourceCleaner, dig.As(new(interfaces.ResourceCleaner))))
		require.NoError(t, c.Provide(initGitSnapshotCache))
		require.NoError(t, c.Invoke(func(cache service.GitSnapshotCache, cleaner interfaces.ResourceCleaner) {
			require.Equal(t, dir == "", cache == nil)
			require.Empty(t, cleaner.Cleanup(t.Context()))
		}))
	}
}
