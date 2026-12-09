package entities

import (
	"encoding/json"
	"slices"
)

// Compile turns a validated command for one of this source's entities into
// the zigbee2mqtt set message. It re-checks what only the device knows
// (which properties exist, colour temperature range) and refuses anything
// it cannot express exactly; toggle must already be resolved. The payload
// is built with encoding/json.
func (z *Z2M) Compile(id string, c Command) (MQTTPublish, error) {
	z.specMu.RLock()
	t, ok := z.byID[id]
	online, known := z.devAvail[t.device]
	bridge := z.bridgeOnline
	z.specMu.RUnlock()
	if !ok {
		return MQTTPublish{}, errf(CodeUnavailable, "%s is not a zigbee2mqtt entity", id)
	}
	if !bridge || known && !online {
		return MQTTPublish{}, errf(CodeUnavailable, "%s is offline", id)
	}
	e := t.ent
	if !e.settable {
		return MQTTPublish{}, errf(CodeNotControllable, "%s is read-only", id)
	}
	body := map[string]any{}
	bad := func() (MQTTPublish, error) {
		return MQTTPublish{}, errf(CodeInvalid, "%s does not support %s", id, c.Action)
	}
	switch c.Action {
	case ActionTurnOn, ActionTurnOff:
		if e.kind != kindOnOff || e.stateProp == "" || !slices.Contains(e.caps, CapOnOff) {
			return bad()
		}
		if c.Action == ActionTurnOff {
			if len(c.Value) > 0 {
				return MQTTPublish{}, errf(CodeInvalid, "turn_off takes no value")
			}
			body[e.stateProp] = e.valueOff
			break
		}
		body[e.stateProp] = e.valueOn
		if err := z.lightValues(e, c, body, 1); err != nil {
			return MQTTPublish{}, err
		}
	case ActionSet:
		if len(c.Value) == 0 {
			return MQTTPublish{}, errf(CodeInvalid, "set needs a value")
		}
		switch e.kind {
		case kindOnOff:
			if err := z.lightValues(e, c, body, 0); err != nil {
				return MQTTPublish{}, err
			}
			// set brightness 0 means off; anything else also switches on.
			if b, ok := body[e.brightProp]; ok && e.stateProp != "" {
				if b == 0 {
					delete(body, e.brightProp)
					body[e.stateProp] = e.valueOff
				} else {
					body[e.stateProp] = e.valueOn
				}
			}
		case kindCover:
			p, ok := c.Value["position"]
			if len(c.Value) != 1 || !ok || e.posProp == "" || !slices.Contains(e.caps, CapPosition) {
				return bad()
			}
			f, ok := toFloat(p)
			if !ok || f < 0 || f > 100 {
				return MQTTPublish{}, errf(CodeInvalid, "position must be between 0 and 100")
			}
			body[e.posProp] = int(f + 0.5)
		default:
			return bad()
		}
	case ActionOpen, ActionClose, ActionStop:
		if e.kind != kindCover || e.stateProp == "" || len(c.Value) > 0 {
			return bad()
		}
		if c.Action == ActionStop && !slices.Contains(e.caps, CapStop) {
			return bad()
		}
		body[e.stateProp] = map[string]string{ActionOpen: "OPEN", ActionClose: "CLOSE", ActionStop: "STOP"}[c.Action]
	case ActionLock, ActionUnlock:
		if e.kind != kindLock || e.stateProp == "" || len(c.Value) > 0 || !slices.Contains(e.caps, CapLock) {
			return bad()
		}
		if c.Action == ActionLock {
			body[e.stateProp] = e.valueOn
		} else {
			body[e.stateProp] = e.valueOff
		}
	default:
		return bad()
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return MQTTPublish{}, errf(CodeInvalid, "cannot encode command for %s", id)
	}
	return MQTTPublish{Topic: z.base + "/" + t.device + "/set", Payload: payload}, nil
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
