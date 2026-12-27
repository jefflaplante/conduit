package protocol

// CapabilitySurfaceFormsV1 is declared by clients that draw the form
// additions (surface/action_form.go): a text field of several lines
// (`multiline`), one that holds mail addresses (`content`), and the name of
// the form's button (`submit`). The gateway lists it in
// gateway_info.supports whenever the surface is on, and in a plugin's view
// request. A client that never declared it is sent the form without them
// (surface.LegacyFormsOp).
const CapabilitySurfaceFormsV1 = "surface.forms.v1"
