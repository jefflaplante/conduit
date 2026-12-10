package gateway

import (
	"context"
	"errors"
	"fmt"
	"time"

	"conduit/internal/brain"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/tools/types"
)

// memberBrain is types.BrainService over one member's own brain.db
// (multi-user phase 2). Every call checks the registry, opens the Brain if
// needed and releases it after; writes check the member's limits first and
// are recorded in the member audit log (metadata only). Operations that
// work on the whole database for the owner (consolidation, the graph, the
// working-memory dump) are not offered.
type memberBrain struct {
	s *memberStores
	p principal.Principal
}

// Bounds on one member fact. The owner's Brain has none; a member's text
// is kept small because it is shown back in their prompt.
const (
	memberBrainMaxKey   = 200
	memberBrainMaxValue = 4000
)

// Member Brain refusals (their text is shown to the model).
var (
	errMemberBrainFull    = errors.New("this member's memory holds as many facts as the limit allows; delete some first")
	errMemberBrainTooLong = fmt.Errorf("a memory key is at most %d characters and a value at most %d", memberBrainMaxKey, memberBrainMaxValue)
	errMemberBrainOp      = errors.New("not available for a member's memory")
)

// with runs fn on the member's open Brain.
func (m *memberBrain) with(fn func(a *brainAdapter, b *brain.Brain, mem members.Member) error) error {
	b, mem, release, err := m.s.acquireBrain(m.p)
	if err != nil {
		return err
	}
	defer release()
	return fn(newBrainAdapter(b), b, mem)
}

// checkWrite refuses a write of entries (key, value, long-term?) that
// breaks a limit: sizes, the member directory's size, and the number of
// long-term facts (a key already stored does not count again).
func (m *memberBrain) checkWrite(ctx context.Context, b *brain.Brain, mem members.Member, keys, values []string, longTerm bool) error {
	lim := mem.Limits.Effective()
	growth := int64(0)
	for i := range keys {
		if keys[i] == "" || len(keys[i]) > memberBrainMaxKey || len(values[i]) > memberBrainMaxValue {
			return errMemberBrainTooLong
		}
		growth += int64(len(keys[i]) + len(values[i]))
	}
	dir, err := m.s.memberDir(m.p.ID)
	if err != nil {
		return err
	}
	used, err := members.DirBytes(dir)
	if err != nil {
		return err
	}
	if used+growth > lim.MaxStoreBytes {
		return fmt.Errorf("%w (%d of %d bytes)", members.ErrStoreFull, used, lim.MaxStoreBytes)
	}
	if !longTerm {
		return nil
	}
	var count int
	if err := b.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM brain_ltm`).Scan(&count); err != nil {
		return err
	}
	added := 0
	for _, k := range keys {
		var exists int
		if err := b.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM brain_ltm WHERE key = ?`, k).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			added++
		}
	}
	if count+added > lim.MaxBrainEntries {
		return fmt.Errorf("%w (%d)", errMemberBrainFull, lim.MaxBrainEntries)
	}
	return nil
}

// recordWrite audits a successful write (sizes only).
func (m *memberBrain) recordWrite(ctx context.Context, action string, bytes int) {
	m.s.audit(members.Event{Event: members.EventMemoryWrite, Principal: m.p.ID, Tool: "Brain", Action: action,
		Bytes: bytes, SessionKey: types.RequestSessionKey(ctx), OK: members.Bool(true)})
}

func (m *memberBrain) Store(ctx context.Context, key, value string, tier types.BrainTier, source string, opts ...types.BrainStoreOption) error {
	return m.with(func(a *brainAdapter, b *brain.Brain, mem members.Member) error {
		if err := m.checkWrite(ctx, b, mem, []string{key}, []string{value}, tier == types.BrainTierLongTerm); err != nil {
			return err
		}
		if err := a.Store(ctx, key, value, tier, source, opts...); err != nil {
			return err
		}
		m.recordWrite(ctx, "brain.store", len(key)+len(value))
		return nil
	})
}

func (m *memberBrain) StoreWithTTL(ctx context.Context, key, value string, tier types.BrainTier, source string, ttl time.Duration) error {
	return m.with(func(a *brainAdapter, b *brain.Brain, mem members.Member) error {
		if err := m.checkWrite(ctx, b, mem, []string{key}, []string{value}, tier == types.BrainTierLongTerm); err != nil {
			return err
		}
		if err := a.StoreWithTTL(ctx, key, value, tier, source, ttl); err != nil {
			return err
		}
		m.recordWrite(ctx, "brain.store", len(key)+len(value))
		return nil
	})
}

