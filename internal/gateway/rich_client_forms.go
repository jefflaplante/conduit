package gateway

import "conduit/internal/surface"

// The form additions (surface/action_form.go: a field of several lines, one
// for mail addresses, the button's own name) go out as stored to clients
// that declared surface.forms.v1 and left out for the others. Every send of
// a surface op passes through formsOp, innermost of barsOp.

// FormsCapable reports whether the client draws the form additions.
func (c *Client) FormsCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.forms
}

func (c *Client) setFormsCapable(v bool) {
	c.mu.Lock()
	c.forms = v
	c.mu.Unlock()
}

// formsOp is op as client c is sent it.
func formsOp(c *Client, op *surface.Op) *surface.Op {
	if c.FormsCapable() {
		return op
	}
	return surface.LegacyFormsOp(op)
}
