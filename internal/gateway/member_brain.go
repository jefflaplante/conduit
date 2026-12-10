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
// needed and releases it after. Writes take the member's write lock (the
// same lock notes writes take), check the registry again and every limit
// under it, then write: parallel calls cannot pass a cap between check and
// write. Writes are recorded in the member audit log (sizes only). Errors
// that could carry a host path are replaced by a generic one (safeErr).
// Operations that work on the whole database for the owner
// (consolidation, the graph, the working-memory dump) are not offered.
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
	errMemberBrainTooLong = fmt.Errorf("a memory key is 1-%d characters and a value at most %d", memberBrainMaxKey, memberBrainMaxValue)
	errMemberBrainOp      = errors.New("not available for a member's memory")
	errMemberWorkingFull  = fmt.Errorf("working memory is full (%d facts); store with tier=longterm or forget some", memberMaxWorking)
	errMemberScratchFull  = fmt.Errorf("the scratchpad is full (%d items); pop some first", memberMaxScratch)
)

// read runs fn on the member's open Brain.
func (m *memberBrain) read(op string, fn func(a *brainAdapter) error) error {
	b, _, _, release, err := m.s.acquireBrain(m.p)
	if err != nil {
		return m.s.safeErr(m.p, op, err)
	}
	defer release()
	return m.s.safeErr(m.p, op, fn(newBrainAdapter(b)))
}

// write runs fn under the member's write lock after checking the registry
// again (a member removed or turned off while the call waited is refused).
func (m *memberBrain) write(op string, fn func(a *brainAdapter, b *brain.Brain, mem members.Member) error) error {
	b, _, st, release, err := m.s.acquireBrain(m.p)
	if err != nil {
		return m.s.safeErr(m.p, op, err)
	}
	defer release()
	st.writeMu.Lock()
	defer st.writeMu.Unlock()
	mem, err := m.s.check(m.p)
	if err != nil {
		return m.s.safeErr(m.p, op, err)
	}
	return m.s.safeErr(m.p, op, fn(newBrainAdapter(b), b, mem))
}

