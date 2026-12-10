package searchdb

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Multi-user phase 2: a removed member's mirrored messages are purged from
// search.db; everyone else's stay.
func TestPurgeSessionMessages(t *testing.T) {
	tmpDir := t.TempDir()
	gatewayPath := filepath.Join(tmpDir, "gateway.db")
	gatewayDB, err := createTestGatewayDB(gatewayPath)
	require.NoError(t, err)
	defer gatewayDB.Close()
	sdb, err := NewSearchDB(filepath.Join(tmpDir, "search.db"), gatewayPath, gatewayDB)
	require.NoError(t, err)
	defer sdb.Close()

	syncer := NewMessageSyncer(sdb.DB(), gatewayDB)
	for _, m := range []struct{ id, session, content string }{
		{"m1", "member-1", "CANARY-MEMBER-A one"},
		{"m2", "member-2", "CANARY-MEMBER-A two"},
		{"m3", "owner-1", "owner text"},
	} {
		require.NoError(t, syncer.SyncSingleMessage(m.id, m.session, "user", m.content))
	}
	n, err := PurgeSessionMessages(context.Background(), sdb.DB(), []string{"member-1", "member-2", "gone"})
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	var left int
	require.NoError(t, sdb.DB().QueryRow(`SELECT COUNT(*) FROM messages_fts`).Scan(&left))
	assert.Equal(t, 1, left)
	n, err = PurgeSessionMessages(context.Background(), sdb.DB(), nil)
	require.NoError(t, err)
	assert.Equal(t, 0, n)
}
