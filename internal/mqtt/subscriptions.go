package mqtt

import (
	"log"
	"strings"
	"sync"

	"conduit/internal/config"
)

// Feed-only subscriptions. The gateway's home entity sources need every
// message under zigbee2mqtt's base topic and on each mapped topic, whether
// or not the owner's mqtt.topics lists them. Those extra filters are
// feed-only: a message that matches one of them and none of the owner's
// filters reaches only the OnAllEvents observers, so the event buffer, the
// retained store, the device list, Status().SubscribedTopics and the
// OnEvent observers (the MQTT tool and the event rule engine) are what
// they would be without them. A message that also matches an owner filter
// is handled exactly as before, and reaches both kinds of observer once.
//
// Owner filters are compared without a shared-subscription prefix
// ($share/<group>/, or EMQX's $queue/), which the broker strips before
// matching too.
//
// Duplicates: when an owner filter only partly overlaps a feed filter
// (owner "zigbee2mqtt/+/availability", feed "zigbee2mqtt/#"), MQTT 3.1.1
// lets a broker send one copy of a message per matching subscription
// (Mosquitto sends one; others may send two). paho gives no way to tell
// two such copies from two publishes (QoS 0 has no packet id, and the
// copies carry different ids at QoS 1 and 2), so the service cannot drop
// the second. The entity sources do not mind: every state, availability,
// device-list and mapped message carries the whole new value, so handling
// it twice sets the same state again, and the registry reports no change
// for an identical view. Owner consumers see such duplicates exactly as
// they would with two overlapping filters of their own.

type feedFilters struct {
	mu      sync.RWMutex
	filters []string
	owner   []string // mqtt.topics without $share prefixes, set with filters
	started bool
}

// AddSubscriptions adds feed-only topic filters and returns those it
// added. A filter already covered by an owner filter (an equal one or a
// wider one such as "#") or by an earlier feed filter is not added, so the
// broker is not asked twice for the same messages. It must be called
// before Start, since the client subscribes to the list it starts with on
// every (re)connect; called after Start it logs a warning and adds
// nothing.
func (s *Service) AddSubscriptions(filters ...string) []string {
	s.feed.mu.Lock()
	defer s.feed.mu.Unlock()
	if s.feed.started {
		log.Printf("[MQTT] WARNING: subscriptions %v were added after the service started; they are ignored", filters)
		return nil
	}
	s.feed.owner = ownerFilters(s.cfg.Topics)
	var added []string
	for _, f := range filters {
		if f == "" || coveredBy(s.feed.owner, f) || coveredBy(s.feed.filters, f) {
			continue
		}
		s.feed.filters = append(s.feed.filters, f)
		added = append(added, f)
	}
	return added
}

// FeedSubscriptions returns the feed-only filters.
func (s *Service) FeedSubscriptions() []string {
	s.feed.mu.RLock()
	defer s.feed.mu.RUnlock()
	return append([]string(nil), s.feed.filters...)
}

// start freezes the feed filters and returns the client's config: the
// owner's topics followed by the feed-only ones.
func (f *feedFilters) start(cfg config.MQTTConfig) config.MQTTConfig {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = true
	cfg.Topics = append(append([]string(nil), cfg.Topics...), f.filters...)
	return cfg
}

// feedOnly reports whether a message on topic arrived only because of a
// feed-only filter: one matches it and no owner filter does.
func (s *Service) feedOnly(topic string) bool {
	s.feed.mu.RLock()
	defer s.feed.mu.RUnlock()
	if len(s.feed.filters) == 0 || !matchesAny(s.feed.filters, topic) {
		return false
	}
	return !matchesAny(s.feed.owner, topic)
}

// ownerFilters returns the owner's filters as the broker matches them:
// without a $share/<group>/ or $queue/ prefix.
func ownerFilters(topics []string) []string {
	out := make([]string, 0, len(topics))
	for _, t := range topics {
		out = append(out, stripShare(t))
	}
	return out
}

// stripShare removes a shared-subscription prefix: $share/<group>/ (MQTT
// 5) or $queue/ (EMQX's group-less form).
func stripShare(f string) string {
	if filter, ok := strings.CutPrefix(f, "$queue/"); ok && filter != "" {
		return filter
	}
	rest, ok := strings.CutPrefix(f, "$share/")
	if !ok {
		return f
	}
	if _, filter, ok := strings.Cut(rest, "/"); ok {
		return filter
	}
	return f
}

func matchesAny(filters []string, topic string) bool {
	for _, f := range filters {
		if topicMatches(f, topic) {
			return true
		}
	}
	return false
}

// topicMatches is MQTT filter matching, except that a first-level + or #
// does not match a topic starting with $ (MQTT 3.1.1, 4.7.2).
func topicMatches(filter, topic string) bool {
	if strings.HasPrefix(topic, "$") && (strings.HasPrefix(filter, "+") || strings.HasPrefix(filter, "#")) {
		return false
	}
	return config.MQTTTopicMatches(filter, topic)
}

func coveredBy(have []string, f string) bool {
	for _, h := range have {
		if filterCovers(h, f) {
			return true
		}
	}
	return false
}

// filterCovers reports whether every topic matched by filter g is matched
// by filter f (MQTT rules: + is one level, # the rest including none; a
// first-level + or # does not match topics starting with $).
func filterCovers(f, g string) bool {
	fl, gl := strings.Split(f, "/"), strings.Split(g, "/")
	for i, fs := range fl {
		if i == 0 && (fs == "#" || fs == "+") && strings.HasPrefix(gl[0], "$") {
			return false // a leading wildcard never reaches $ topics
		}
		if fs == "#" {
			return true
		}
		if i >= len(gl) {
			return false
		}
		switch gs := gl[i]; {
		case gs == "#":
			return false // g reaches levels f does not
		case fs == "+":
		case fs != gs || gs == "+":
			return false
		}
	}
	return len(fl) == len(gl)
}
