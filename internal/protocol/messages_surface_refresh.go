package protocol

// Refresh: the owner asks for the home screen's tiles to be drawn again
// now, with what their owners hold at this moment
// (gateway/plugin_redraw.go).

const (
	// client -> gateway: draw the home tiles again now
	TypeSurfaceRefresh MessageType = "surface_refresh"
	// gateway -> client: the answer to a surface_refresh
	TypeSurfaceRefreshed MessageType = "surface_refreshed"
)

// CapabilitySurfaceRefreshV1 is listed in gateway_info's `supports` for
// owner connections of a gateway that answers surface_refresh. A client
// declares nothing: it may send the frame once it has seen this.
const CapabilitySurfaceRefreshV1 = "surface.refresh.v1"

// SurfaceRefresh asks the gateway to draw plugin tiles again now and to
// send this connection the entities' state again. Page, the id of a home
// page, narrows it to the tiles on that page; Plugin to one plugin's
// tiles; both empty means every tile. Sheets this connection holds open
// are drawn with them. Tiles the agent draws (in a turn or on a schedule)
// are not touched: drawing those costs a model turn. Always answered with
// a SurfaceRefreshed.
type SurfaceRefresh struct {
	BaseMessage
	Scope     string `json:"scope,omitempty"` // "home"
	Page      string `json:"page,omitempty"`
	Plugin    string `json:"plugin,omitempty"`
	RequestID string `json:"request_id"`
}

// SurfaceRefreshed answers a surface_refresh once the draws are done.
// The tiles whose scene changed were sent as home ops before it. Drawn
// counts the tiles the plugins were asked for; Fresh those left alone
// because they were drawn within the last few seconds; Failed names the
// drawn tiles that now show an error.
type SurfaceRefreshed struct {
	BaseMessage
	RequestID string   `json:"request_id"`
	OK        bool     `json:"ok"`
	Drawn     int      `json:"drawn"`
	Fresh     int      `json:"fresh,omitempty"`
	Failed    []string `json:"failed,omitempty"`
	// Code when OK is false: forbidden, invalid_request, rate_limited,
	// draining, unavailable.
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}