func (m *memberBrain) StoreBulk(ctx context.Context, entries []types.BrainBulkEntry) error {
	return m.with(func(a *brainAdapter, b *brain.Brain, mem members.Member) error {
		var ltmKeys, ltmVals, wmKeys, wmVals []string
		size := 0
		for _, e := range entries {
			size += len(e.Key) + len(e.Value)
			if e.Tier == types.BrainTierLongTerm {
				ltmKeys, ltmVals = append(ltmKeys, e.Key), append(ltmVals, e.Value)
			} else {
				wmKeys, wmVals = append(wmKeys, e.Key), append(wmVals, e.Value)
			}
		}
		if err := m.checkWrite(ctx, b, mem, wmKeys, wmVals, false); err != nil {
			return err
		}
		if err := m.checkWrite(ctx, b, mem, ltmKeys, ltmVals, true); err != nil {
			return err
		}
		if err := a.StoreBulk(ctx, entries); err != nil {
			return err
		}
		m.recordWrite(ctx, "brain.store_bulk", size)
		return nil
	})
}

func (m *memberBrain) Get(ctx context.Context, key string) (out *types.BrainEntry, err error) {
	err = m.with(func(a *brainAdapter, _ *brain.Brain, _ members.Member) error {
		out, err = a.Get(ctx, key)
		return err
	})
	return out, err
}

func (m *memberBrain) Recall(ctx context.Context, query string, limit int) (out []*types.BrainEntry, err error) {
	err = m.with(func(a *brainAdapter, _ *brain.Brain, _ members.Member) error {
		out, err = a.Recall(ctx, query, limit)
		return err
	})
	return out, err
}

func (m *memberBrain) RecallWithContext(ctx context.Context, query string, limit int, contextStr string) (out []*types.BrainEntry, err error) {
	err = m.with(func(a *brainAdapter, _ *brain.Brain, _ members.Member) error {
		out, err = a.RecallWithContext(ctx, query, limit, contextStr)
		return err
	})
	return out, err
}

func (m *memberBrain) RecallWithCluster(ctx context.Context, query string, limit int) (out *types.BrainClusterResult, err error) {
	err = m.with(func(a *brainAdapter, _ *brain.Brain, _ members.Member) error {
		out, err = a.RecallWithCluster(ctx, query, limit)
		return err
	})
	return out, err
}

func (m *memberBrain) List(ctx context.Context, prefix, sourcePrefix string) (out []*types.BrainEntry, err error) {
	err = m.with(func(a *brainAdapter, _ *brain.Brain, _ members.Member) error {
		out, err = a.List(ctx, prefix, sourcePrefix)
		return err
	})
	return out, err
}

func (m *memberBrain) ListGraph(context.Context, types.BrainGraphOptions) (*types.BrainGraph, error) {
	return nil, errMemberBrainOp
}

func (m *memberBrain) Delete(ctx context.Context, key string) error {
	return m.with(func(a *brainAdapter, _ *brain.Brain, _ members.Member) error {
		if err := a.Delete(ctx, key); err != nil {
			return err
		}
		m.recordWrite(ctx, "brain.delete", 0)
		return nil
	})
}

func (m *memberBrain) Push(ctx context.Context, userID, value string) error {
	return m.with(func(a *brainAdapter, b *brain.Brain, mem members.Member) error {
		if err := m.checkWrite(ctx, b, mem, []string{"scratch"}, []string{value}, false); err != nil {
			return err
		}
		return a.Push(ctx, userID, value)
	})
}

func (m *memberBrain) Pop(ctx context.Context, userID string) (out string, err error) {
	err = m.with(func(a *brainAdapter, _ *brain.Brain, _ members.Member) error {
		out, err = a.Pop(ctx, userID)
		return err
	})
	return out, err
}

func (m *memberBrain) Peek(ctx context.Context, userID string) (out string, err error) {
	err = m.with(func(a *brainAdapter, _ *brain.Brain, _ members.Member) error {
		out, err = a.Peek(ctx, userID)
		return err
	})
	return out, err
}

func (m *memberBrain) Promote(ctx context.Context, key string) error {
	return m.with(func(a *brainAdapter, b *brain.Brain, mem members.Member) error {
		if err := m.checkWrite(ctx, b, mem, []string{key}, []string{""}, true); err != nil {
			return err
		}
		if err := a.Promote(ctx, key); err != nil {
			return err
		}
		m.recordWrite(ctx, "brain.promote", 0)
		return nil
	})
}

func (m *memberBrain) Consolidate(context.Context, bool) (*types.ConsolidationReport, error) {
	return nil, errMemberBrainOp
}

func (m *memberBrain) WorkingMemoryEntries(context.Context) []*types.BrainEntry { return nil }

func (m *memberBrain) Status(ctx context.Context) (out *types.BrainStatus, err error) {
	err = m.with(func(a *brainAdapter, _ *brain.Brain, _ members.Member) error {
		out, err = a.Status(ctx)
		return err
	})
	return out, err
}

// Close does nothing: the stores own the Brain (memberStores.Close).
func (m *memberBrain) Close() error { return nil }
