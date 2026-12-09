package surface

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Calls kept for a client that is not connected.
//
// A tool declared with "queue": true is one whose call is still worth
// carrying out later (a notification is; "speak now" is not). When such a
// call cannot reach a client that offers it, because that client is not
// connected, the call is kept under the client's name and sent the next
// time a client of that name connects, marked with when it was made. The
// agent is told it was queued, not delivered.
//
// The queue is small and short-lived on purpose: it is a courtesy for a
// phone in a pocket, not a message store.

const (
	maxQueuedPerClient = 20
	queuedCallTTL      = 7 * 24 * time.Hour
)

type queuedCall struct {
	// ID is the call's id when it was first sent to a client that did not
	// answer: the same id goes out again, so a client that did act on it
	// the first time can tell and skip it. Empty for a call never sent.
	ID       string                 `json:"id,omitempty"`
	Tool     string                 `json:"tool"`
	Args     map[string]interface{} `json:"args,omitempty"`
	QueuedAt time.Time              `json:"queued_at"`
}

var clientQueue = struct {
	sync.Mutex
	byClient map[string][]queuedCall
	path     string
}{byClient: map[string][]queuedCall{}}

// UseClientQueueFile makes path the place queued calls are saved (they hold
// what the agent wanted to tell the user, so the file is private) and loads
// what it holds. A missing file is not an error.
func UseClientQueueFile(path string) error {
	clientQueue.Lock()
	defer clientQueue.Unlock()
	clientQueue.path = path
	clientQueue.byClient = map[string][]queuedCall{}
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("surface: could not read queued client calls: %w", err)
	}
	var saved map[string][]queuedCall
	if err := json.Unmarshal(raw, &saved); err != nil {
		return fmt.Errorf("surface: queued client calls are not valid JSON: %w", err)
	}
	now := time.Now()
	for client, calls := range saved {
		if !ValidID(client) {
			continue
		}
		if kept := freshCalls(calls, now); len(kept) > 0 {
			clientQueue.byClient[client] = kept
		}
	}
	return nil
}

// freshCalls drops calls past their time and keeps the newest few.
func freshCalls(calls []queuedCall, now time.Time) []queuedCall {
	var kept []queuedCall
	for _, c := range calls {
		if now.Sub(c.QueuedAt) < queuedCallTTL {
			kept = append(kept, c)
		}
	}
	if len(kept) > maxQueuedPerClient {
		kept = kept[len(kept)-maxQueuedPerClient:]
	}
	return kept
}

// saveClientQueueLocked writes the queue, without what has expired for any
// client (one that never comes back would otherwise keep its calls in the
// file for good).
func saveClientQueueLocked() {
	now := time.Now()
	for client, calls := range clientQueue.byClient {
		if kept := freshCalls(calls, now); len(kept) > 0 {
			clientQueue.byClient[client] = kept
		} else {
			delete(clientQueue.byClient, client)
		}
	}
	if clientQueue.path == "" {
		return
	}
	raw, err := json.MarshalIndent(clientQueue.byClient, "", "  ")
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(clientQueue.path), 0o700); err != nil {
		return
	}
	tmp := clientQueue.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, clientQueue.path)
}

// enqueueClientCall keeps a call for client. The oldest is dropped when
// the client already has the most it may hold. id is the id the call was
// already sent under, or "".
func enqueueClientCall(client, id, tool string, args map[string]interface{}, now time.Time) {
	clientQueue.Lock()
	defer clientQueue.Unlock()
	calls := append(clientQueue.byClient[client], queuedCall{ID: id, Tool: tool, Args: args, QueuedAt: now})
	clientQueue.byClient[client] = freshCalls(calls, now)
	saveClientQueueLocked()
}

// takeQueuedCalls removes and returns what is waiting for client, oldest
// first, without what has expired.
func takeQueuedCalls(client string, now time.Time) []queuedCall {
	clientQueue.Lock()
	defer clientQueue.Unlock()
	calls := freshCalls(clientQueue.byClient[client], now)
	if _, had := clientQueue.byClient[client]; had {
		delete(clientQueue.byClient, client)
		saveClientQueueLocked()
	}
	return calls
}

// putBackQueuedCalls returns calls that could not be sent after all, ahead
// of anything queued since.
func putBackQueuedCalls(client string, calls []queuedCall, now time.Time) {
	if len(calls) == 0 {
		return
	}
	clientQueue.Lock()
	defer clientQueue.Unlock()
	merged := append(append([]queuedCall(nil), calls...), clientQueue.byClient[client]...)
	clientQueue.byClient[client] = freshCalls(merged, now)
	saveClientQueueLocked()
}

// QueuedClientCalls reports how many calls are waiting for client.
func QueuedClientCalls(client string) int {
	clientQueue.Lock()
	defer clientQueue.Unlock()
	return len(freshCalls(clientQueue.byClient[client], time.Now()))
}

// DeliverQueued sends a client that has just connected (and declared its
// tools) the calls kept for its name. A call for a tool the client no
// longer declares, or whose arguments its declaration no longer takes, is
// dropped. Nobody waits for the answers. It returns how many were sent.
//
// Delivery is at least once: a call kept because a connected client did
// not answer may have been carried out after all, and goes out again under
// the same call id.
func (h *Hub) DeliverQueued(target ClientTarget) int {
	h.calls.mu.Lock()
	dispatch := h.calls.dispatch
	h.calls.mu.Unlock()
	if dispatch == nil {
		return 0
	}
	now := time.Now()
	calls := takeQueuedCalls(target.Name, now)
	sent := 0
	for i, call := range calls {
		info, ok := clientToolOf(target.Name, call.Tool)
		if !ok || !info.queue || checkClientArgs(info, call.Args, h.store.lim) != nil {
			continue
		}
		id := call.ID
		if id == "" {
			id = newCallID()
		}
		out := OutgoingCall{ID: id, Tool: call.Tool, Args: call.Args, QueuedAt: call.QueuedAt}
		if !dispatch.Send(target, out) {
			// The connection went away again: keep this one and the rest.
			putBackQueuedCalls(target.Name, calls[i:], now)
			break
		}
		sent++
	}
	return sent
}
