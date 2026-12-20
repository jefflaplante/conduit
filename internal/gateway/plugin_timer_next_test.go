package gateway

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/plugins"
)

// A plugin whose calls say when the timer should next fire: `ask` always
// asks for 0.05 s, `tick` does while $ACME_DIR/soon exists, `other`
// never does. A call waits while $ACME_DIR/slow exists.
const nextTickPlugin = `#!/bin/sh
D="$ACME_DIR"
case "$2" in
manifest) cat <<'JSON'
{"protocol":1,"name":"acme","version":"0.1","description":"Acme.","guide":"",
 "tools":[{"name":"tick","description":"Do what is due.","input_schema":{"type":"object"},"effect":"write"},
          {"name":"ask","description":"Ask.","input_schema":{"type":"object"},"effect":"write"},
          {"name":"other","description":"Other.","input_schema":{"type":"object"},"effect":"write"}],
 "views":[{"name":"today","title":"Today","description":"Nothing."}]}
JSON
;;
view) echo '{"ok":true,"root":{"type":"text","value":"x"}}';;
call)
  req=$(cat); echo "$req" >> "$D/calls"
  while [ -e "$D/slow" ]; do sleep 0.02; done
  case "$req" in
  *'"tool":"ask"'*) echo '{"ok":true,"next_tick_seconds":0.05}';;
  *'"tool":"tick"'*) if [ -e "$D/soon" ]; then echo '{"ok":true,"next_tick_seconds":0.05}'; else echo '{"ok":true}'; fi;;
  *) echo '{"ok":true}';;
  esac
;;
*) exit 2;;
esac
`

func TestClampNextTick(t *testing.T) {
	const floor, every = 5 * time.Second, 60 * time.Second
	for seconds, want := range map[float64]time.Duration{
		1:     floor,
		0.001: floor,
		5:     floor,
		10:    10 * time.Second,
		12.5:  12500 * time.Millisecond,
		60:    every,
		600:   every,
		1e300: every,
	} {
		if got := clampNextTick(seconds, floor, every); got != want {
			t.Errorf("clampNextTick(%v) = %v, want %v", seconds, got, want)
		}
	}
	// An interval under the floor (tests): never later than the interval.
	if got := clampNextTick(1, floor, time.Second/2); got != time.Second/2 {
		t.Errorf("under the floor: %v", got)
	}
	// The latest request replaces one not taken yet, without blocking.
	ch := make(chan time.Duration, 1)
	offerNextTick(ch, time.Second)
	offerNextTick(ch, 2*time.Second)
	if got := <-ch; got != 2*time.Second || len(ch) != 0 {
		t.Errorf("offered %v, %d left", got, len(ch))
	}
}

func (h *timerHarness) ticks() int {
	h.t.Helper()
	data, _ := os.ReadFile(filepath.Join(h.dir, "calls"))
	return strings.Count(string(data), `"tool":"tick"`)
}

func (h *timerHarness) waitTicks(n int, within time.Duration, what string) {
	h.t.Helper()
	deadline := time.Now().Add(within)
	for h.ticks() < n {
		if time.Now().After(deadline) {
			h.t.Fatalf("%s: %d timer calls after %v, want %d", what, h.ticks(), within, n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A call of the plugin, whatever started it, moves the timer's next round
// to when its result asks for; a round that asks for nothing goes back to
// the interval.
func TestPluginTimerNextTick(t *testing.T) {
	h := newTimerHarnessWith(t, nextTickPlugin, &config.PluginTick{Tool: "tick", EverySeconds: 60})
	h.gw.pluginTimers.every = 30 * time.Second
	h.gw.pluginTimers.floor = 10 * time.Millisecond
	h.gw.startPluginTimers(context.Background())
	stop, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	defer h.gw.stopPluginTimers(stop)
	cc := plugins.CallContext{Origin: plugins.OriginTap, Principal: "owner"}

	// Nothing asked: no round for a long while.
	if _, err := h.p.Call(context.Background(), "other", nil, cc); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if n := h.ticks(); n != 0 {
		t.Fatalf("%d timer calls before anything was asked", n)
	}

	// A tap's result asks: the round comes at once, not in 30 s. While
	// the timer's own results keep asking, so do the next ones.
	h.touch("soon")
	if _, err := h.p.Call(context.Background(), "ask", nil, cc); err != nil {
		t.Fatal(err)
	}
	h.waitTicks(3, 10*time.Second, "after a call asked for 0.05 s")
	calls := h.calls()
	if last := calls[len(calls)-1]; !strings.Contains(last, `"context":{"origin":"timer","principal":"system","attended":false}`) {
		t.Fatalf("the round was not the timer's: %s", last)
	}

	// A round that asks for nothing: back to the interval.
	_ = os.Remove(filepath.Join(h.dir, "soon"))
	time.Sleep(300 * time.Millisecond) // rounds that were asked for finish
	n := h.ticks()
	time.Sleep(300 * time.Millisecond)
	if after := h.ticks(); after != n {
		t.Fatalf("timer calls went from %d to %d after a round asked for nothing", n, after)
	}
}

// A round skipped because the plugin is busy is tried again soon when the
// plugin had asked for less than its interval.
func TestPluginTimerNextTickRetriesASkippedRound(t *testing.T) {
	h := newTimerHarnessWith(t, nextTickPlugin, &config.PluginTick{Tool: "tick", EverySeconds: 60})
	h.gw.pluginTimers.every = 30 * time.Second
	h.gw.pluginTimers.floor = 20 * time.Millisecond
	h.gw.startPluginTimers(context.Background())
	stop, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	defer h.gw.stopPluginTimers(stop)
	cc := plugins.CallContext{Origin: plugins.OriginTap, Principal: "owner"}

	// The plugin is busy from before the request until well after the
	// round it asked for was due.
	h.touch("slow")
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = h.p.Call(context.Background(), "other", nil, cc)
	}()
	for deadline := time.Now().Add(5 * time.Second); !h.p.Busy(); {
		if time.Now().After(deadline) {
			t.Fatal("the slow call never started")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// What a finished call asked for reaches the loop the way Call
	// delivers it.
	offerNextTick(h.gw.pluginTimers.resched["acme"], 50*time.Millisecond)
	time.Sleep(250 * time.Millisecond)
	if n := h.ticks(); n != 0 {
		t.Fatalf("%d timer calls ran beside another call", n)
	}
	_ = os.Remove(filepath.Join(h.dir, "slow"))
	<-done
	h.waitTicks(1, 10*time.Second, "after the plugin was free again")
}
