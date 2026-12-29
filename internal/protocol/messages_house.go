package protocol

import (
	"encoding/json"

	"conduit/internal/entities/ha"
	"conduit/internal/house"
)

// House view frames (docs/rich-client.md "House view"). The gateway lists
// CapabilityHouseV1 in gateway_info.supports once a house plan is stored.
// A client that declares it draws `house` nodes and may send:
//
//   - house_get: the devices placed in a house and the automations.
//     house_state, then again whenever the plan or the automations change;
//     another device's placement arrives as house_changed.
//   - house_place, house_unplace: put a home entity somewhere, move it,
//     take it out. house_result.
//   - house_entities: home entities not placed yet, by pages.
//     house_entities_list.
//
// The plan itself is GET /api/houses/<id>/plan. Only the owner places
// devices. Commands go through entity_command, as for an entity node.

// CapabilityHouseV1 is declared by clients that draw house nodes.
const CapabilityHouseV1 = "house.v1"

// CapabilityHouseCamerasV1 is declared by clients that also draw cameras
// (/api/cameras) placed in a house, under the id "camera:<id>". Others are
// never sent one.
const CapabilityHouseCamerasV1 = "house.cameras.v1"

const (
	TypeHouseGet          MessageType = "house_get"
	TypeHousePlace        MessageType = "house_place"
	TypeHouseUnplace      MessageType = "house_unplace"
	TypeHouseEntities     MessageType = "house_entities"
	TypeHouseState        MessageType = "house_state"
	TypeHouseChanged      MessageType = "house_changed"
	TypeHouseResult       MessageType = "house_result"
	TypeHouseEntitiesList MessageType = "house_entities_list"
)

// HouseGet asks for a house's devices.
type HouseGet struct {
	BaseMessage
	RequestID string `json:"request_id"`
	House     string `json:"house"`
}

// HousePlace puts a home entity in a house or moves it.
type HousePlace struct {
	BaseMessage
	RequestID string `json:"request_id"`
	House     string `json:"house"`
	house.Placement
}

// HouseUnplace takes a home entity out of a house.
type HouseUnplace struct {
	BaseMessage
	RequestID string `json:"request_id"`
	House     string `json:"house"`
	Entity    string `json:"entity"`
}

// HouseEntities asks for home entities that are not placed yet.
type HouseEntities struct {
	BaseMessage
	RequestID string `json:"request_id"`
	House     string `json:"house"`
	// Query narrows by name, id or area, in any case.
	Query string `json:"query,omitempty"`
	// After is the last id of the page before.
	After string `json:"after,omitempty"`
	Limit int    `json:"limit,omitempty"`
}

// HouseState is what is in a house.
type HouseState struct {
	BaseMessage
	RequestID string `json:"request_id,omitempty"`
	House     string `json:"house"`
	// Plan names the plan's content (the ETag of the plan route); "" when
	// none is stored.
	Plan string `json:"plan,omitempty"`
	// Rev counts the house's placements' changes.
	Rev        int64             `json:"rev"`
	Placements []house.Placement `json:"placements"`
	// Editable: this connection may place devices.
	Editable bool `json:"editable"`
	// Shows: the gateway keeps what a device is drawn as (Placement.Shows).
	Shows bool `json:"shows"`
	// Outside: the gateway keeps devices outside the walls (Placement.OX, OY).
	Outside bool `json:"outside"`
	// DoorCameras: this connection is told of cameras, and the gateway keeps
	// the one chosen for a door (Placement.Camera).
	DoorCameras bool `json:"door_cameras"`
	// Automations are the owner's Home Assistant automations. Relations
	// says whether Home Assistant told what starts them and what they act
	// on; without it both lists are empty.
	Automations []ha.Relation `json:"automations"`
	Relations   bool          `json:"relations"`
}

// HouseChanged is one placement another device changed. A client whose rev
// is not the one before asks again (house_get).
type HouseChanged struct {
	BaseMessage
	House   string           `json:"house"`
	Rev     int64            `json:"rev"`
	Placed  *house.Placement `json:"placed,omitempty"`
	Removed string           `json:"removed,omitempty"`
}

// HouseResult answers house_place and house_unplace, and refuses the other
// two. Code is one of invalid_request, no_plan, unknown_entity, not_placed,
// full, rate_limited, not_allowed, unavailable.
type HouseResult struct {
	BaseMessage
	RequestID string           `json:"request_id"`
	OK        bool             `json:"ok"`
	Code      string           `json:"code,omitempty"`
	Message   string           `json:"message,omitempty"`
	House     string           `json:"house,omitempty"`
	Rev       int64            `json:"rev,omitempty"`
	Placed    *house.Placement `json:"placed,omitempty"`
}

// HouseEntity is one entity of the picker.
type HouseEntity struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Domain       string `json:"domain"`
	Area         string `json:"area,omitempty"`
	Controllable bool   `json:"controllable"`
}

// HouseEntitiesList is a page of the picker, sorted by id. More: ask again
// with after set to the last id.
type HouseEntitiesList struct {
	BaseMessage
	RequestID string        `json:"request_id"`
	House     string        `json:"house"`
	Entities  []HouseEntity `json:"entities"`
	More      bool          `json:"more"`
}

// parseHouseFrame decodes the client -> gateway house frames; ok is false
// for any other type.
func parseHouseFrame(t MessageType, data []byte) (interface{}, bool, error) {
	var msg interface{}
	switch t {
	case TypeHouseGet:
		msg = &HouseGet{}
	case TypeHousePlace:
		msg = &HousePlace{}
	case TypeHouseUnplace:
		msg = &HouseUnplace{}
	case TypeHouseEntities:
		msg = &HouseEntities{}
	default:
		return nil, false, nil
	}
	if err := json.Unmarshal(data, msg); err != nil {
		return nil, true, err
	}
	return msg, true, nil
}
