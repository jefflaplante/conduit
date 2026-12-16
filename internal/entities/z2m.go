package entities

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Payload caps: bridge/devices lists every device with its exposes and can
// be large; anything else is one device's state.
const (
	// DefaultMaxDevicesBytes is the default cap on bridge/devices. A real
	// entry carries options, endpoints, bindings and reporting config, so
	// a few hundred devices take megabytes.
	DefaultMaxDevicesBytes = 8 << 20
	maxStatePayload        = 16 << 10
	// maxPending bounds the state/availability messages kept for friendly
	// names not (yet) in bridge/devices. Retained state often arrives before
	// the retained device list on (re)connect.
	maxPending = 256
)

// Z2MConfig configures the zigbee2mqtt source.
type Z2MConfig struct {
	BaseTopic string `json:"base_topic,omitempty"` // default "zigbee2mqtt"
	Name      string `json:"name,omitempty"`       // source name, default "zigbee2mqtt"
	Priority  int    `json:"priority,omitempty"`
	// MaxDevicesBytes caps the bridge/devices payload; 0 means
	// DefaultMaxDevicesBytes. An over-cap list is refused and the previous
	// device set is kept.
	MaxDevicesBytes int `json:"max_devices_bytes,omitempty"`
}

// Z2M is the zigbee2mqtt source. Feed it every message under BaseTopic with
// HandleMessage; it derives entities from bridge/devices, keeps their state
// and availability, and compiles commands into <base>/<name>/set messages
// sent through the Publisher. It holds no MQTT client.
type Z2M struct {
	base       string
	name       string
	maxDevices int
	reg        *Registry
	pub        Publisher

	// mu serializes message handling, including the registry Apply each
	// message ends with, so updates reach the registry in arrival order.
	mu        sync.Mutex
	devices   map[string]*z2mDevice // by friendly name
	alloc     map[string]allocation // entity key -> id, kept across device-list updates
	pending   map[string][]byte     // friendly name -> last state payload
	pendAvail map[string]bool       // friendly name -> last availability
	pendOrder []string

	// specMu guards what Execute and ClassifyTopic read; writers hold mu
	// as well, so code under mu reads these without specMu.
	specMu       sync.RWMutex
	byID         map[string]z2mTarget
	devAvail     map[string]bool // friendly name -> online; absent = online
	bridgeOnline bool
	devicesAt    time.Time // when bridge/devices was last accepted

	ask asker // z2m_ask.go
}

type allocation struct{ base, id string }

type z2mTarget struct {
	ent    *z2mEntity // only the immutable property fields are read
	device string     // friendly name
	ieee   string
}

// base is the base topic without surrounding slashes, default "zigbee2mqtt".
func (cfg Z2MConfig) base() string {
	if b := strings.Trim(cfg.BaseTopic, "/"); b != "" {
		return b
	}
	return "zigbee2mqtt"
}

// Validate checks the config the way NewZ2M does, so a bad config can be
// refused when it is loaded.
func (cfg Z2MConfig) Validate() error {
	if strings.ContainsAny(cfg.base(), "+#") {
		return fmt.Errorf("entities: zigbee2mqtt base topic %q must not contain wildcards", cfg.base())
	}
	if cfg.MaxDevicesBytes < 0 {
		return fmt.Errorf("entities: zigbee2mqtt max_devices_bytes must not be negative")
	}
	return nil
}

// Subscription is the MQTT filter a source for cfg needs (base/#).
func (cfg Z2MConfig) Subscription() string { return cfg.base() + "/#" }

// NewZ2M creates the source and registers it with reg. pub may be nil, in
// which case every entity is read-only.
func NewZ2M(cfg Z2MConfig, reg *Registry, pub Publisher) (*Z2M, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	base := cfg.base()
	name := cfg.Name
	if name == "" {
		name = "zigbee2mqtt"
	}
	maxDevices := cfg.MaxDevicesBytes
	if maxDevices == 0 {
		maxDevices = DefaultMaxDevicesBytes
	}
	z := &Z2M{
		base: base, name: name, maxDevices: maxDevices, reg: reg, pub: pub,
		devices: map[string]*z2mDevice{}, alloc: map[string]allocation{},
		pending: map[string][]byte{}, pendAvail: map[string]bool{},
		byID: map[string]z2mTarget{}, devAvail: map[string]bool{}, bridgeOnline: true,
		ask: asker{asked: map[string]bool{}, every: askInterval},
	}
	if err := reg.Register(z, cfg.Priority); err != nil {
		return nil, err
	}
	return z, nil
}

// Name implements Source.
func (z *Z2M) Name() string { return z.name }

// Subscription is the MQTT filter the caller should subscribe to.
func (z *Z2M) Subscription() string { return z.base + "/#" }

