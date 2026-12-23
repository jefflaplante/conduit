package surface

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sort"
	"sync"
	"time"
)

// Calling a client-declared tool. The hub finds the connected clients that
// offer the tool, checks the call against what each of them declared,
// sends it through the gateway's dispatcher and waits for the answers.

// ClientTarget is one connected client that offers a tool.
type ClientTarget struct {
	Key     string // identifies the connection; opaque to the hub
	Name    string // the client's name: its declarations are kept under it
	Watches bool   // it is showing the session the call came from
}

// ClientDispatcher is the gateway's side of a call.
type ClientDispatcher interface {
	// Targets lists the connected owner clients that declared tool.
	Targets(tool, sessionKey string) []ClientTarget
	// Send hands the call to one of them. It returns true only when the
	// frame was accepted for that connection; false means the call never
	// left the gateway (the connection is gone or not reading).
	Send(target ClientTarget, call OutgoingCall) bool
}

// OutgoingCall is one call on its way to a client.
type OutgoingCall struct {
	ID   string
	Tool string
	Args map[string]interface{}
	// QueuedAt is when the call was made, for one that waited for the
	// client to connect; zero for a call sent as it is made.
	QueuedAt time.Time
}

// ClientCallResult is one client's answer.
type ClientCallResult struct {
	Client string `json:"client"`
	OK     bool   `json:"ok"`
	Text   string `json:"text,omitempty"`  // what the client reports having done
	Error  string `json:"error,omitempty"` // why it did not, or what went wrong on the way
	// Queued: the client is not connected; the call is kept for when it
	// next connects. Nothing has happened on that device yet.
	Queued bool `json:"queued,omitempty"`

	// unreached: the client cannot have acted on the call, or its
	// connection ended before it answered. Another client may be tried.
	unreached bool
	// noAnswer: the call was sent and no answer came in time. The client
	// may or may not have acted on it.
	noAnswer bool
	// callID is the id the call went out under.
	callID string
}

// ErrNoClient: no connected client offers the tool, so nothing was done.
var ErrNoClient = errors.New("no connected device offers this tool")

// ClientCallTimeout bounds the wait for one client's answer.
var ClientCallTimeout = 15 * time.Second

type pendingCall struct {
	key    string // the connection the call was sent to
	answer chan ClientCallResult
}

type clientCalls struct {
	mu       sync.Mutex
	dispatch ClientDispatcher
	pending  map[string]*pendingCall
}

// SetClientDispatcher installs the gateway's dispatcher.
func (h *Hub) SetClientDispatcher(d ClientDispatcher) {
	h.calls.mu.Lock()
	h.calls.dispatch = d
	h.calls.mu.Unlock()
}

func newCallID() string {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "cc_" + hex.EncodeToString([]byte(time.Now().Format("150405.000000000")))
	}
	return "cc_" + hex.EncodeToString(raw[:])
}

// CallClients runs a client-declared tool.
//
// Clients of different names may declare the same tool differently (two
// versions of an app during a rollout), so the call is checked against the
// declaration of each connected client it could go to, and only goes to
// the ones whose declaration takes these arguments. It goes to all of
// them when every one of those declares deliver "all"; otherwise to one:
// a client showing the calling session first, and the next one when a
// client could not be reached.
//
// It returns a validation error when no connected client's declaration
// takes the arguments (or, with none connected, when the declaration the
// agent was told about does not), ErrNoClient when no connected client
// offers the tool, and otherwise the clients' results. sessionKey is the
// calling session ("" outside one).
func (h *Hub) CallClients(ctx context.Context, sessionKey, tool string, args map[string]interface{}) ([]ClientCallResult, error) {
	told, known := clientToolFor(tool)
	if !known {
		return nil, verr("tool", "%q is not a device tool (known: %s)", clip(tool, 40), joinOrNone(ClientToolNames()))
	}
	h.calls.mu.Lock()
	dispatch := h.calls.dispatch
	h.calls.mu.Unlock()

	var targets []ClientTarget
	if dispatch != nil {
		targets = dispatch.Targets(tool, sessionKey)
	}
	// A stable order, whatever order the gateway lists connections in.
	sort.SliceStable(targets, func(i, j int) bool {
		if targets[i].Watches != targets[j].Watches {
			return targets[i].Watches
		}
		if targets[i].Name != targets[j].Name {
			return targets[i].Name < targets[j].Name
		}
		return targets[i].Key < targets[j].Key
	})

	var accepted []ClientTarget
	var refused []ClientCallResult
	var firstErr error
	everyAll := true
	for _, target := range targets {
		info, ok := clientToolOf(target.Name, tool)
		if !ok {
			continue // withdrawn since that client connected
		}
		if err := checkClientArgs(info, args, h.store.lim); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			refused = append(refused, ClientCallResult{
				Client: target.Name,
				Error:  "its version of " + tool + " does not take these arguments: " + err.Error(),
			})
			continue
		}
		accepted = append(accepted, target)
		everyAll = everyAll && info.all
	}
	// Clients that offer the tool, asked for it to be kept, and are not
	// connected: the call waits for them. Not when the call goes to one
	// client and one is there to take it.
	var queued []ClientCallResult
	if len(accepted) == 0 || everyAll {
		connected := map[string]bool{}
		for _, target := range targets {
			connected[target.Name] = true
		}
		declaring := clientsDeclaring(tool)
		names := make([]string, 0, len(declaring))
		for name := range declaring {
			names = append(names, name)
		}
		sort.Strings(names)
		now := time.Now()
		for _, name := range names {
			info := declaring[name]
			if !info.queue || connected[name] || checkClientArgs(info, args, h.store.lim) != nil {
				continue
			}
			enqueueClientCall(name, "", tool, args, now)
			queued = append(queued, ClientCallResult{Client: name, Queued: true})
			h.noteQueued(name, tool)
		}
		// A client that connected between the look above and the call
		// being kept has already been handed its queue: hand it this one.
		if len(queued) > 0 && dispatch != nil {
			justQueued := map[string]bool{}
			for _, q := range queued {
				justQueued[q.Client] = true
			}
			for _, target := range dispatch.Targets(tool, sessionKey) {
				if justQueued[target.Name] {
					delete(justQueued, target.Name)
					h.DeliverQueued(target)
				}
			}
		}
	}
	if len(accepted) == 0 {
		if len(queued) > 0 {
			return append(queued, refused...), nil
		}
		if firstErr != nil {
			return nil, firstErr
		}
		// Nobody to send to. Still say so when the arguments are wrong, so
		// the agent does not learn it only once a device is back.
		if err := checkClientArgs(told, args, h.store.lim); err != nil {
			return nil, err
		}
		return nil, ErrNoClient
	}

	if everyAll {
		results := make([]ClientCallResult, len(accepted))
		var wg sync.WaitGroup
		for i, target := range accepted {
			wg.Add(1)
			go func(i int, target ClientTarget) {
				defer wg.Done()
				results[i] = h.callOne(ctx, dispatch, target, tool, args)
			}(i, target)
		}
		wg.Wait()
		h.keepUnanswered(results, tool, args)
		return append(append(results, queued...), refused...), nil
	}

	// One client: the first that can be reached. A client that was reached
	// and did not answer in time is not followed by another, since it may
	// still act on the call.
	var last ClientCallResult
	for _, target := range accepted {
		last = h.callOne(ctx, dispatch, target, tool, args)
		if !last.unreached {
			break
		}
	}
	one := []ClientCallResult{last}
	h.keepUnanswered(one, tool, args)
	return one, nil
}

