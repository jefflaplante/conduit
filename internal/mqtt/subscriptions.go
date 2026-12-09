package mqtt

import "strings"

// AddSubscriptions adds topic filters the gateway itself needs (home
// entity sources) to the ones the owner configured in mqtt.topics, so
// those messages arrive even when mqtt.topics does not list them. A
// filter already covered by a configured or earlier one (an equal
// filter, or a wider one such as "#") is not added, so the broker is
// not asked twice for the same messages. It returns the filters it
// added. Call it before Start: the client subscribes to the list it was
// started with, on every (re)connect.
func (s *Service) AddSubscriptions(filters ...string) []string {
	var added []string
	for _, f := range filters {
		if f == "" || s.coveredFilter(f) {
			continue
		}
		s.cfg.Topics = append(s.cfg.Topics, f)
		added = append(added, f)
	}
	return added
}

// coveredFilter reports whether a filter in s.cfg.Topics matches every
// topic f matches.
func (s *Service) coveredFilter(f string) bool {
	for _, have := range s.cfg.Topics {
		if filterCovers(have, f) {
			return true
		}
	}
	return false
}

// filterCovers reports whether every topic matched by filter g is matched
// by filter f (MQTT rules: + is one level, # the rest including none).
func filterCovers(f, g string) bool {
	fl, gl := strings.Split(f, "/"), strings.Split(g, "/")
	for i, fs := range fl {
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