// checkLTM refuses long-term writes of keys/values that break a limit:
// sizes, the member directory's size (database, WAL and archive included),
// and the number of long-term facts (a key already stored does not count
// again). Called under the write lock.
func (m *memberBrain) checkLTM(ctx context.Context, b *brain.Brain, mem members.Member, keys, values []string) error {
	if err := checkFactSizes(keys, values); err != nil {
		return err
	}
	if err := m.checkStoreBytes(ctx, b, mem, keys, values); err != nil {
		return err
	}
	lim := mem.Limits.Effective()
	var count int
	if err := b.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM brain_ltm`).Scan(&count); err != nil {
		return err
	}
	added := 0
	seen := map[string]bool{}
	for _, k := range keys {
		if seen[k] {
			continue
		}
		seen[k] = true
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

// checkWM refuses working-memory writes past the member's working cap
// (memory only, never persisted). Called under the write lock.
func (m *memberBrain) checkWM(ctx context.Context, a *brainAdapter, keys, values []string) error {
	if err := checkFactSizes(keys, values); err != nil {
		return err
	}
	st, err := a.Status(ctx)
	if err != nil {
		return err
	}
	if st.WMEntries+len(keys) > memberMaxWorking {
		return errMemberWorkingFull
	}
	return nil
}

func checkFactSizes(keys, values []string) error {
	for i := range keys {
		if keys[i] == "" || len(keys[i]) > memberBrainMaxKey || len(values[i]) > memberBrainMaxValue {
			return errMemberBrainTooLong
		}
	}
	return nil
}

// checkStoreBytes refuses a write that would grow the member directory
// past max_store_bytes. When over, the WAL is checkpointed first, so a
// large WAL that would shrink does not refuse writes for long. Reads are
// never refused.
func (m *memberBrain) checkStoreBytes(ctx context.Context, b *brain.Brain, mem members.Member, keys, values []string) error {
	lim := mem.Limits.Effective()
	growth := int64(0)
	for i := range keys {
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
	if used+growth <= lim.MaxStoreBytes {
		return nil
	}
	if _, err := b.DB().ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err == nil {
		if used, err = members.DirBytes(dir); err != nil {
			return err
		}
	}
	if used+growth > lim.MaxStoreBytes {
		return fmt.Errorf("%w (%d of %d bytes)", members.ErrStoreFull, used, lim.MaxStoreBytes)
	}
	return nil
}

// recordWrite audits a successful write (sizes only).
func (m *memberBrain) recordWrite(ctx context.Context, action string, bytes int) {
	m.s.audit(members.Event{Event: members.EventMemoryWrite, Principal: m.p.ID, Tool: "Brain", Action: action,
		Bytes: bytes, SessionKey: types.RequestSessionKey(ctx), OK: members.Bool(true)})
}

func (m *memberBrain) checkTier(ctx context.Context, a *brainAdapter, b *brain.Brain, mem members.Member, tier types.BrainTier, key, value string) error {
	if tier == types.BrainTierLongTerm {
		return m.checkLTM(ctx, b, mem, []string{key}, []string{value})
	}
	if err := m.checkWM(ctx, a, []string{key}, []string{value}); err != nil {
		return err
	}
	return m.checkStoreBytes(ctx, b, mem, []string{key}, []string{value})
}

func (m *memberBrain) Store(ctx context.Context, key, value string, tier types.BrainTier, source string, opts ...types.BrainStoreOption) error {
	return m.write("brain.store", func(a *brainAdapter, b *brain.Brain, mem members.Member) error {
		if err := m.checkTier(ctx, a, b, mem, tier, key, value); err != nil {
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
	return m.write("brain.store", func(a *brainAdapter, b *brain.Brain, mem members.Member) error {
		if err := m.checkTier(ctx, a, b, mem, tier, key, value); err != nil {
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
	return m.write("brain.store_bulk", func(a *brainAdapter, b *brain.Brain, mem members.Member) error {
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
		if err := m.checkWM(ctx, a, wmKeys, wmVals); err != nil {
			return err
		}
		if len(ltmKeys) > 0 {
			if err := m.checkLTM(ctx, b, mem, ltmKeys, ltmVals); err != nil {
				return err
			}
		}
		if err := m.checkStoreBytes(ctx, b, mem, append(ltmKeys, wmKeys...), append(ltmVals, wmVals...)); err != nil {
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
	err = m.read("brain.get", func(a *brainAdapter) error {
		out, err = a.Get(ctx, key)
		return err
	})
	return out, err
}

func (m *memberBrain) Recall(ctx context.Context, query string, limit int) (out []*types.BrainEntry, err error) {
	err = m.read("brain.recall", func(a *brainAdapter) error {
		out, err = a.Recall(ctx, query, limit)
		return err
	})
	return out, err
}

func (m *memberBrain) RecallWithContext(ctx context.Context, query string, limit int, contextStr string) (out []*types.BrainEntry, err error) {
	err = m.read("brain.recall", func(a *brainAdapter) error {
		out, err = a.RecallWithContext(ctx, query, limit, contextStr)
		return err
	})
	return out, err
}

func (m *memberBrain) RecallWithCluster(ctx context.Context, query string, limit int) (out *types.BrainClusterResult, err error) {
	err = m.read("brain.recall", func(a *brainAdapter) error {
		out, err = a.RecallWithCluster(ctx, query, limit)
		return err
	})
	return out, err
}

func (m *memberBrain) List(ctx context.Context, prefix, sourcePrefix string) (out []*types.BrainEntry, err error) {
	err = m.read("brain.list", func(a *brainAdapter) error {
		out, err = a.List(ctx, prefix, sourcePrefix)
		return err
	})
	return out, err
}

func (m *memberBrain) ListGraph(context.Context, types.BrainGraphOptions) (*types.BrainGraph, error) {
	return nil, errMemberBrainOp
}

func (m *memberBrain) Delete(ctx context.Context, key string) error {
	return m.write("brain.delete", func(a *brainAdapter, _ *brain.Brain, _ members.Member) error {
		if err := a.Delete(ctx, key); err != nil {
			return err
		}
		m.recordWrite(ctx, "brain.delete", 0)
		return nil
	})
}

func (m *memberBrain) Push(ctx context.Context, userID, value string) error {
	return m.write("brain.push", func(a *brainAdapter, _ *brain.Brain, _ members.Member) error {
		if len(value) > memberBrainMaxValue {
			return errMemberBrainTooLong
		}
		st, err := a.Status(ctx)
		if err != nil {
			return err
		}
		if st.ScratchDepth >= memberMaxScratch {
			return errMemberScratchFull
		}
		return a.Push(ctx, userID, value)
	})
}

func (m *memberBrain) Pop(ctx context.Context, userID string) (out string, err error) {
	err = m.read("brain.pop", func(a *brainAdapter) error {
		out, err = a.Pop(ctx, userID)
		return err
	})
	return out, err
}

func (m *memberBrain) Peek(ctx context.Context, userID string) (out string, err error) {
	err = m.read("brain.peek", func(a *brainAdapter) error {
		out, err = a.Peek(ctx, userID)
		return err
	})
	return out, err
}

func (m *memberBrain) Promote(ctx context.Context, key string) error {
	return m.write("brain.promote", func(a *brainAdapter, b *brain.Brain, mem members.Member) error {
		if err := m.checkLTM(ctx, b, mem, []string{key}, []string{""}); err != nil {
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
	err = m.read("brain.status", func(a *brainAdapter) error {
		out, err = a.Status(ctx)
		return err
	})
	return out, err
}

// Close does nothing: the stores own the Brain (memberStores.Close).
func (m *memberBrain) Close() error { return nil }
