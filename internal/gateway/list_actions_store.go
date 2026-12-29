package gateway

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"conduit/internal/database"
	"conduit/internal/surface"
)

// The queue of row actions on home tile lists, in surface_item_actions
// (migration 25). The table is the only copy: the worker, the overlay sent
// to clients and the answers to resent frames are all read from it, so a
// restart loses nothing.

// Handler tiers.
const (
	itemTierLocal = "local"
	itemTierMQTT  = "mqtt"
	itemTierChain = "chain"
	// itemTierPlugin calls a tool of the plugin whose tile it is
	// (list_actions_plugin.go).
	itemTierPlugin = "plugin"
	// itemTierMemberPlugin is the same on a member's tile. It has a name
	// of its own so that a gateway from before members had tiles, started
	// on this database again, refuses the entry: it would make the call on
	// the owner's plugin.
	itemTierMemberPlugin = "member_plugin"
)

// itemEntry is one row of surface_item_actions.
type itemEntry struct {
	OpID, WidgetID, NodeID, ItemID string
	Action, Ref, Tier, Effect      string
	Flags                          map[string]bool
	State                          string
	Settled                        bool
	Attempts                       int
	EnqueuedAt, NotBefore          time.Time
	FinishedAt                     time.Time // zero while not finished
	Error, Client                  string
	// Binding is the handler's fixed arguments as JSON, decided when the
	// action was accepted: the publish with its templates filled in (mqtt),
	// the chain's name (chain). Empty for local.
	Binding string
}

// itemKey names one row of one list.
type itemKey struct{ widget, node, item string }

func (e itemEntry) key() itemKey { return itemKey{e.WidgetID, e.NodeID, e.ItemID} }

// itemFailedReason is all a client is told about a failure: the stored
// error text may quote a handler and stays in the gateway.
const itemFailedReason = "It did not go through"

// itemChainGateMark is in the stored error of an entry the chain gate
// stopped (runItemChain), and itemChainGateReason is what a client is told
// then: a fixed sentence too, but one the owner can act on.
const (
	itemChainGateMark   = "may not be run by a tap"
	itemChainGateReason = "Its chain needs your approval again"
)

// showsOutcome reports whether a row says that this entry was carried out
// once it is done: the action leaves the row in view and something away
// from the tile did the work (the agent, a chain, a publish). A local
// action, and any remove, shows on the row by itself; so does a plugin's
// call, whose tile is drawn again from the plugin before the row stops
// waiting (list_actions_plugin.go).
func (e itemEntry) showsOutcome() bool {
	switch e.Tier {
	case itemTierAgent:
		return e.Effect != "remove"
	case itemTierChain, itemTierMQTT:
		return e.Effect != "remove" && e.Effect != "set"
	}
	return false
}

// settledWhenDone reports whether a done entry has nothing left to say
// about its row: a keep that shows no outcome.
func (e itemEntry) settledWhenDone() bool {
	return e.Effect != "remove" && e.Effect != "set" && !e.showsOutcome()
}

func (e itemEntry) overlay() surface.ItemEntry {
	out := surface.ItemEntry{OpID: e.OpID, Action: e.Action, Effect: e.Effect, Flags: e.Flags, State: e.State}
	out.Wait = e.Tier == itemTierAgent
	if e.State == surface.ItemDone && e.showsOutcome() {
		out.Outcome = true
		if e.Tier == itemTierAgent {
			// The agent's own note, written for the owner and bounded
			// (cleanAgentNote). Other tiers keep no text for a success.
			out.Note = e.Error
		}
	}
	if e.State == surface.ItemFailed {
		out.Reason = itemFailedReason
		switch {
		case e.Tier == itemTierAgent && e.Error != "":
			// The agent's own reason, written for the owner and bounded
			// (cleanAgentReason).
			out.Reason = e.Error
		case strings.Contains(e.Error, itemChainGateMark):
			out.Reason = itemChainGateReason
		case (e.Tier == itemTierPlugin || e.Tier == itemTierMemberPlugin) && strings.HasPrefix(e.Error, itemPluginReasonMark):
			// The plugin's own reason for a tool failure (ok false), such
			// as "no entry found": one line, bounded.
			out.Reason = cleanAgentReason(strings.TrimPrefix(e.Error, itemPluginReasonMark))
		}
	}
	return out
}

// itemQueue reads and writes the table. mu serializes its writers; it is
// never held across a call into the surface hub.
type itemQueue struct {
	db  func() *sql.DB
	now func() time.Time
	mu  sync.Mutex
}

var errNoItemDB = errors.New("the gateway database is not open")

