package haclient

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"conduit/internal/entities/ha"
)

// maxListItems bounds every decoded list (states, registries).
const maxListItems = 100000

// rawState is one state object of get_states, GET /api/states or a
// state_changed event.
type rawState struct {
	EntityID    string         `json:"entity_id"`
	State       string         `json:"state"`
	Attributes  map[string]any `json:"attributes"`
	LastChanged string         `json:"last_changed"`
}

func (r rawState) event() ha.StateEvent {
	t, _ := time.Parse(time.RFC3339Nano, r.LastChanged)
	return ha.StateEvent{EntityID: r.EntityID, State: r.State, Attributes: r.Attributes, LastChanged: t}
}

func toStates(raw []rawState) []ha.StateEvent {
	out := make([]ha.StateEvent, 0, len(raw))
	for _, r := range raw {
		out = append(out, r.event())
	}
	return out
}

type rawEntry struct {
	EntityID       string `json:"entity_id"`
	UniqueID       string `json:"unique_id"`
	Platform       string `json:"platform"`
	DeviceID       string `json:"device_id"`
	AreaID         string `json:"area_id"`
	Name           string `json:"name"`
	OriginalName   string `json:"original_name"`
	DisabledBy     string `json:"disabled_by"`
	HiddenBy       string `json:"hidden_by"`
	EntityCategory string `json:"entity_category"`
	RegistryID     string `json:"id"`
}

type rawDevice struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	NameByUser  string  `json:"name_by_user"`
	AreaID      string  `json:"area_id"`
	Identifiers [][]any `json:"identifiers"`
}

type rawArea struct {
	AreaID string `json:"area_id"`
	Name   string `json:"name"`
}

type rawConfig struct {
	UnitSystem struct {
		Temperature string `json:"temperature"`
	} `json:"unit_system"`
}

func toEntries(raw []rawEntry) []ha.RegistryEntry {
	out := make([]ha.RegistryEntry, 0, len(raw))
	for _, r := range raw {
		out = append(out, ha.RegistryEntry(r))
	}
	return out
}

func toDevices(raw []rawDevice) []ha.Device {
	out := make([]ha.Device, 0, len(raw))
	for _, r := range raw {
		d := ha.Device{ID: r.ID, Name: r.Name, AreaID: r.AreaID}
		if r.NameByUser != "" {
			d.Name = r.NameByUser
		}
		for _, id := range r.Identifiers {
			if len(id) != 2 {
				continue
			}
			a, okA := id[0].(string)
			b, okB := id[1].(string)
			if okA && okB {
				d.Identifiers = append(d.Identifiers, [2]string{a, b})
			}
		}
		out = append(out, d)
	}
	return out
}

func toAreas(raw []rawArea) []ha.Area {
	out := make([]ha.Area, 0, len(raw))
	for _, r := range raw {
		out = append(out, ha.Area{ID: r.AreaID, Name: r.Name})
	}
	return out
}

// listOf returns a decoder that streams a JSON array into *dst one element
// at a time, so a large result is never held twice. An element of the
// wrong shape is skipped and counted in *dropped (HA schema drift must not
// cut the connection), as is every element beyond maxListItems.
func listOf[T any](dst *[]T, dropped *int) func(*json.Decoder) error {
	return func(dec *json.Decoder) error {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		if tok == nil { // null
			return nil
		}
		if d, ok := tok.(json.Delim); !ok || d != '[' {
			return errors.New("result is not a list")
		}
		for dec.More() {
			var v T
			err := dec.Decode(&v)
			var te *json.UnmarshalTypeError
			switch {
			case errors.As(err, &te):
				*dropped++
				continue
			case err != nil:
				return err
			}
			if len(*dst) < maxListItems {
				*dst = append(*dst, v)
			} else {
				*dropped++
			}
		}
		_, err = dec.Token() // ']'
		return err
	}
}

// valueOf returns a decoder for a single JSON value.
func valueOf[T any](dst *T) func(*json.Decoder) error {
	return func(dec *json.Decoder) error { return dec.Decode(dst) }
}

// wsError is the error object of a failed result.
type wsError struct {
	Code           string `json:"code"`
	Message        string `json:"message"`
	TranslationKey string `json:"translation_key"`
}

type wsEvent struct {
	EventType string `json:"event_type"`
	Data      struct {
		EntityID string    `json:"entity_id"`
		NewState *rawState `json:"new_state"`
		// entity_registry_updated: the renamed entity's previous id.
		OldEntityID string `json:"old_entity_id"`
		// device_registry_updated: the changed device.
		DeviceID string `json:"device_id"`
	} `json:"data"`
}

// frame is one decoded WebSocket message.
type frame struct {
	ID      int
	Type    string
	Success bool
	Error   *wsError
	Event   *wsEvent
	// decErr is the result decoder's error, reported to the waiting
	// request instead of cutting the connection.
	decErr error
}

// readFrame decodes one message. A result whose id is already known is
// streamed straight into that request's decoder (HA writes "id" first);
// otherwise it is buffered and decoded at the end.
func readFrame(r io.Reader, target func(id int) func(*json.Decoder) error) (frame, error) {
	var f frame
	dec := json.NewDecoder(r)
	tok, err := dec.Token()
	if err != nil {
		return f, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return f, errors.New("message is not a JSON object")
	}
	hasID := false
	var late json.RawMessage
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return f, err
		}
		key, _ := kt.(string)
		switch key {
		case "id":
			err = dec.Decode(&f.ID)
			hasID = err == nil
		case "type":
			err = dec.Decode(&f.Type)
		case "success":
			err = dec.Decode(&f.Success)
		case "error":
			err = dec.Decode(&f.Error)
		case "event":
			err = dec.Decode(&f.Event)
		case "result":
			if hasID {
				if d := target(f.ID); d != nil {
					f.decErr = d(dec)
					if f.decErr != nil {
						return f, fmt.Errorf("result of request %d: %w", f.ID, f.decErr)
					}
					continue
				}
			}
			err = dec.Decode(&late)
		default:
			var skip json.RawMessage
			err = dec.Decode(&skip)
		}
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) {
			continue // a field of an unexpected type: ignore it
		}
		if err != nil {
			return f, err
		}
	}
	if late != nil && hasID {
		if d := target(f.ID); d != nil {
			f.decErr = d(json.NewDecoder(bytes.NewReader(late)))
		}
	}
	return f, nil
}
