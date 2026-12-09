package entities

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxFriendlyNameBytes bounds a friendly name used in topics.
const maxFriendlyNameBytes = 128

// checkFriendlyName refuses names that cannot safely be part of an MQTT
// topic or would be confused with zigbee2mqtt's own topics:
//
//   - '+', '#' or NUL (a wildcard in a PUBLISH topic is a protocol
//     violation; brokers drop the connection),
//   - control, format, line- or paragraph-separator characters, or invalid
//     UTF-8,
//   - an empty segment (leading, trailing or doubled '/'),
//   - "bridge" as the first segment (zigbee2mqtt's own topics),
//   - "set", "get" or "availability" as the last segment (they would be
//     read as another device's command or availability topic),
//   - more than maxFriendlyNameBytes bytes.
func checkFriendlyName(name string) error {
	switch {
	case name == "":
		return errors.New("empty name")
	case len(name) > maxFriendlyNameBytes:
		return errors.New("name too long")
	case !utf8.ValidString(name):
		return errors.New("invalid UTF-8")
	case strings.ContainsAny(name, "+#\x00"):
		return errors.New("name contains an MQTT wildcard or NUL")
	}
	for _, r := range name {
		if unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp) {
			return errors.New("name contains a control or format character")
		}
	}
	segs := strings.Split(name, "/")
	for _, s := range segs {
		if s == "" {
			return errors.New("name has an empty topic segment")
		}
	}
	if segs[0] == "bridge" {
		return errors.New(`name starts with the "bridge" segment`)
	}
	switch segs[len(segs)-1] {
	case "set", "get", "availability":
		return errors.New("name ends with a reserved topic segment")
	}
	return nil
}

// safePublishTopic is the last check before a topic leaves the process.
func safePublishTopic(topic string) bool {
	return topic != "" && !strings.ContainsAny(topic, "+#\x00") && utf8.ValidString(topic)
}
