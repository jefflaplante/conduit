package surface

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// A form on a button of a plugin's tile (docs/plugins.md): a few fields
// the user fills in before the action runs.
//
//	{"type": "action", "action_id": "add", "label": "Add",
//	 "form": {"title": "Schedule a message", "fields": [
//	   {"name": "text", "label": "Message", "kind": "text"},
//	   {"name": "at", "label": "Time", "kind": "time", "default": "07:00"},
//	   {"name": "repeat", "label": "Repeat", "kind": "choice", "default": "daily",
//	    "options": [{"value": "once", "label": "Once"}, {"value": "daily", "label": "Every day"}]}]},
//	 "plugin": {"tool": "schedule_add",
//	            "args": {"text": "{{form.text}}", "at": "{{form.at}}", "repeat": "{{form.repeat}}"}}}
//
// A form goes with a `plugin` call and nothing else: on an `action` node,
// a list's row action and an action of a flapboard's compose. The client
// shows the fields, and sends what the user chose as `form` (name to
// value) with the tap. The gateway checks every value against the field
// (CleanForm) and fills it in as {{form.<name>}}; a value is only ever one
// argument of one plugin call.
//
// Three additions are for a message such as a mail (surface.forms.v1): a
// text field with `multiline` true takes several paragraphs, with their
// line breaks; `content` "email" says it holds mail addresses, for the
// keyboard; and `submit` names the sheet's button ("Send"). A client that
// does not know them is sent the form without them (form_legacy.go): a
// line of text, which is a value the field takes too.

// Form bounds.
const (
	FormMaxFields  = 6
	FormMaxOptions = 8
	// FormMaxLabel bounds a field's label, an option's label and value,
	// and the form's title.
	FormMaxLabel = 60
	// FormMaxSubmit bounds the form's `submit`.
	FormMaxSubmit = 24
	// FormMaxLongText is the most characters of a `multiline` field.
	FormMaxLongText = 10_000
)

// FormContentEmail is the one value of a text field's `content`.
const FormContentEmail = "email"

// Form field kinds.
const (
	FormKindTime   = "time"   // a time of day, sent as 24-hour HH:MM
	FormKindChoice = "choice" // one of `options`
	FormKindText   = "text"   // a line of text
)

// FormKinds are the values of a field's `kind`.
var FormKinds = []string{FormKindTime, FormKindChoice, FormKindText}

// formVarPrefix starts the template of a form field: {{form.<name>}}.
const formVarPrefix = "form."

var formTimeRe = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)

// FormField is one field of a validated form.
type FormField struct {
	Name     string
	Kind     string
	Options  []string // the values of a choice
	Optional bool     // a text field that may be left empty
	Long     bool     // a text field of several lines (`multiline`)
}

