package mqtt

import (
	"bytes"
	"log"
	"reflect"
	"strings"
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
		{"#", "+/x", true}, // neither reaches $ topics
		{"acme/water/state", "acme/+/state", false},
		{"zigbee2mqtt/+", "zigbee2mqtt/#", false},
		{"zigbee2mqtt", "zigbee2mqtt/#", false},
		{"acme/#", "other/#", false},
		{"acme/water", "acme/water/state", false},
		{"acme/water/state", "acme/water", false},
		{"+", "a/b", false},
		// MQTT 4.7.2: a leading wildcard does not match $ topics.
		{"#", "$SYS/#", false},
		{"+/broker", "$SYS/broker", false},
		{"$SYS/#", "$SYS/broker/load", true},
	} {
		if got := filterCovers(tc.f, tc.g); got != tc.want {
			t.Errorf("filterCovers(%q, %q) = %v, want %v", tc.f, tc.g, got, tc.want)
		}
	}
	if topicMatches("#", "$SYS/broker") || topicMatches("+/broker", "$SYS/broker") || !topicMatches("$SYS/#", "$SYS/broker") {
		t.Error("topicMatches and $ topics")
	}
}

func newFeedService(topics []string, maxTopics int) *Service {
	return NewService(config.MQTTConfig{Topics: topics, BufferMaxAge: 3600, BufferMaxEvents: 10, BufferMaxTopics: maxTopics})
}

// Feed-only filters are added once, never when an owner filter covers
// them, and never show in Status.
func TestAddSubscriptions(t *testing.T) {
	svc := newFeedService([]string{"acme/#"}, 10)
	added := svc.AddSubscriptions("zigbee2mqtt/#", "acme/water/state", "zigbee2mqtt/#", "", "other/flow", "zigbee2mqtt/bridge/devices")
	if want := []string{"zigbee2mqtt/#", "other/flow"}; !reflect.DeepEqual(added, want) {
		t.Fatalf("added %v, want %v", added, want)
	}
	if got := svc.FeedSubscriptions(); !reflect.DeepEqual(got, []string{"zigbee2mqtt/#", "other/flow"}) {
		t.Fatalf("feed %v", got)
	}
	if got := svc.Status().SubscribedTopics; !reflect.DeepEqual(got, []string{"acme/#"}) {
		t.Fatalf("status topics %v, want only the owner's", got)
	}
	// The client subscribes to both.
	if got := svc.feed.start(svc.cfg).Topics; !reflect.DeepEqual(got, []string{"acme/#", "zigbee2mqtt/#", "other/flow"}) {
		t.Fatalf("client topics %v", got)
	}
	if got := svc.cfg.Topics; !reflect.DeepEqual(got, []string{"acme/#"}) {
		t.Fatalf("owner topics changed: %v", got)
	}

	all := newFeedService([]string{"#"}, 10)
	if added := all.AddSubscriptions("zigbee2mqtt/#"); len(added) != 0 {
		t.Fatalf("# covers everything, added %v", added)
	}
}

// After Start, AddSubscriptions changes nothing and says so.
func TestAddSubscriptionsAfterStartIsRefused(t *testing.T) {
	var buf bytes.Buffer
	orig := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(orig)
	svc := newFeedService([]string{"acme/#"}, 10)
	svc.feed.start(svc.cfg) // what Start does before connecting
	if added := svc.AddSubscriptions("zigbee2mqtt/#"); added != nil {
		t.Fatalf("added after start: %v", added)
	}
	if len(svc.FeedSubscriptions()) != 0 {
		t.Fatal("feed changed after start")
	}
	if !strings.Contains(buf.String(), "WARNING: subscriptions [zigbee2mqtt/#] were added after the service started") {
		t.Fatalf("log = %q", buf.String())
	}
}

func ev(topic, payload string, retained bool) Event {
	return Event{Topic: topic, Payload: []byte(payload), Timestamp: time.Now(), Retained: retained}
}

// Feed-only traffic reaches only the OnAllEvents observers: nothing the
// MQTT tool reads and none of the OnEvent observers (the event rule
// engine), so it cannot take the owner's buffer slots or fire a rule.
func TestFeedOnlyMessagesSkipTheBufferAndOwnerObservers(t *testing.T) {
	svc := newFeedService([]string{"acme/#", "zigbee2mqtt/+/availability"}, 2)
	svc.AddSubscriptions("zigbee2mqtt/#")
	var owner, all []string
	svc.OnEvent(func(e Event) { owner = append(owner, e.Topic) }) // as the rule engine registers
	svc.OnAllEvents(func(e Event) { all = append(all, e.Topic) }) // as the entity sources register

	// zigbee2mqtt's retained traffic arrives first after a restart.
	svc.handleMessage(ev("zigbee2mqtt/bridge/devices", `[{"ieee_address":"0x1","friendly_name":"Desk lamp"}]`, true))
	svc.handleMessage(ev("zigbee2mqtt/Desk lamp", `{"state":"ON"}`, true))
	svc.handleMessage(ev("zigbee2mqtt/Garage door/set", `{"state":"OPEN"}`, false)) // echo of a command
	svc.handleMessage(ev("acme/water/state", `{"flow":3}`, true))

	if !reflect.DeepEqual(owner, []string{"acme/water/state"}) {
		t.Fatalf("owner observers saw %v, want only the owner topic", owner)
	}
	if len(all) != 4 {
		t.Fatalf("all-event observers saw %v", all)
	}
	var topics []string
	for _, ts := range svc.Topics() {
		topics = append(topics, ts.Topic)
	}
	if !reflect.DeepEqual(topics, []string{"acme/water/state"}) {
		t.Fatalf("buffered topics %v, want only the owner's", topics)
	}
	if len(svc.RetainedByPrefix("zigbee2mqtt")) != 0 || len(svc.RetainedByPrefix("acme")) != 1 {
		t.Fatal("retained store holds feed-only messages or lost the owner's")
	}
	if len(svc.Devices()) != 0 {
		t.Fatalf("device list fed from a feed-only message: %+v", svc.Devices())
	}

	// A message the owner's filters also match is handled as before and
	// reaches each kind of observer once.
	owner, all = nil, nil
	svc.handleMessage(ev("zigbee2mqtt/Desk lamp/availability", "online", false))
	if len(owner) != 1 || len(all) != 1 || len(svc.RecentForTopic("zigbee2mqtt/Desk lamp/availability", 10)) != 1 {
		t.Fatalf("both: owner %v all %v buffered %d", owner, all, len(svc.RecentForTopic("zigbee2mqtt/Desk lamp/availability", 10)))
	}
}

