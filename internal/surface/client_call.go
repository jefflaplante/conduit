package surface

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sync"
	"time"
)

// Calling a client-declared tool. The hub checks the call, picks the
// connected clients it goes to, sends it through the gateway's dispatcher
// and waits for each client's answer.

// ClientTarget is one connected client that offers a tool.
type ClientTarget struct {
	Key     string // identifies the connection; opaque to the hub
	Name    string // the client's name, e.g. for the result
	Watches bool   // it is showing the session the call came from
}

// ClientDispatcher is the gateway's side of a call.
type ClientDispatcher interface {
	// Targets lists the connected owner clients that declared tool.
	Targets(tool, sessionKey string) []ClientTarget
	// Send passes the call to one of them; false when it could not be sent.
	Send(target ClientTarget, callID, tool string, args map[string]interface{}) bool
}

// ClientCallResult is one client's answer.
type ClientCallResult struct {
	Client string `json:"client"`
	OK     bool   `json:"ok"`
	Text   string `json:"text,omitempty"`  // what the client reports having done
	Error  string `json:"error,omitempty"` // why it did not, or "no answer"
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

// CallClients runs a client-declared tool. It returns a validation error
// for a call the declaration does not allow, ErrNoClient when no connected
// client offers the tool, and otherwise one result per client the call was
// sent to. sessionKey is the calling session ("" outside one).
func (h *Hub) CallClients(ctx context.Context, sessionKey, tool string, args map[string]interface{}) ([]ClientCallResult, error) {
	info, err := validateClientCall(tool, args, h.store.lim)
	if err != nil {
		return nil, err
	}
	h.calls.mu.Lock()
	dispatch := h.calls.dispatch
	h.calls.mu.Unlock()
	if dispatch == nil {
		return nil, ErrNoClient
	}
	targets := dispatch.Targets(tool, sessionKey)
	if len(targets) == 0 {
		return nil, ErrNoClient
	}
	if !info.all {
		pick := targets[0]
		for _, t := range targets {
			if t.Watches {
				pick = t
				break
			}
		}
		targets = []ClientTarget{pick}
	}

	results := make([]ClientCallResult, len(targets))
	var wg sync.WaitGroup
	for i, target := range targets {
		wg.Add(1)
		go func(i int, target ClientTarget) {
			defer wg.Done()
			results[i] = h.callOne(ctx, dispatch, target, tool, args)
		}(i, target)
	}
	wg.Wait()
	return results, nil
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

	if !dispatch.Send(target, id, tool, args) {
		return ClientCallResult{Client: target.Name, Error: "could not be sent"}
	}
	timer := time.NewTimer(ClientCallTimeout)
	defer timer.Stop()
	select {
	case res := <-call.answer:
		res.Client = target.Name
		return res
	case <-timer.C:
		return ClientCallResult{Client: target.Name, Error: "no answer"}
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
