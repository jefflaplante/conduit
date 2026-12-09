package entities

import (
	"encoding/json"
	"slices"
)

// Compile turns a validated command for one of this source's entities into
// the zigbee2mqtt set message. e is the entity as the commander checked
// it: when its id now belongs to a different device (Identity differs),
// Compile refuses with unavailable rather than command that device. It
// re-checks what only the device knows (which properties exist and are
// settable, colour temperature range) and refuses anything it cannot
// express exactly; toggle must already be resolved. The payload is built
// with encoding/json.
func (z *Z2M) Compile(e Entity, c Command) (MQTTPublish, error) {
	id := e.ID
	z.specMu.RLock()
	t, ok := z.byID[id]
	online, known := z.devAvail[t.device]
	bridge := z.bridgeOnline
	z.specMu.RUnlock()
	if !ok {
		return MQTTPublish{}, errf(CodeUnavailable, "%s is not a zigbee2mqtt entity", id)
	}
	if identityOf(t.ieee) != e.Identity {
		return MQTTPublish{}, errf(CodeUnavailable, "%s now refers to a different device", id)
	}
	if !bridge || known && !online {
		return MQTTPublish{}, errf(CodeUnavailable, "%s is offline", id)
	}
	spec := t.ent
	if !spec.settable {
		return MQTTPublish{}, errf(CodeNotControllable, "%s is read-only", id)
	}
	body := map[string]any{}
	bad := func() (MQTTPublish, error) {
		return MQTTPublish{}, errf(CodeInvalid, "%s does not support %s", id, c.Action)
	}
	switch c.Action {
	case ActionTurnOn, ActionTurnOff:
		if spec.kind != kindOnOff || !spec.stateSettable || !slices.Contains(spec.caps, CapOnOff) {
			return bad()
		}
		if c.Action == ActionTurnOff {
			if len(c.Value) > 0 {
				return MQTTPublish{}, errf(CodeInvalid, "turn_off takes no value")
			}
			body[spec.stateProp] = spec.valueOff
			break
		}
		body[spec.stateProp] = spec.valueOn
		if err := z.lightValues(spec, c, body, 1); err != nil {
			return MQTTPublish{}, err
		}
	case ActionSet:
		if len(c.Value) == 0 {
			return MQTTPublish{}, errf(CodeInvalid, "set needs a value")
		}
		switch spec.kind {
		case kindOnOff:
			if err := z.lightValues(spec, c, body, 0); err != nil {
				return MQTTPublish{}, err
			}
			// set brightness 0 means off; anything else also switches on.
			if b, ok := body[spec.brightProp]; ok && spec.stateSettable {
				if b == 0 {
					delete(body, spec.brightProp)
					body[spec.stateProp] = spec.valueOff
				} else {
					body[spec.stateProp] = spec.valueOn
				}
			}
		case kindCover:
			p, ok := c.Value["position"]
			if len(c.Value) != 1 || !ok || !spec.posSettable || !slices.Contains(spec.caps, CapPosition) {
				return bad()
			}
			f, ok := toFloat(p)
			if !ok || f < 0 || f > 100 {
				return MQTTPublish{}, errf(CodeInvalid, "position must be between 0 and 100")
			}
			body[spec.posProp] = int(f + 0.5)
		default:
			return bad()
		}
	case ActionOpen, ActionClose, ActionStop:
		if spec.kind != kindCover || len(c.Value) > 0 {
			return bad()
		}
		switch {
		case spec.stateSettable && (c.Action != ActionStop || spec.coverStop):
			body[spec.stateProp] = map[string]string{ActionOpen: "OPEN", ActionClose: "CLOSE", ActionStop: "STOP"}[c.Action]
		case spec.posSettable && c.Action != ActionStop:
			// Only the position is settable: open and close are 100 and 0.
			body[spec.posProp] = map[string]int{ActionOpen: 100, ActionClose: 0}[c.Action]
		default:
			return bad()
		}
	case ActionLock, ActionUnlock:
		if spec.kind != kindLock || !spec.stateSettable || len(c.Value) > 0 || !slices.Contains(spec.caps, CapLock) {
			return bad()
		}
		if c.Action == ActionLock {
			body[spec.stateProp] = spec.valueOn
		} else {
			body[spec.stateProp] = spec.valueOff
		}
	default:
		return bad()
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return MQTTPublish{}, errf(CodeInvalid, "cannot encode command for %s", id)
	}
	topic := z.base + "/" + t.device + "/set"
	if !safePublishTopic(topic) { // names are checked on intake; this is the second line
		return MQTTPublish{}, errf(CodeNotControllable, "%s has an unusable topic", id)
	}
	return MQTTPublish{Topic: topic, Payload: payload}, nil
}

// lightValues adds brightness and color_temp from c.Value to body.
// minBrightness is 1 for turn_on and 0 for set. Any other key is refused.
func (z *Z2M) lightValues(e *z2mEntity, c Command, body map[string]any, minBrightness float64) error {
	for k, v := range c.Value {
		f, ok := toFloat(v)
		if !ok {
			return errf(CodeInvalid, "%s must be a number", k)
		}
		switch k {
		case "brightness":
			if e.brightProp == "" || !slices.Contains(e.caps, CapBrightness) {
				return errf(CodeInvalid, "%s has no brightness", e.id)
			}
			if f < minBrightness || f > 100 {
				return errf(CodeInvalid, "brightness must be between %s and 100", shortNumber(minBrightness))
			}
			body[e.brightProp] = pctToBrightness(f, e.brightMax)
		case "color_temp_k":
			if e.ctProp == "" || !slices.Contains(e.caps, CapColorTemp) || c.Action != ActionTurnOn {
				return errf(CodeInvalid, "%s does not take color_temp_k with %s", e.id, c.Action)
			}
			if f < minColorTempK || f > maxColorTempK {
				return errf(CodeInvalid, "color_temp_k must be between %d and %d", minColorTempK, maxColorTempK)
			}
			body[e.ctProp] = kelvinToMired(f, e.ctMin, e.ctMax)
		default:
			return errf(CodeInvalid, "%s does not take %q", c.Action, clipForError(k))
		}
	}
	return nil
}