// Without feed-only filters every message reaches both kinds of observer.
func TestObserversWithoutFeedFilters(t *testing.T) {
	svc := newFeedService(nil, 10)
	var owner, all int
	svc.OnEvent(func(Event) { owner++ })
	svc.OnAllEvents(func(Event) { all++ })
	svc.handleMessage(ev("a/b", "x", false))
	if owner != 1 || all != 1 {
		t.Fatalf("owner %d all %d", owner, all)
	}
}

// An owner filter with a shared-subscription prefix is compared as the
// broker matches it, without the prefix: it covers the feed filter and
// its messages stay owner traffic.
func TestSharedSubscriptionOwnerFilters(t *testing.T) {
	svc := newFeedService([]string{"$share/conduit/zigbee2mqtt/#"}, 10)
	if added := svc.AddSubscriptions("zigbee2mqtt/#"); len(added) != 0 {
		t.Fatalf("feed filter added beside a shared owner subscription: %v", added)
	}
	var owner int
	svc.OnEvent(func(Event) { owner++ })
	svc.handleMessage(ev("zigbee2mqtt/Desk lamp", `{"state":"ON"}`, false))
	if owner != 1 || len(svc.RecentForTopic("zigbee2mqtt/Desk lamp", 1)) != 1 {
		t.Fatal("shared-subscription traffic treated as feed-only")
	}

	part := newFeedService([]string{"$share/g/zigbee2mqtt/+/availability"}, 10)
	part.AddSubscriptions("zigbee2mqtt/#")
	if part.feedOnly("zigbee2mqtt/Desk lamp/availability") || !part.feedOnly("zigbee2mqtt/Desk lamp") {
		t.Fatal("partial shared filter matched wrongly")
	}
	for in, want := range map[string]string{
		"$share/g/a/#": "a/#", "$share/g/#": "#", "a/b": "a/b", "$share/nogroup": "$share/nogroup", "$SYS/#": "$SYS/#",
		"$queue/a/#": "a/#", "$queue/#": "#", "$queue/": "$queue/",
	} {
		if got := stripShare(in); got != want {
			t.Errorf("stripShare(%q) = %q, want %q", in, got, want)
		}
	}
}

// EMQX's $queue/ prefix is a shared subscription too: the owner filter
// covers the feed filter and its messages stay owner traffic.
func TestQueueSubscriptionOwnerFilters(t *testing.T) {
	svc := newFeedService([]string{"$queue/zigbee2mqtt/#"}, 10)
	if added := svc.AddSubscriptions("zigbee2mqtt/#"); len(added) != 0 {
		t.Fatalf("feed filter added beside a $queue owner subscription: %v", added)
	}
	if svc.feedOnly("zigbee2mqtt/Desk lamp") {
		t.Fatal("$queue subscription traffic treated as feed-only")
	}
}

// An observer gets a message the buffer dropped for capacity.
func TestObserverGetsMessagesTheBufferDropped(t *testing.T) {
	svc := newFeedService([]string{"acme/#"}, 1)
	var seen []string
	svc.OnEvent(func(e Event) { seen = append(seen, e.Topic) })
	svc.handleMessage(ev("acme/a", "1", false))
	svc.handleMessage(ev("acme/b", "2", false)) // over buffer_max_topics
	if len(svc.RecentForTopic("acme/b", 1)) != 0 {
		t.Fatal("buffer took a topic over its cap")
	}
	if !reflect.DeepEqual(seen, []string{"acme/a", "acme/b"}) {
		t.Fatalf("observer saw %v", seen)
	}
}

// Observers see retained messages, marked as retained.
func TestService_OnEvent_RetainedReachesObservers(t *testing.T) {
	svc := newFeedService(nil, 10)
	var got []Event
	svc.OnEvent(func(e Event) { got = append(got, e) })
	svc.handleMessage(ev("zigbee2mqtt/bridge/devices", "[]", true))
	svc.handleMessage(ev("zigbee2mqtt/Desk lamp", `{"state":"ON"}`, false))
	if len(got) != 2 || !got[0].Retained || got[1].Retained {
		t.Fatalf("observer got %+v", got)
	}
}