func (q *itemQueue) handle() (*sql.DB, error) {
	if q == nil || q.db == nil {
		return nil, errNoItemDB
	}
	db := q.db()
	if db == nil {
		return nil, errNoItemDB
	}
	return db, nil
}

const itemColumns = `op_id, widget_id, node_id, item_id, action, ref, tier, effect, flags, state, settled,
	attempts, enqueued_at, not_before, finished_at, error, client, binding`

type rowScanner interface{ Scan(dest ...any) error }

func scanItemEntry(r rowScanner) (itemEntry, error) {
	var (
		e                   itemEntry
		flags               string
		settled             int
		enqueued, notBefore string
		finished            sql.NullString
	)
	if err := r.Scan(&e.OpID, &e.WidgetID, &e.NodeID, &e.ItemID, &e.Action, &e.Ref, &e.Tier, &e.Effect, &flags,
		&e.State, &settled, &e.Attempts, &enqueued, &notBefore, &finished, &e.Error, &e.Client, &e.Binding); err != nil {
		return e, err
	}
	e.Settled = settled != 0
	if flags != "" {
		_ = json.Unmarshal([]byte(flags), &e.Flags)
	}
	e.EnqueuedAt, _ = database.ParseStoredTime(enqueued)
	e.NotBefore, _ = database.ParseStoredTime(notBefore)
	if finished.Valid {
		e.FinishedAt, _ = database.ParseStoredTime(finished.String)
	}
	return e, nil
}

