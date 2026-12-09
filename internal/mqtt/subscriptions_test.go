package mqtt

import (
	"reflect"
	"testing"
	"time"

	"conduit/internal/config"
)

func TestFilterCovers(t *testing.T) {
	for _, tc := range []struct {
		f, g string
		want bool
	}{
		{"a/b", "a/b", true},
		{"#", "zigbee2mqtt/#", true},
		{"zigbee2mqtt/#", "zigbee2mqtt/#", true},
		{"zigbee2mqtt/#", "zigbee2mqtt", true}, // a/# matches a
		{"zigbee2mqtt/#", "zigbee2mqtt/+/set", true},
		{"+/#", "acme/water/state", true},
		{"acme/+/state", "acme/water/state", true},
		{"acme/+/state", "acme/+/state", true},
		{"acme/water/state", "acme/+/state", false},
		{"zigbee2mqtt/+", "zigbee2mqtt/#", false},
		{"zigbee2mqtt", "zigbee2mqtt/#", false},
		{"acme/#", "other/#", false},
		{"acme/water", "acme/water/state", false},
		{"acme/water/state", "acme/water", false},
		{"+", "a/b", false},
	} {
		if got := filterCovers(tc.f, tc.g); got != tc.want {
			t.Errorf("filterCovers(%q, %q) = %v, want %v", tc.f, tc.g, got, tc.want)
		}
	}
}

// Extra subscriptions are added once, and not at all when a configured
// filter already covers them.
func TestAddSubscriptions(t *testing.T) {
	svc := NewService(config.MQTTConfig{Topics: []string{"acme/#"}, BufferMaxAge: 3600, BufferMaxEvents: 10, BufferMaxTopics: 10})
	added := svc.AddSubscriptions("zigbee2mqtt/#", "acme/water/state", "zigbee2mqtt/#", "", "other/flow")
	if want := []string{"zigbee2mqtt/#", "other/flow"}; !reflect.DeepEqual(added, want) {
		t.Fatalf("added %v, want %v", added, want)
	}
	if want := []string{"acme/#", "zigbee2mqtt/#", "other/flow"}; !reflect.DeepEqual(svc.cfg.Topics, want) {
		t.Fatalf("topics %v, want %v", svc.cfg.Topics, want)
	}
	if again := svc.AddSubscriptions("zigbee2mqtt/bridge/devices"); len(again) != 0 {
		t.Fatalf("covered filter added: %v", again)
	}
	if got := svc.Status().SubscribedTopics; len(got) != 3 {
		t.Fatalf("status topics %v", got)
	}

	all := NewService(config.MQTTConfig{Topics: []string{"#"}, BufferMaxAge: 3600, BufferMaxEvents: 10, BufferMaxTopics: 10})
	if added := all.AddSubscriptions("zigbee2mqtt/#"); len(added) != 0 {
		t.Fatalf("# covers everything, added %v", added)
	}
}

// Observers see retained messages (the retained device list and states the
// broker replays on every subscribe), marked as retained.
func TestService_OnEvent_RetainedReachesObservers(t *testing.T) {
	svc := NewService(config.MQTTConfig{BufferMaxAge: 3600, BufferMaxEvents: 100, BufferMaxTopics: 10})
	var got []Event
	svc.OnEvent(func(e Event) { got = append(got, e) })
	svc.handleMessage(Event{Topic: "zigbee2mqtt/bridge/devices", Payload: []byte("[]"), Timestamp: time.Now(), Retained: true})
	svc.handleMessage(Event{Topic: "zigbee2mqtt/Desk lamp", Payload: []byte(`{"state":"ON"}`), Timestamp: time.Now()})
	if len(got) != 2 || !got[0].Retained || got[1].Retained {
		t.Fatalf("observer got %+v", got)
	}
}
