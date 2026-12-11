package sessions

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A session deleted between the turn resolving it and the user message
// insert (retention): plain AddMessage loses the message to the foreign
// key; AddMessageEnsureSession writes the session back with its principal
// and stores the message.
func TestAddMessageEnsureSession_RecreatesDeletedSession(t *testing.T) {
	s := newDeleteTestStore(t)
	sess, err := s.GetOrCreateSessionByKey("telegram_123456789_abcd1234", "123456789", "telegram")
	require.NoError(t, err)
	_, err = s.StampSessionPrincipal(sess.Key, "owner")
	require.NoError(t, err)
	sess, err = s.GetSession(sess.Key)
	require.NoError(t, err)

	_, err = s.db.Exec(`DELETE FROM sessions WHERE key = ?`, sess.Key)
	require.NoError(t, err)
	_, err = s.AddMessage(sess.Key, "user", "synthetic", nil)
	require.Error(t, err, "the foreign key must refuse a message for a missing session")
	require.True(t, isForeignKeyError(err), "error: %v", err)

	m, err := s.AddMessageEnsureSession(sess, "user", "synthetic", nil)
	require.NoError(t, err)
	got, err := s.GetSession(sess.Key)
	require.NoError(t, err)
	require.Equal(t, "owner", got.Context[ContextPrincipal])
	require.Equal(t, "telegram", got.ChannelID)
	require.Equal(t, 1, countRows(t, s, `SELECT COUNT(*) FROM messages WHERE id = ?`, m.ID))

	// With the session present nothing is rewritten.
	_, err = s.AddMessageEnsureSession(&Session{Key: sess.Key, UserID: "x", ChannelID: "y"}, "user", "synthetic 2", nil)
	require.NoError(t, err)
	got, err = s.GetSession(sess.Key)
	require.NoError(t, err)
	require.Equal(t, "telegram", got.ChannelID)
	require.Equal(t, 2, countRows(t, s, `SELECT COUNT(*) FROM messages WHERE session_key = ?`, sess.Key))
}
