package entities

import (
	"context"
	"encoding/json"
	"sort"
	"sync"
	"time"
)

// Asking a device for its state.
//
// zigbee2mqtt publishes a device's state when the device reports it and
// does not retain it unless the device's "retain" option is on. A gateway
// that has just started therefore knows a light exists (bridge/devices is
// retained) and not whether it is on, until the light next changes. For
// those devices the source asks once: a message on <base>/<name>/get makes
// zigbee2mqtt read the value from the device and publish the state, which
// arrives like any other state message.
//
// Only what can answer and may be commanded is asked:
//
//   - the source has a Publisher (nil is read-only: nothing is published);
//   - the entity is a light, switch, fan or cover whose state (or position)
//     the device declares readable on request, it is controllable under
//     the current policy, and its state is still unknown;
//   - the device is not known to be offline, runs on mains, and has no lock.
//     A battery device sleeps and would not answer; a lock is left alone.
//
// A get reads; it never changes what a device does. Each device is asked
// at most once per run of the gateway, and again only after zigbee2mqtt
// reported it offline and then online. Asks leave one at a time with
// askInterval between them, so a large network is not flooded at start.

const (
	// askInterval is the pause between two asks.
	askInterval = 250 * time.Millisecond
	// askTimeout bounds one publish.
	askTimeout = 3 * time.Second
)

type asker struct {
	mu      sync.Mutex
	asked   map[string]bool // by ieee address
	queue   []string        // ieee addresses waiting to be asked
	running bool
	every   time.Duration
}

func (a *asker) forget(ieee string) {
	a.mu.Lock()
	delete(a.asked, ieee)
	a.mu.Unlock()
}

// askPayload is the get message for d, or nil when d must not or need not
// be asked now. Caller holds z.mu.
func (z *Z2M) askPayload(d *z2mDevice) []byte {
	if z.pub == nil || d.onBattery || !z.bridgeOnline {
		return nil
	}
	if online, known := z.devAvail[d.name]; known && !online {
		return nil
	}
	body := map[string]string{}
	for _, e := range d.entities {
		switch e.kind {
		case kindLock:
			return nil
		case kindOnOff, kindCover:
		default:
			continue
		}
		if e.askProp == "" || e.state != StateUnknown {
			continue
		}
		// The registry's view carries the policy: an entity the owner
		// may not command is not asked either.
		if shown, ok := z.reg.Get(e.id); !ok || !shown.Controllable {
			continue
		}
		body[e.askProp] = ""
	}
	if len(body) == 0 {
		return nil
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil
	}
	return payload
}

// askForUnknown queues an ask for every device that has one to make and
// has not been asked. Caller holds z.mu.
func (z *Z2M) askForUnknown() {
	if z.pub == nil {
		return
	}
	var ieees []string
	for _, d := range z.devices {
		if z.askPayload(d) != nil {
			ieees = append(ieees, d.ieee)
		}
	}
	if len(ieees) == 0 {
		return
	}
	sort.Strings(ieees)
	z.ask.mu.Lock()
	for _, ieee := range ieees {
		if !z.ask.asked[ieee] {
			z.ask.asked[ieee] = true
			z.ask.queue = append(z.ask.queue, ieee)
		}
	}
	start := len(z.ask.queue) > 0 && !z.ask.running
	if start {
		z.ask.running = true
	}
	z.ask.mu.Unlock()
	if start {
		go z.runAsks()
	}
}

// runAsks sends the queued asks one at a time and ends when none is left.
func (z *Z2M) runAsks() {
	for {
		z.ask.mu.Lock()
		if len(z.ask.queue) == 0 {
			z.ask.running = false
			z.ask.mu.Unlock()
			return
		}
		ieee := z.ask.queue[0]
		z.ask.queue = z.ask.queue[1:]
		every := z.ask.every
		z.ask.mu.Unlock()

		// Looked at again now: the state may have arrived, or the device
		// gone, while this ask waited its turn.
		var topic string
		var payload []byte
		z.mu.Lock()
		for _, d := range z.devices {
			if d.ieee == ieee {
				topic, payload = z.base+"/"+d.name+"/get", z.askPayload(d)
				break
			}
		}
		z.mu.Unlock()
		if payload == nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), askTimeout)
		err := z.pub.Publish(ctx, topic, payload)
		cancel()
		if err != nil {
			// Not sent (the broker is away, publishing is off): the next
			// device list or bridge state may ask again.
			z.ask.forget(ieee)
		}
		time.Sleep(every)
	}
}
