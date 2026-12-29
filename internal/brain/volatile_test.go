package brain

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGatedPromotionAndVolatile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "brain.db")
	refuse := true
	open := func() *Brain {
		b, err := New(path, WithAutoPromote(false), WithAutoFlushInterval(0), WithGatedPromotion(func(_ *Brain, _ Entry, store func() error) error {
			if refuse {
				return errors.New("full")
			}
			return store()
		}))
		require.NoError(t, err)
		return b
	}
	b := open()
	ctx := context.Background()
	require.NoError(t, b.Store(ctx, "hot", "v", TierWorking, "tool"))
	require.NoError(t, b.Store(ctx, "cold", "v", TierWorking, "tool"))
	require.NoError(t, b.Push(ctx, "", "later"))
	uid := userIDFromCtx(ctx)

	v := b.TakeVolatile()
	require.NotNil(t, v)
	require.Nil(t, b.TakeVolatile())
	require.NoError(t, b.Close())
	b = open()
	defer b.Close()
	b.RestoreVolatile(nil)
	b.RestoreVolatile(v)
	require.True(t, wmHas(b, uid, "hot"))
	got, err := b.Pop(ctx, "")
	require.NoError(t, err)
	require.Equal(t, "later", got)

	b.mu.Lock()
	b.working[uid]["hot"].AccessCount = b.heatPromotionThreshold
	b.mu.Unlock()
	ageWM(b, uid, "hot", 100*time.Hour)
	ageWM(b, uid, "cold", 100*time.Hour)
	b.autoFlush()
	require.True(t, wmHas(b, uid, "hot"), "a refused promotion lost the fact")
	require.False(t, wmHas(b, uid, "cold"))
	require.False(t, wmTestLTMHas(t, b, "hot"))
	refuse = false
	b.autoFlush()
	require.False(t, wmHas(b, uid, "hot"))
	require.True(t, wmTestLTMHas(t, b, "hot"))
}