func (q *itemQueue) query(where string, args ...any) ([]itemEntry, error) {
	db, err := q.handle()
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT `+itemColumns+` FROM surface_item_actions `+where+` ORDER BY enqueued_at, rowid`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []itemEntry
	for rows.Next() {
		e, err := scanItemEntry(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// get returns the entry with opID, or nil.
func (q *itemQueue) get(opID string) (*itemEntry, error) {
	found, err := q.query(`WHERE op_id = ?`, opID)
	if err != nil || len(found) == 0 {
		return nil, err
	}
	return &found[0], nil
}

// enqueue adds e as a queued entry. When its op id is already known the
// stored entry is returned and nothing changes. code is busy when the row
// has a remove waiting, unknown_item when a remove on it was done (the row
// is hidden). An earlier failure on the row is settled: this is the retry.
// So is the outcome a finished action left on the row.
func (q *itemQueue) enqueue(e itemEntry) (existing *itemEntry, code string, err error) {
	db, err := q.handle()
	if err != nil {
		return nil, "", err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if existing, err = q.get(e.OpID); err != nil || existing != nil {
		return existing, "", err
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = tx.Rollback() }()
	// A row is busy while a remove of it waits or runs (and gone once it
	// is done), and while a plugin's keep on it waits or runs: that call
	// changes what the row is, so a second gesture made before it has run
	// would act on the row as it was (a strike after a done fails in the
	// plugin). Compose lines share one item id and are never busy.
	rows, err := tx.Query(`SELECT state FROM surface_item_actions
		WHERE widget_id = ? AND node_id = ? AND item_id = ? AND settled = 0
		AND ((effect = 'remove' AND state IN ('queued', 'claimed', 'done'))
		  OR (tier IN (?, ?) AND effect = 'keep' AND action != ? AND state IN ('queued', 'claimed')))`,
		e.WidgetID, e.NodeID, e.ItemID, itemTierPlugin, itemTierMemberPlugin, surface.ComposeAction)
	if err != nil {
		return nil, "", err
	}
	for rows.Next() {
		var state string
		if err := rows.Scan(&state); err != nil {
			rows.Close()
			return nil, "", err
		}
		if state == surface.ItemDone {
			code = surface.ItemCodeUnknownItem
		} else {
			code = "busy"
			break
		}
	}
	rows.Close()
	if code != "" {
		return nil, code, nil
	}
	if _, err := tx.Exec(`UPDATE surface_item_actions SET settled = 1
		WHERE widget_id = ? AND node_id = ? AND item_id = ? AND settled = 0
		AND (state = 'failed' OR (state = 'done' AND effect NOT IN ('remove', 'set')))`, e.WidgetID, e.NodeID, e.ItemID); err != nil {
		return nil, "", err
	}
	flags := ""
	if len(e.Flags) > 0 {
		raw, _ := json.Marshal(e.Flags)
		flags = string(raw)
	}
	if _, err := tx.Exec(`INSERT INTO surface_item_actions
		(op_id, widget_id, node_id, item_id, action, ref, tier, effect, flags, state, enqueued_at, not_before, client, binding)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'queued', ?, ?, ?, ?)`,
		e.OpID, e.WidgetID, e.NodeID, e.ItemID, e.Action, e.Ref, e.Tier, e.Effect, flags,
		database.FormatStoredTime(e.EnqueuedAt), database.FormatStoredTime(e.NotBefore), e.Client, e.Binding); err != nil {
		return nil, "", err
	}
	return nil, "", tx.Commit()
}

// cancel takes back the entry opID if it is still queued. It returns the
// entry as it then stands (nil: no such op) and whether this call
// cancelled it.
func (q *itemQueue) cancel(opID string) (*itemEntry, bool, error) {
	db, err := q.handle()
	if err != nil {
		return nil, false, err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	res, err := db.Exec(`UPDATE surface_item_actions SET state = 'cancelled', settled = 1, finished_at = ?
		WHERE op_id = ? AND state = 'queued'`, database.FormatStoredTime(q.now()), opID)
	if err != nil {
		return nil, false, err
	}
	n, _ := res.RowsAffected()
	e, err := q.get(opID)
	return e, n > 0, err
}

// itemLease is how long a claimed entry is the worker's before it may be
// claimed again.
const itemLease = 10 * time.Minute

// claimDue claims, for every tile, its oldest waiting entry when that
// entry's time has come and no entry of the tile is in flight. Entries
// that wait for the agent are not the worker's and do not hold up the
// others (list_actions_agent_store.go). Entries of
// a tile run strictly in the order they were queued: a later entry never
// passes an earlier one that is still waiting.
func (q *itemQueue) claimDue() ([]itemEntry, error) {
	db, err := q.handle()
	if err != nil {
		return nil, err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	open, err := q.query(`WHERE state IN ('queued', 'claimed') AND tier != 'agent'`)
	if err != nil {
		return nil, err
	}
	now := q.now()
	seen := map[string]bool{}
	var claimed []itemEntry
	for _, e := range open {
		if seen[e.WidgetID] {
			continue
		}
		seen[e.WidgetID] = true
		if e.State != surface.ItemQueued || e.NotBefore.After(now) {
			continue
		}
		if _, err := db.Exec(`UPDATE surface_item_actions
			SET state = 'claimed', claimed_at = ?, lease_until = ?, attempts = attempts + 1
			WHERE op_id = ? AND state = 'queued'`,
			database.FormatStoredTime(now), database.FormatStoredTime(now.Add(itemLease)), e.OpID); err != nil {
			return claimed, err
		}
		e.State = surface.ItemClaimed
		e.Attempts++
		claimed = append(claimed, e)
	}
	return claimed, nil
}

// finish records how a claimed entry ended: done or failed. A finished
// keep that shows no outcome changes nothing about its row any more and is
// settled at once; one that does is settled like a finished remove, when
// its time is up (expireItemTombstones).
func (q *itemQueue) finish(e itemEntry, state, errText string) error {
	db, err := q.handle()
	if err != nil {
		return err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	settled := 0
	if state == surface.ItemDone && e.settledWhenDone() {
		settled = 1
	}
	_, err = db.Exec(`UPDATE surface_item_actions
		SET state = ?, finished_at = ?, lease_until = NULL, error = ?, settled = MAX(settled, ?)
		WHERE op_id = ? AND state = 'claimed'`,
		state, database.FormatStoredTime(q.now()), clipItemError(errText), settled, e.OpID)
	return err
}

// retryLater puts a claimed entry back in the queue, not to be claimed
// before notBefore.
func (q *itemQueue) retryLater(opID string, notBefore time.Time, errText string) error {
	db, err := q.handle()
	if err != nil {
		return err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	_, err = db.Exec(`UPDATE surface_item_actions
		SET state = 'queued', not_before = ?, lease_until = NULL, error = ?
		WHERE op_id = ? AND state = 'claimed'`, database.FormatStoredTime(notBefore), clipItemError(errText), opID)
	return err
}

func clipItemError(s string) string {
	if len(s) > 300 {
		return s[:300]
	}
	return s
}

// requeueClaimed puts claimed entries back in the queue: all of them at
// startup (whoever claimed them is gone), otherwise those whose lease ran
// out. The attempt already counted stays counted.
func (q *itemQueue) requeueClaimed(all bool) (int64, error) {
	db, err := q.handle()
	if err != nil {
		return 0, err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	where := `state = 'claimed'`
	args := []any{}
	if !all {
		where += ` AND lease_until IS NOT NULL AND lease_until <= ?`
		args = append(args, database.FormatStoredTime(q.now()))
	}
	res, err := db.Exec(`UPDATE surface_item_actions SET state = 'queued', lease_until = NULL WHERE `+where, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// unsettled returns the entries that still change how a row is shown, for
// one tile or (widgetID "") all, oldest first.
func (q *itemQueue) unsettled(widgetID string) ([]itemEntry, error) {
	if widgetID == "" {
		return q.query(`WHERE settled = 0 AND state != 'cancelled'`)
	}
	return q.query(`WHERE settled = 0 AND state != 'cancelled' AND widget_id = ?`, widgetID)
}

// statesOf is the overlay of every row that has one on person who's home
// ("" for the owner's), for one tile or all of theirs, named by the tiles'
// own ids.
func (q *itemQueue) statesOf(who, widgetID string) []surface.ItemState {
	if widgetID != "" {
		widgetID = tileKey(who, widgetID)
	}
	entries, err := q.unsettled(widgetID)
	if err != nil || len(entries) == 0 {
		return nil
	}
	var order []itemKey
	byRow := map[itemKey][]surface.ItemEntry{}
	for _, e := range entries {
		k := e.key()
		of, id := surface.SplitTileKey(k.widget)
		if of != who {
			continue
		}
		k.widget = id
		if _, ok := byRow[k]; !ok {
			order = append(order, k)
		}
		byRow[k] = append(byRow[k], e.overlay())
	}
	var out []surface.ItemState
	for _, k := range order {
		st := surface.ComposeItemState(byRow[k])
		if st.Empty() {
			continue
		}
		st.WidgetID, st.NodeID, st.ItemID = k.widget, k.node, k.item
		out = append(out, st)
	}
	return out
}

// stateOf is the overlay of one row.
func (q *itemQueue) stateOf(k itemKey) surface.ItemState {
	entries, err := q.query(`WHERE settled = 0 AND state != 'cancelled' AND widget_id = ? AND node_id = ? AND item_id = ?`,
		k.widget, k.node, k.item)
	if err != nil {
		return surface.ItemState{}
	}
	over := make([]surface.ItemEntry, 0, len(entries))
	for _, e := range entries {
		over = append(over, e.overlay())
	}
	return surface.ComposeItemState(over)
}

// settle marks entries as no longer changing how their row is shown.
func (q *itemQueue) settle(opIDs []string) error {
	if len(opIDs) == 0 {
		return nil
	}
	db, err := q.handle()
	if err != nil {
		return err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, id := range opIDs {
		if _, err := db.Exec(`UPDATE surface_item_actions SET settled = 1 WHERE op_id = ?`, id); err != nil {
			return err
		}
	}
	return nil
}

// dropWidget ends everything about a tile that is gone (widgetID "": every
// one of the owner's tiles; a member's go by their keys): waiting entries are cancelled and nothing of it is shown.
func (q *itemQueue) dropWidget(widgetID string) error {
	db, err := q.handle()
	if err != nil {
		return err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	where, args := `instr(widget_id, ':') = 0`, []any{}
	if widgetID != "" {
		where, args = `widget_id = ?`, []any{widgetID}
	}
	if _, err := db.Exec(`UPDATE surface_item_actions SET state = 'cancelled', finished_at = ?
		WHERE state = 'queued' AND `+where, append([]any{database.FormatStoredTime(q.now())}, args...)...); err != nil {
		return err
	}
	_, err = db.Exec(`UPDATE surface_item_actions SET settled = 1 WHERE settled = 0 AND `+where, args...)
	return err
}

// forgetPlugin deletes every entry on member who's tiles of plugin, with
// the arguments kept in it.
func (q *itemQueue) forgetPlugin(who, plugin string) error {
	db, err := q.handle()
	if err != nil {
		return err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	prefix := surface.MemberTileKey(who, surface.PluginTileID(plugin, ""))
	_, err = db.Exec(`DELETE FROM surface_item_actions WHERE substr(widget_id, 1, ?) = ?`, len(prefix), prefix)
	return err
}

// nextWake is when the worker next has something to do: a tile's oldest
// waiting entry comes due, a lease runs out, or a finished entry stops
// hiding its row (ttl after it finished). Zero when there is nothing.
func (q *itemQueue) nextWake(ttl time.Duration) time.Time {
	var next time.Time
	note := func(t time.Time) {
		if !t.IsZero() && (next.IsZero() || t.Before(next)) {
			next = t
		}
	}
	open, err := q.query(`WHERE state IN ('queued', 'claimed') AND tier != 'agent'`)
	if err != nil {
		return next
	}
	seen := map[string]bool{}
	for _, e := range open {
		if seen[e.WidgetID] {
			continue
		}
		seen[e.WidgetID] = true
		if e.State == surface.ItemQueued {
			note(e.NotBefore)
		} else {
			note(q.now().Add(itemLease))
		}
	}
	done, err := q.query(`WHERE settled = 0 AND state = 'done'`)
	if err != nil {
		return next
	}
	for _, e := range done {
		note(e.FinishedAt.Add(ttl))
	}
	return next
}