// keepUnanswered queues a call for each client that was sent it and
// neither answered nor can have: typically a phone whose app the system
// suspended, which the gateway still counts as connected until a ping goes
// unanswered. Only for a tool that client declared with queue, and not
// when another connection of the same name did answer. The call keeps its
// id, since the client may have acted on it without the answer arriving.
func (h *Hub) keepUnanswered(results []ClientCallResult, tool string, args map[string]interface{}) {
	answered := map[string]bool{}
	for _, r := range results {
		if !r.unreached && !r.noAnswer {
			answered[r.Client] = true
		}
	}
	kept := map[string]bool{}
	now := time.Now()
	for i, r := range results {
		if !r.unreached && !r.noAnswer {
			continue
		}
		if answered[r.Client] {
			continue
		}
		info, ok := clientToolOf(r.Client, tool)
		if !ok || !info.queue {
			continue
		}
		if !kept[r.Client] {
			kept[r.Client] = true
			enqueueClientCall(r.Client, r.callID, tool, args, now)
		}
		results[i] = ClientCallResult{Client: r.Client, Queued: true}
	}
}

func joinOrNone(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	out := names[0]
	for _, n := range names[1:] {
		out += ", " + n
	}
	return out
}

func (h *Hub) callOne(ctx context.Context, dispatch ClientDispatcher, target ClientTarget, tool string, args map[string]interface{}) ClientCallResult {
	id := newCallID()
	call := &pendingCall{key: target.Key, answer: make(chan ClientCallResult, 1)}
	h.calls.mu.Lock()
	if h.calls.pending == nil {
		h.calls.pending = map[string]*pendingCall{}
	}
	h.calls.pending[id] = call
	h.calls.mu.Unlock()
	defer func() {
		h.calls.mu.Lock()
		delete(h.calls.pending, id)
		h.calls.mu.Unlock()
	}()

	if !dispatch.Send(target, OutgoingCall{ID: id, Tool: tool, Args: args}) {
		return ClientCallResult{Client: target.Name, Error: "could not be reached", unreached: true, callID: id}
	}
	timer := time.NewTimer(ClientCallTimeout)
	defer timer.Stop()
	select {
	case res := <-call.answer:
		res.Client = target.Name
		res.callID = id
		return res
	case <-timer.C:
		return ClientCallResult{Client: target.Name, Error: "no answer", noAnswer: true, callID: id}
	case <-ctx.Done():
		return ClientCallResult{Client: target.Name, Error: "cancelled"}
	}
}

// ResolveClientCall records a client's answer. key is the connection the
// answer came from: an answer from any other connection, or for a call
// that is not waiting, is ignored (false).
func (h *Hub) ResolveClientCall(key, callID string, ok bool, text, errText string) bool {
	h.calls.mu.Lock()
	call := h.calls.pending[callID]
	h.calls.mu.Unlock()
	if call == nil || call.key != key {
		return false
	}
	res := ClientCallResult{OK: ok, Text: clip(text, 500), Error: clip(errText, 500)}
	if !ok && res.Error == "" {
		res.Error = "the device reported a failure"
	}
	select {
	case call.answer <- res:
		return true
	default:
		return false
	}
}

// FailClientCalls ends every call waiting on a connection that has closed,
// so the turn does not wait out the timeout for an answer that cannot
// come. It returns how many calls it ended.
func (h *Hub) FailClientCalls(key string) int {
	h.calls.mu.Lock()
	var waiting []*pendingCall
	for _, call := range h.calls.pending {
		if call.key == key {
			waiting = append(waiting, call)
		}
	}
	h.calls.mu.Unlock()
	ended := 0
	for _, call := range waiting {
		select {
		case call.answer <- ClientCallResult{Error: "disconnected before answering", unreached: true}:
			ended++
		default:
		}
	}
	return ended
}