// validateForm checks a `form`.
func validateForm(val interface{}, path string) error {
	obj, ok := val.(map[string]interface{})
	if !ok {
		return verr(path, `must be an object {"fields": [{"name": ..., "label": ..., "kind": "time|choice|text"}, ...]}`)
	}
	for k := range obj {
		if k != "fields" && k != "title" && k != "submit" {
			return verr(path+"."+k, "unknown field (allowed: title, fields, submit)")
		}
	}
	if raw, has := obj["title"]; has {
		if s, ok := raw.(string); !ok || s == "" || len([]rune(s)) > FormMaxLabel {
			return verr(path+".title", "must be a string of up to %d characters", FormMaxLabel)
		}
	}
	if raw, has := obj["submit"]; has {
		if s, ok := raw.(string); !ok || s == "" || len([]rune(s)) > FormMaxSubmit {
			return verr(path+".submit", "must be a string of up to %d characters", FormMaxSubmit)
		}
	}
	fields, ok := obj["fields"].([]interface{})
	if !ok || len(fields) == 0 || len(fields) > FormMaxFields {
		return verr(path+".fields", "must be 1 to %d fields", FormMaxFields)
	}
	seen := map[string]bool{}
	for i, raw := range fields {
		fpath := fmt.Sprintf("%s.fields[%d]", path, i)
		f, ok := raw.(map[string]interface{})
		if !ok {
			return verr(fpath, "must be an object")
		}
		for k := range f {
			switch k {
			case "name", "label", "kind", "options", "default", "placeholder", "optional", "multiline", "content":
			default:
				return verr(fpath+"."+k, "unknown field (allowed: name, label, kind, options, default, placeholder, optional, multiline, content)")
			}
		}
		name, _ := f["name"].(string)
		if !pluginWordRe.MatchString(name) {
			return verr(fpath+".name", "must be a name (lower-case letters, digits and _)")
		}
		if seen[name] {
			return verr(fpath+".name", "duplicate field %q", name)
		}
		seen[name] = true
		if label, _ := f["label"].(string); label == "" || len([]rune(label)) > FormMaxLabel {
			return verr(fpath+".label", "is required, up to %d characters", FormMaxLabel)
		}
		kind, _ := f["kind"].(string)
		if !contains(FormKinds, kind) {
			return verr(fpath+".kind", "must be one of: %s", strings.Join(FormKinds, ", "))
		}
		var values []string
		opts, hasOpts := f["options"]
		switch {
		case kind == FormKindChoice:
			list, ok := opts.([]interface{})
			if !ok || len(list) == 0 || len(list) > FormMaxOptions {
				return verr(fpath+".options", "a choice needs 1 to %d options, each {value, label}", FormMaxOptions)
			}
			for j, raw := range list {
				opath := fmt.Sprintf("%s.options[%d]", fpath, j)
				o, ok := raw.(map[string]interface{})
				if !ok {
					return verr(opath, `must be an object {"value": ..., "label": ...}`)
				}
				for k := range o {
					if k != "value" && k != "label" {
						return verr(opath+"."+k, "unknown field (allowed: value, label)")
					}
				}
				value, _ := o["value"].(string)
				if clean, ok := CleanListInput(value); !ok || clean != value || len([]rune(value)) > FormMaxLabel || strings.Contains(value, "{{") {
					return verr(opath+".value", "is required: plain text of up to %d characters", FormMaxLabel)
				}
				if contains(values, value) {
					return verr(opath+".value", "duplicate option %q", value)
				}
				values = append(values, value)
				if label, _ := o["label"].(string); label == "" || len([]rune(label)) > FormMaxLabel {
					return verr(opath+".label", "is required, up to %d characters", FormMaxLabel)
				}
			}
		case hasOpts:
			return verr(fpath+".options", "is only for kind \"choice\"")
		}
		if err := validatePlaceholder(f, fpath); err != nil {
			return err
		}
		if _, has := f["placeholder"]; has && kind != FormKindText {
			return verr(fpath+".placeholder", "is only for kind \"text\"")
		}
		if raw, has := f["optional"]; has {
			if _, ok := raw.(bool); !ok {
				return verr(fpath+".optional", "must be true or false")
			}
			if kind != FormKindText {
				return verr(fpath+".optional", "is only for kind \"text\": a time and a choice always have a value")
			}
		}
		if raw, has := f["multiline"]; has {
			if _, ok := raw.(bool); !ok {
				return verr(fpath+".multiline", "must be true or false")
			}
			if kind != FormKindText {
				return verr(fpath+".multiline", "is only for kind \"text\"")
			}
		}
		if raw, has := f["content"]; has {
			if s, _ := raw.(string); s != FormContentEmail {
				return verr(fpath+".content", "must be %q", FormContentEmail)
			}
			if kind != FormKindText {
				return verr(fpath+".content", "is only for kind \"text\"")
			}
		}
		if raw, has := f["default"]; has {
			def, ok := raw.(string)
			if !ok {
				return verr(fpath+".default", "must be a string")
			}
			field := FormField{Name: name, Kind: kind, Options: values, Optional: true}
			field.Long, _ = f["multiline"].(bool)
			if _, ok := field.clean(def); !ok {
				return verr(fpath+".default", "is not a value this field takes")
			}
		}
	}
	return nil
}

// formFields is the fields of a validated form holder (an action), or nil.
func formFields(holder map[string]interface{}) []FormField {
	form, _ := holder["form"].(map[string]interface{})
	list, _ := form["fields"].([]interface{})
	var out []FormField
	for _, raw := range list {
		f, _ := raw.(map[string]interface{})
		field := FormField{}
		field.Name, _ = f["name"].(string)
		field.Kind, _ = f["kind"].(string)
		field.Optional, _ = f["optional"].(bool)
		field.Long, _ = f["multiline"].(bool)
		opts, _ := f["options"].([]interface{})
		for _, o := range opts {
			if m, ok := o.(map[string]interface{}); ok {
				value, _ := m["value"].(string)
				field.Options = append(field.Options, value)
			}
		}
		if field.Name != "" {
			out = append(out, field)
		}
	}
	return out
}

// clean is one value as the plugin is given it.
func (f FormField) clean(v string) (string, bool) {
	switch f.Kind {
	case FormKindTime:
		return v, formTimeRe.MatchString(v)
	case FormKindChoice:
		return v, contains(f.Options, v)
	case FormKindText:
		if strings.TrimSpace(v) == "" {
			return "", f.Optional
		}
		if f.Long {
			return cleanLongText(v)
		}
		return CleanListInput(v)
	}
	return "", false
}

