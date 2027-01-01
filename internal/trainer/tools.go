package trainer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"

	"conduit/internal/ai"
)

// brief is what one answer about a client works with.
type brief struct {
	name  string
	tools []ai.Tool
	reads map[string]bool
}

const proposeTool = "reps_routine_put"

const proposeText = "Propose a change to one day of the client's program (base_rev = the rev programme_get shows), or a new day (base_rev 0, no id). The whole routine is replaced, so give every exercise that stays. To use an exercise the program does not have, search reps_catalog, put it in new_exercises by the catalog's name, and use that name as the item's exercise_id. The trainer sees a card with what changes, and nothing changes unless they accept it; what they did is told with their next message. An accepted change is in the program the trainer writes, and reaches the client only when the trainer sends it."

// brief asks reps who the client is and which reads there are. The list is
// reps' own; anything on it is read for this client and no other.
func (s *Service) brief(ctx context.Context, client string) (*brief, error) {
	res, err := s.reps.Call(ctx, "trainer_brief", map[string]any{"client": client})
	if err != nil {
		return nil, err
	}
	var said struct {
		Name  string `json:"name"`
		Tools []struct {
			Name        string         `json:"name"`
			Description string         `json:"description"`
			InputSchema map[string]any `json:"input_schema"`
		} `json:"tools"`
		ItemSchema map[string]any `json:"item_schema"`
	}
	if err := json.Unmarshal(res.Data, &said); err != nil || len(said.Tools) == 0 {
		return nil, errors.New("reps did not say what can be read")
	}
	b := &brief{name: said.Name, reads: map[string]bool{}}
	for _, t := range said.Tools {
		b.reads[t.Name] = true
		b.tools = append(b.tools, ai.Tool{Name: "reps_" + t.Name, Description: t.Description, Parameters: t.InputSchema})
	}
	text := func(of string) map[string]any { return map[string]any{"type": "string", "description": of} }
	b.tools = append(b.tools, ai.Tool{Name: proposeTool, Description: proposeText, Parameters: map[string]any{
		"type": "object", "additionalProperties": false, "required": []string{"name", "items", "base_rev"},
		"properties": map[string]any{
			"id":       text("The routine's id. Leave out for a new day."),
			"name":     text("The day's name."),
			"items":    map[string]any{"type": "array", "items": said.ItemSchema, "description": "The exercises, in order."},
			"note":     text("A note on the day."),
			"base_rev": map[string]any{"type": "integer", "description": "The rev programme_get shows; 0 for a new day."},
			"new_exercises": map[string]any{"type": "array", "description": "Exercises the program does not have yet.",
				"items": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"name"},
					"properties": map[string]any{
						"name":      text("The name. One the catalog has takes the catalog's values for what is left out."),
						"equipment": text("barbell, dumbbell, machine, cable, bodyweight or other."),
						"muscles":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						"kind":      text("weight_reps, bodyweight_load or timed."),
					}}},
		}}})
	return b, nil
}

// tool runs one call. What is not on the list does not exist here, and the
// client is this conversation's, whatever the arguments say.
func (t *talk) tool(ctx context.Context, who *brief, call ai.ToolCall) (text string, failed bool) {
	if call.Name == proposeTool {
		return t.propose(ctx, who, call.Args)
	}
	short, ok := strings.CutPrefix(call.Name, "reps_")
	if !ok || !who.reads[short] {
		return "There is no tool " + call.Name + " here.", true
	}
	args := call.Args
	if args == nil {
		args = map[string]any{}
	}
	res, err := t.s.reps.Call(ctx, "trainer_read", map[string]any{"client": t.client, "tool": short, "args": args})
	if err != nil {
		text, failed = why(err), true
	} else {
		text = res.Content
	}
	if ctx.Err() == nil {
		t.mu.Lock()
		t.add(Item{Kind: "tool", Text: "Read training: " + strings.ReplaceAll(strings.TrimSuffix(short, "_get"), "_", " "), Failed: failed})
		t.save()
		t.mu.Unlock()
	}
	return text, failed
}