// HandleMessage processes one MQTT message. Topics outside the base topic,
// /set and /get topics and other bridge topics are ignored. It never
// panics on malformed input; the returned error says why a message was
// dropped (or what the registry refused) and is meant for a log line.
// Retained and live messages are handled the same way; retained is part of
// the signature so every source takes the transport's message as is.
func (z *Z2M) HandleMessage(topic string, payload []byte, retained bool) error {
	rest, ok := strings.CutPrefix(topic, z.base+"/")
	if !ok || rest == "" {
		return nil
	}
	limit := maxStatePayload
	if rest == "bridge/devices" {
		limit = z.maxDevices
	}
	if len(payload) > limit {
		return fmt.Errorf("zigbee2mqtt: %d-byte payload on %s exceeds %d bytes", len(payload), clipForError(topic), limit)
	}
	z.mu.Lock()
	defer z.mu.Unlock()
	switch {
	case rest == "bridge/devices":
		return z.handleDevices(payload)
	case rest == "bridge/state":
		online, ok := parseOnline(payload)
		if !ok {
			return fmt.Errorf("zigbee2mqtt: unreadable bridge state")
		}
		z.specMu.Lock()
		z.bridgeOnline = online
		z.specMu.Unlock()
		err := z.publishAll()
		if online {
			z.askForUnknown()
		}
		return err
	case strings.HasPrefix(rest, "bridge/"):
		return nil
	}
	// Friendly names may contain "/", so match whole names, never split.
	if dev := z.devices[rest]; dev != nil {
		return z.handleState(dev, payload)
	}
	if name, ok := strings.CutSuffix(rest, "/availability"); ok {
		online, ok := parseOnline(payload)
		if !ok {
			return fmt.Errorf("zigbee2mqtt: unreadable availability for %s", clipForError(name))
		}
		if dev := z.devices[name]; dev != nil {
			z.specMu.Lock()
			was, known := z.devAvail[name]
			z.devAvail[name] = online
			z.specMu.Unlock()
			err := z.publish(dev)
			if online && known && !was {
				// Back after being away: it may be asked once more.
				z.ask.forget(dev.ieee)
				z.askForUnknown()
			}
			return err
		}
		z.remember(name, nil, &online)
		return nil
	}
	if isCommandTopic(rest) {
		return nil
	}
	if _, ok := decodeObject(payload); ok {
		z.remember(rest, payload, nil)
	}
	return nil
}

func isCommandTopic(rest string) bool {
	for _, s := range []string{"/set", "/get"} {
		if strings.HasSuffix(rest, s) || strings.Contains(rest, s+"/") {
			return true
		}
	}
	return false
}

func (z *Z2M) handleState(dev *z2mDevice, payload []byte) error {
	m, ok := decodeObject(payload)
	if !ok {
		return fmt.Errorf("zigbee2mqtt: state of %s is not a JSON object", clipForError(dev.name))
	}
	for _, e := range dev.entities {
		applyState(e, m)
	}
	return z.publish(dev)
}

// remember keeps the latest state or availability for a name the device
// list does not know yet, bounded by maxPending names.
func (z *Z2M) remember(name string, payload []byte, online *bool) {
	_, hasP := z.pending[name]
	_, hasA := z.pendAvail[name]
	if !hasP && !hasA {
		if len(z.pendOrder) >= maxPending {
			old := z.pendOrder[0]
			z.pendOrder = z.pendOrder[1:]
			delete(z.pending, old)
			delete(z.pendAvail, old)
		}
		z.pendOrder = append(z.pendOrder, name)
	}
	if payload != nil {
		z.pending[name] = append([]byte(nil), payload...)
	}
	if online != nil {
		z.pendAvail[name] = *online
	}
}

