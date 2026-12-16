package protocol

// CapabilitySurfaceRichV1 is declared by clients that draw the rich scene
// additions (surface/rich_nodes.go): a plugin tile's header `detail`; a
// list item's `image`, `lead`, `value` and `value_detail`; an action
// node's `sheet` (with surface.sheet.v1 they open it by sending
// surface_sheet_open with action_id); the text style "chip"; the action
// icon names on an `icon` node; a gauge's `center`; a chart's kind "dots",
// series `kind`, `highlight`, `axis` and `legend`; and `tone` on a
// progress bar. The gateway lists it in gateway_info.supports whenever the
// surface is on. A client that never declared it is sent a form made of
// what it knows (surface.LegacyRichOp), on the canvas, on pinned widgets,
// on the home screen and in sheets alike.
const CapabilitySurfaceRichV1 = "surface.rich.v1"