// why is a failure in words the model may have.
func why(err error) string {
	var no *Refusal
	if errors.As(err, &no) {
		return no.Reason
	}
	return "reps did not answer."
}

type day struct {
	ID    string            `json:"id"`
	Name  string            `json:"name"`
	Note  string            `json:"note"`
	Rev   int64             `json:"rev"`
	Items []json.RawMessage `json:"items"`
}

// propose has reps work the change out, and puts it on a card.
func (t *talk) propose(ctx context.Context, who *brief, in map[string]any) (string, bool) {
	no := func(reason string) (string, bool) { return "No card was shown: " + reason, true }
	now, err := t.s.reps.Call(ctx, "trainer_read", map[string]any{"client": t.client, "tool": "programme_get", "args": map[string]any{}})
	if err != nil {
		return no(why(err))
	}
	var have struct {
		Programme struct {
			Routines []day `json:"routines"`
		} `json:"programme"`
	}
	if err := json.Unmarshal(now.Data, &have); err != nil {
		return no("the program could not be read.")
	}
	args := maps.Clone(in)
	if args == nil {
		args = map[string]any{}
	}
	args["client"] = t.client
	if _, ok := args["base_rev"]; !ok {
		return no("base_rev is required.")
	}
	var old *day
	for i, r := range have.Programme.Routines {
		if id, _ := args["id"].(string); id != "" && r.ID == id {
			old = &have.Programme.Routines[i]
		}
	}
	if old != nil {
		restore(args, old, who.name)
	}
	res, err := t.s.reps.Call(ctx, "trainer_propose", args)
	if err != nil {
		return no(why(err))
	}
	var made struct {
		Routine   json.RawMessage `json:"routine"`
		Exercises json.RawMessage `json:"exercises"`
	}
	var new day
	if err := json.Unmarshal(res.Data, &made); err != nil {
		return no("reps did not answer properly.")
	}
	if err := json.Unmarshal(made.Routine, &new); err != nil {
		return no("reps did not answer properly.")
	}
	title := "New day: " + new.Name
	if old != nil {
		title = old.Name
		if same(old, &new) {
			return no("nothing in it is different from the routine as it is.")
		}
	}
	program, err := json.Marshal(map[string]any{"acked": []string{}, "programme": map[string]any{
		"exercises": made.Exercises, "routines": []json.RawMessage{made.Routine}}})
	if err != nil {
		return no("reps did not answer properly.")
	}
	if ctx.Err() != nil {
		return "", true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.add(Item{Kind: "card", Text: title, State: "waiting", Program: program})
	t.save()
	return "The trainer sees the card now. Nothing is changed yet, and what they decide is told with their next message. Say in a sentence why you suggest it, and end your answer.", false
}

// restore puts a name or a note that the model read without the client's
// name, and sends back unchanged, as it was.
func restore(args map[string]any, old *day, name string) {
	kept := map[string]string{withoutName(old.Name, name): old.Name, withoutName(old.Note, name): old.Note}
	for _, raw := range old.Items {
		var i struct {
			Note string `json:"note"`
		}
		if json.Unmarshal(raw, &i) == nil {
			kept[withoutName(i.Note, name)] = i.Note
		}
	}
	back := func(m map[string]any, key string) {
		if s, ok := m[key].(string); ok {
			if was, ok := kept[s]; ok {
				m[key] = was
			}
		}
	}
	back(args, "name")
	back(args, "note")
	items, _ := args["items"].([]any)
	fresh := make([]any, len(items))
	for i, raw := range items {
		fresh[i] = raw
		if item, ok := raw.(map[string]any); ok {
			item = maps.Clone(item)
			back(item, "note")
			fresh[i] = item
		}
	}
	if items != nil {
		args["items"] = fresh
	}
}

func same(a, b *day) bool {
	if a.Name != b.Name || a.Note != b.Note || len(a.Items) != len(b.Items) {
		return false
	}
	for i := range a.Items {
		if !bytes.Equal(a.Items[i], b.Items[i]) {
			return false
		}
	}
	return true
}