// handleDevices rebuilds the device set from bridge/devices.
func (z *Z2M) handleDevices(payload []byte) error {
	devs, skipped, ok := parseDevices(payload)
	if !ok {
		return fmt.Errorf("zigbee2mqtt: bridge/devices is not a well-formed JSON array; keeping the previous device list")
	}
	old := map[string]*z2mEntity{}
	for _, d := range z.devices {
		for _, e := range d.entities {
			old[e.key] = e
		}
	}
	z.allocate(devs)

	devices := make(map[string]*z2mDevice, len(devs))
	byID := map[string]z2mTarget{}
	for _, d := range devs {
		devices[d.name] = d
		for _, e := range d.entities {
			if o := old[e.key]; o != nil { // carry state over a rename or re-announce
				e.state = o.state
				merged := make(map[string]any, len(o.attrs)+len(e.attrs))
				for k, v := range o.attrs {
					merged[k] = v
				}
				for k, v := range e.attrs {
					merged[k] = v
				}
				e.attrs = merged
			}
			byID[e.id] = z2mTarget{ent: e, device: d.name, ieee: d.ieee}
		}
	}
	var remove []string
	for _, e := range old {
		if _, ok := byID[e.id]; !ok {
			remove = append(remove, e.id)
		}
	}
	sort.Strings(remove)

	devAvail := map[string]bool{}
	z.specMu.RLock()
	for name, on := range z.devAvail {
		if devices[name] != nil {
			devAvail[name] = on
		}
	}
	z.specMu.RUnlock()
	keep := z.pendOrder[:0]
	for _, name := range z.pendOrder {
		d := devices[name]
		if d == nil {
			keep = append(keep, name)
			continue
		}
		if p, ok := z.pending[name]; ok {
			if m, ok := decodeObject(p); ok {
				for _, e := range d.entities {
					applyState(e, m)
				}
			}
		}
		if on, ok := z.pendAvail[name]; ok {
			devAvail[name] = on
		}
		delete(z.pending, name)
		delete(z.pendAvail, name)
	}
	z.pendOrder = keep

	z.specMu.Lock()
	z.devices, z.byID, z.devAvail = devices, byID, devAvail
	z.devicesAt = time.Now()
	z.specMu.Unlock()

	var up []Entity
	for _, d := range devs {
		for _, e := range d.entities {
			up = append(up, z.entity(d, e))
		}
	}
	err := z.reg.Apply(z.name, up, remove)
	z.askForUnknown()
	if len(skipped) > 0 {
		if len(skipped) > 10 {
			skipped = append(skipped[:10], fmt.Sprintf("and %d more", len(skipped)-10))
		}
		err = errors.Join(err, fmt.Errorf("zigbee2mqtt: skipped devices with unusable friendly names: %s", strings.Join(skipped, "; ")))
	}
	return err
}

// allocate assigns ids. A key keeps its previous id while its base id is
// unchanged, so collision suffixes do not move when other devices come and
// go; new or renamed keys take the lowest free suffix in key order.
func (z *Z2M) allocate(devs []*z2mDevice) {
	taken := map[string]bool{}
	var fresh []*z2mEntity
	next := map[string]allocation{}
	for _, d := range devs {
		for _, e := range d.entities {
			if a, ok := z.alloc[e.key]; ok && a.base == e.base && !taken[a.id] {
				e.id = a.id
				taken[e.id] = true
				next[e.key] = a
				continue
			}
			fresh = append(fresh, e)
		}
	}
	sort.Slice(fresh, func(i, j int) bool { return fresh[i].key < fresh[j].key })
	for _, e := range fresh {
		id := e.base
		for n := 2; taken[id]; n++ {
			id = fmt.Sprintf("%s_%d", e.base, n)
		}
		e.id = id
		taken[id] = true
		next[e.key] = allocation{base: e.base, id: id}
	}
	z.alloc = next
}

// entity builds the registry view of e. Caller holds z.mu.
func (z *Z2M) entity(d *z2mDevice, e *z2mEntity) Entity {
	online, ok := z.devAvail[d.name]
	attrs := make(map[string]any, len(e.attrs))
	for k, v := range e.attrs {
		attrs[k] = v
	}
	return Entity{
		ID: e.id, Name: e.name, Device: d.name, State: e.state, Attributes: attrs,
		Capabilities: e.caps, Available: z.bridgeOnline && (online || !ok),
		Controllable: e.settable && z.pub != nil, Identity: identityOf(d.ieee),
	}
}

// identityOf is the Entity.Identity of a zigbee device.
func identityOf(ieee string) string { return "zigbee:" + ieee }

func (z *Z2M) publish(d *z2mDevice) error {
	up := make([]Entity, 0, len(d.entities))
	for _, e := range d.entities {
		up = append(up, z.entity(d, e))
	}
	return z.reg.Apply(z.name, up, nil)
}

func (z *Z2M) publishAll() error {
	names := make([]string, 0, len(z.devices))
	for n := range z.devices {
		names = append(names, n)
	}
	sort.Strings(names)
	var up []Entity
	for _, n := range names {
		d := z.devices[n]
		for _, e := range d.entities {
			up = append(up, z.entity(d, e))
		}
	}
	return z.reg.Apply(z.name, up, nil)
}

// Execute implements Source: it compiles the command and publishes it.
func (z *Z2M) Execute(ctx context.Context, e Entity, c Command) error {
	if z.pub == nil {
		return errf(CodeNotControllable, "%s has no command path", e.ID)
	}
	msg, err := z.Compile(e, c)
	if err != nil {
		return err
	}
	if err := z.pub.Publish(ctx, msg.Topic, msg.Payload); err != nil {
		// A Publisher that knows why (the broker is not connected) says
		// so with an *Error; anything else is a failed publish.
		return errf(CodeOf(err), "publish to zigbee2mqtt failed: %v", err)
	}
	return nil
}
