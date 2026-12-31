package vecgo

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"conduit/internal/fts"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNoteChunker_HeadingsInFront(t *testing.T) {
	text := "---\nsummary: garden notes\n---\n# Notes\n\n## Pump\n\nRuns at six."
	got := noteChunker{500}.ChunkWithMetadata(text, map[string]string{"path": "a.md"})
	require.Len(t, got, 2)
	assert.Contains(t, got[0].Content, "summary: garden notes")
	assert.Equal(t, "# Notes > ## Pump\n\nRuns at six.", got[1].Content)
	assert.Equal(t, map[string]string{"path": "a.md", "heading": "# Notes > ## Pump"}, got[1].Metadata)
	assert.NotContains(t, got[0].Metadata, "heading")
}

func TestIndexer_SkipsQuarantine(t *testing.T) {
	dir := t.TempDir()
	moved := filepath.Join(dir, fts.QuarantineDir, "20260101", "old.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(moved), 0o755))
	require.NoError(t, os.WriteFile(moved, []byte("old"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.md"), []byte("new"), 0o600))

	svc, err := NewService(Config{Embedder: &slowEmbedder{}})
	require.NoError(t, err)
	idx := NewIndexer(svc, IndexerConfig{WorkspaceDir: dir})
	require.NoError(t, idx.Start(context.Background()))
	defer idx.Stop()

	_, err = idx.IndexNow(context.Background())
	require.NoError(t, err)
	rel, _ := filepath.Rel(dir, moved)
	require.NoError(t, idx.IndexFile(context.Background(), rel))
	assert.True(t, svc.Has("a.md"))
	assert.False(t, svc.Has(rel))
}

// What an earlier version cut its own way is indexed again, once, though the
// file did not change; until then the old entry is there to be found.
func TestIndexer_FilesCutByAnEarlierVersionAreIndexedAgain(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	db := filepath.Join(t.TempDir(), "v.db")
	text := []byte("# A\n\ntext")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.md"), text, 0o600))

	open := func() (*Service, *Indexer) {
		svc, err := NewService(Config{DBPath: db, Embedder: &slowEmbedder{}})
		require.NoError(t, err)
		return svc, NewIndexer(svc, IndexerConfig{WorkspaceDir: dir, DBPath: db})
	}
	svc, idx := open()
	require.NoError(t, svc.Index(ctx, "a.md", "as it was cut before", nil))
	require.NoError(t, svc.Save(ctx))
	require.NoError(t, idx.persistHash(ctx, "a.md", fmt.Sprintf("%x", sha256.Sum256(text))))
	require.NoError(t, idx.hashDB.Close())
	require.NoError(t, svc.Close())

	for run := range 2 {
		svc, idx = open()
		require.True(t, svc.Has("a.md"), "run %d: found before the scan", run)
		require.NoError(t, idx.loadHashes(ctx))
		_, _, changed, err := idx.checkFileChanged(filepath.Join(dir, "a.md"), "a.md")
		require.NoError(t, err)
		assert.Equal(t, run == 0, changed, "run %d", run)
		require.NoError(t, idx.Start(ctx))
		_, err = idx.IndexNow(ctx)
		require.NoError(t, err)
		hits, err := svc.Search(ctx, "x", 5)
		require.NoError(t, err)
		require.Len(t, hits, 1)
		assert.Equal(t, "# A\n\ntext", hits[0].Content)
		idx.Stop()
		require.NoError(t, svc.Close())
	}
}
