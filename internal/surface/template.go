package surface

// Templates are ready-made layouts a client offers. They are a convenience,
// never a requirement: the agent can always describe its own layout with
// stack, grid and panel, and a client that does not know a template name
// stacks the template's children in order.
//
// A client advertises its templates in client_hello. The gateway keeps the
// list with the connection and shows it to the agent on request (the Canvas
// and Widget tools' "templates" action).

// TemplateSlot is one named place in a template.
type TemplateSlot struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// Template describes one client-side layout.
type Template struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Slots       []TemplateSlot `json:"slots,omitempty"`
}

// Bounds on what one client may advertise. The list is client-supplied text
// that reaches the model, so it is kept short.
const (
	maxTemplates           = 32
	maxTemplateSlots       = 16
	maxTemplateDescription = 240
)

// SanitizeTemplates returns the usable part of a client's advertised list:
// entries with invalid names are dropped, duplicates keep the first, and
// descriptions and counts are capped.
func SanitizeTemplates(in []Template) []Template {
	out := make([]Template, 0, len(in))
	seen := map[string]struct{}{}
	for _, t := range in {
		if len(out) >= maxTemplates {
			break
		}
		if !ValidID(t.Name) {
			continue
		}
		if _, dup := seen[t.Name]; dup {
			continue
		}
		seen[t.Name] = struct{}{}
		clean := Template{Name: t.Name, Description: clip(t.Description, maxTemplateDescription)}
		slotSeen := map[string]struct{}{}
		for _, s := range t.Slots {
			if len(clean.Slots) >= maxTemplateSlots {
				break
			}
			if !ValidID(s.Name) {
				continue
			}
			if _, dup := slotSeen[s.Name]; dup {
				continue
			}
			slotSeen[s.Name] = struct{}{}
			clean.Slots = append(clean.Slots, TemplateSlot{Name: s.Name, Description: clip(s.Description, maxTemplateDescription)})
		}
		out = append(out, clean)
	}
	return out
}

func clip(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

// TemplateLister returns the templates offered by the clients currently
// showing sessionKey. The gateway provides it.
type TemplateLister func(sessionKey string) []Template

// SetTemplateLister installs the lookup. Safe for concurrent use.
func (h *Hub) SetTemplateLister(l TemplateLister) {
	h.mu.Lock()
	h.templates = l
	h.mu.Unlock()
}

// Templates returns the layouts offered by clients attached to sessionKey
// (nil when none is attached or none offers any).
func (h *Hub) Templates(sessionKey string) []Template {
	h.mu.RLock()
	l := h.templates
	h.mu.RUnlock()
	if l == nil {
		return nil
	}
	return l(sessionKey)
}