// cleanLongText is CleanListInput for a text of several lines: line breaks
// (written as \n) and tabs stay. ok is false when nothing is left or it is
// longer than FormMaxLongText characters.
func cleanLongText(s string) (string, bool) {
	s = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\u2028", "\n", "\u2029", "\n").Replace(s)
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case unicode.IsControl(r), r == unicode.ReplacementChar, unicode.Is(unicode.Cf, r) && r != '\u200d':
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	return s, s != "" && len([]rune(s)) <= FormMaxLongText
}

// CleanForm checks the values a client sent against the fields: a time is
// 24-hour HH:MM, a choice is one of its options, text is cleaned like a
// typed line. ok is false when a value is missing or wrong, or when one
// was sent for a field the form does not have.
func CleanForm(fields []FormField, values map[string]string) (map[string]string, bool) {
	if len(values) > len(fields) {
		return nil, false
	}
	out := make(map[string]string, len(fields))
	for _, f := range fields {
		v, ok := f.clean(values[f.Name])
		if !ok {
			return nil, false
		}
		out[f.Name] = v
	}
	for name := range values {
		if _, known := out[name]; !known {
			return nil, false
		}
	}
	return out, true
}

// argRefs is every template name the string arguments of the plugin call
// under holder use.
func argRefs(holder map[string]interface{}) []string {
	obj, _ := holder["plugin"].(map[string]interface{})
	args, _ := obj["args"].(map[string]interface{})
	var out []string
	for _, v := range args {
		s, _ := v.(string)
		refs, _ := pluginTemplateRefs(s)
		out = append(out, refs...)
	}
	return out
}

// validateFormUse checks, for one holder of a plugin call (an action),
// that `form` and {{form.<name>}} go together: a form needs a plugin call,
// every field is given to the tool, and no argument names a field the form
// does not have.
func validateFormUse(holder map[string]interface{}, path string) error {
	_, hasForm := holder["form"]
	_, hasPlugin := holder["plugin"]
	if hasForm && !hasPlugin {
		return verr(path+".form", "is only for an action that calls a plugin tool with `plugin`")
	}
	declared := map[string]bool{}
	for _, f := range formFields(holder) {
		declared[f.Name] = true
	}
	used := map[string]bool{}
	for _, ref := range argRefs(holder) {
		name, isForm := strings.CutPrefix(ref, formVarPrefix)
		if !isForm {
			continue
		}
		if !declared[name] {
			return verr(path+".plugin.args", "uses {{form.%s}}: give the action a `form` with a field of that name", clipTemplateName(name))
		}
		used[name] = true
	}
	for name := range declared {
		if !used[name] {
			return verr(path+".form", "field %q is not used: give it to the tool as {{form.%s}} in one argument", name, name)
		}
	}
	return nil
}

// expandArgs is a plugin call's arguments with each template replaced, in
// one pass, so a value that looks like a template stays text. pairs are
// template name and value alternately; form is added as form.<name>.
func expandArgs(args map[string]interface{}, form map[string]string, pairs ...string) map[string]interface{} {
	repl := make([]string, 0, len(pairs)+2*len(form))
	for i := 0; i+1 < len(pairs); i += 2 {
		repl = append(repl, "{{"+pairs[i]+"}}", pairs[i+1])
	}
	for name, v := range form {
		repl = append(repl, "{{"+formVarPrefix+name+"}}", v)
	}
	r := strings.NewReplacer(repl...)
	out := make(map[string]interface{}, len(args))
	for k, v := range args {
		if s, ok := v.(string); ok {
			v = r.Replace(s)
		}
		out[k] = v
	}
	return out
}

// ActionForm is the form of the action node actionID under root (the
// first that has the id), for a tap on it.
func ActionForm(root Node, actionID string) []FormField {
	var fields []FormField
	found := false
	var walk func(n Node, depth int)
	walk = func(n Node, depth int) {
		if n == nil || depth > 64 || found {
			return
		}
		if t, _ := n["type"].(string); t == "action" {
			if id, _ := n["action_id"].(string); id == actionID {
				fields, found = formFields(n), true
				return
			}
		}
		kids, _ := n["children"].([]interface{})
		for _, k := range kids {
			if child, ok := k.(map[string]interface{}); ok {
				walk(child, depth+1)
			}
		}
	}
	walk(root, 0)
	return fields
}

// ExpandActionPlugin is an action node's arguments with the form's values
// (already cleaned) filled in.
func ExpandActionPlugin(c ListPluginCall, form map[string]string) map[string]interface{} {
	return expandArgs(c.Args, form)
}
