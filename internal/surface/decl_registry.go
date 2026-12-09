package surface

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// declRegistry keeps what each client name declared, node types
// (client_nodes.go) or tools (client_tools.go), in the order the clients
// last declared, and saves it to a file. The two kinds share everything
// here; each adds its own check of a declaration and its own lookup table,
// rebuilt under the registry's lock whenever the declarations change.
type declRegistry[T any] struct {
	sync.RWMutex
	byClient map[string][]T
	order    []string // client names, least recently declared first
	path     string   // where it is saved; "" = not saved
}

// maxDeclaringClients bounds how many client names a registry keeps.
const maxDeclaringClients = 8

// errTooManyClients: the registry is full of clients that are connected, so
// a new one cannot be added without taking a live client's declarations.
var errTooManyClients = errors.New("too many connected clients already declare these; none can be dropped")

// clientLive tells a registry which client names are connected right now.
// A connected client's declarations are never dropped to make room: its
// connection would keep offering what the registry no longer knows.
var clientLive struct {
	sync.RWMutex
	fn func(name string) bool
}

// SetClientLiveness installs the gateway's "is a client of this name
// connected" check. Without one, no client counts as connected.
func SetClientLiveness(fn func(name string) bool) {
	clientLive.Lock()
	clientLive.fn = fn
	clientLive.Unlock()
}

func liveClients(names []string) map[string]bool {
	clientLive.RLock()
	fn := clientLive.fn
	clientLive.RUnlock()
	live := map[string]bool{}
	if fn == nil {
		return live
	}
	for _, name := range names {
		if fn(name) {
			live[name] = true
		}
	}
	return live
}

// declare replaces what client declared with clean (already checked) and
// calls rebuild under the lock when anything changed. An empty clean
// withdraws the client. It refuses, changing nothing, only when the
// client is new, the registry is full, and every client in it is
// connected.
func (r *declRegistry[T]) declare(client string, clean []T, rebuild func()) (changed bool, err error) {
	// Liveness is asked outside the lock: the gateway's check takes its
	// own lock, which it may also hold while reading this registry.
	r.RLock()
	names := append([]string(nil), r.order...)
	r.RUnlock()
	live := liveClients(names)

	r.Lock()
	defer r.Unlock()
	if r.byClient == nil {
		r.byClient = map[string][]T{}
	}
	prev, had := r.byClient[client]
	if len(clean) == 0 && len(prev) == 0 {
		return false, nil
	}
	before, _ := json.Marshal(prev)
	after, _ := json.Marshal(clean)
	if string(before) == string(after) {
		return false, nil
	}

	order := make([]string, 0, len(r.order)+1)
	for _, name := range r.order {
		if name != client {
			order = append(order, name)
		}
	}
	if len(clean) == 0 {
		delete(r.byClient, client)
	} else {
		if !had {
			for len(order) >= maxDeclaringClients {
				evict := -1
				for i, name := range order {
					if !live[name] {
						evict = i
						break
					}
				}
				if evict < 0 {
					return false, errTooManyClients
				}
				delete(r.byClient, order[evict])
				order = append(order[:evict], order[evict+1:]...)
			}
		}
		r.byClient[client] = clean
		order = append(order, client)
	}
	r.order = order
	rebuild()
	r.saveLocked()
	return true, nil
}

type declFile[T any] struct {
	Order   []string       `json:"order"`
	Clients map[string][]T `json:"clients"`
}

func (r *declRegistry[T]) saveLocked() {
	if r.path == "" {
		return
	}
	raw, err := json.MarshalIndent(declFile[T]{Order: r.order, Clients: r.byClient}, "", "  ")
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(r.path), 0o700); err != nil {
		return
	}
	tmp := r.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, r.path)
}

// use makes path the place the registry is saved and loads what it holds,
// keeping at most perClient declarations for each client. A missing file
// is not an error. rebuild runs under the lock and re-checks every entry.
func (r *declRegistry[T]) use(path, what string, perClient int, rebuild func()) error {
	r.Lock()
	defer r.Unlock()
	r.path = path
	r.byClient = map[string][]T{}
	r.order = nil
	defer rebuild()
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("surface: could not read client %s declarations: %w", what, err)
	}
	var file declFile[T]
	if err := json.Unmarshal(raw, &file); err != nil {
		return fmt.Errorf("surface: client %s declarations are not valid JSON: %w", what, err)
	}
	for _, client := range file.Order {
		items := file.Clients[client]
		if !ValidID(client) || len(items) == 0 || len(r.order) >= maxDeclaringClients {
			continue
		}
		if _, dup := r.byClient[client]; dup {
			continue
		}
		if len(items) > perClient {
			items = items[:perClient]
		}
		r.byClient[client] = items
		r.order = append(r.order, client)
	}
	return nil
}
