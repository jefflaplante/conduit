package entities

import (
	"fmt"
	"sort"
	"strings"
)

// maxPromptNameRunes clips a name inside a confirmation prompt.
const maxPromptNameRunes = 40

var verbs = map[string]string{
	ActionTurnOn: "Turn on", ActionTurnOff: "Turn off", ActionSet: "Change",
	ActionOpen: "Open", ActionClose: "Close", ActionStop: "Stop",
	ActionLock: "Lock", ActionUnlock: "Unlock", ActionArm: "Arm", ActionDisarm: "Disarm",
}

// genericMessages are the only error texts a client is sent for a tap.
var genericMessages = map[string]string{
	CodeNotShown:        "This control is not shown on this device.",
	CodeDenied:          "Not allowed.",
	CodeRateLimited:     "Too many requests; try again shortly.",
	CodeUnavailable:     "The device is unavailable.",
	CodeNotControllable: "This cannot be controlled.",
	CodeInvalid:         "Invalid command.",
	CodeFailed:          "The command failed.",
}

func genericMessage(code string) string {
	if m, ok := genericMessages[code]; ok {
		return m
	}
	return genericMessages[CodeFailed]
}

// nameQuoteReplacer keeps a quoted name from closing its quote, adding a
// question of its own or showing a fake "(id)".
var nameQuoteReplacer = strings.NewReplacer("“", "'", "”", "'", `"`, "'", "?", " ", "!", " ", "(", " ", ")", " ")

// target names an entity for a prompt or an approval description: the
// registry name in quotes followed by the id, or the id alone when there is
// no name. The name comes from the broker, so it is cleaned (no control,
// format or line-break characters, one space between words), stripped of
// quote marks, parentheses, ? and !, and clipped.
func target(e Entity) string {
	n := cleanText(nameQuoteReplacer.Replace(cleanText(e.Name, maxNameRunes)), maxPromptNameRunes)
	if n == "" {
		return e.ID
	}
	return "“" + n + "” (" + e.ID + ")"
}

// promptFor is built only from the registry's name and id and a fixed
// verb, so a scene label can never put words in a confirmation.
func promptFor(e Entity, action string) string {
	if action == ActionDisarm {
		return "Enter the code to disarm " + target(e)
	}
	return verbs[action] + " " + target(e) + "?"
}

// Prepared is a command checked against the registry at one moment,
// frozen for an approval: the explicit command (toggle resolved, an empty
// value dropped), the device it was checked against, and the description
// shown to the human.
type Prepared struct {
	// Command is what executes once approved; pass it to Do unchanged.
	Command Command
	// Entity is the registry's view when the command was prepared.
	Entity Entity
	// Identity is Entity.Identity; pass it as Request.Identity so the
	// command cannot reach another device that took over the id.
	Identity string
	// Text is the one-line description, written only from the registry's
	// name and id, a fixed verb and the validated value (see Describe).
	Text string
	Tier Tier
}

// Prepare validates cmd against the current registry the way Do will
// (known, controllable, action and value valid for the entity) and
// returns it frozen with its description. It does not execute,
// rate-limit or audit, and does not look at availability (Do checks that
// when it runs). toggle is resolved now from the entity's state, so what
// is approved is the explicit action the description names. disarm is
// refused (denied): the agent cannot disarm.
func (c *Commander) Prepare(cmd Command) (Prepared, error) {
	if !ValidID(cmd.Entity) {
		return Prepared{}, errf(CodeInvalid, "invalid entity id")
	}
	e, ok := c.reg.Get(cmd.Entity)
	if !ok {
		return Prepared{}, errf(CodeUnavailable, "%s is not known", cmd.Entity)
	}
	p := Prepared{Entity: e, Identity: e.Identity, Tier: e.Tier}
	if !e.Controllable {
		return p, errf(CodeNotControllable, "%s cannot be controlled", e.ID)
	}
	if len(cmd.Value) == 0 {
		cmd.Value = nil
	}
	cmd, err := resolveToggle(e, cmd)
	if err == nil {
		err = validateCommand(e, cmd)
	}
	if err != nil {
		return p, err
	}
	if cmd.Action == ActionDisarm {
		return p, errf(CodeDenied, "disarm is only possible from a device, with the code")
	}
	p.Command = cmd
	p.Text = describe(e, cmd)
	return p, nil
}

// Describe validates cmd against the current registry and returns a
// one-line description for the agent's approval prompt, with the entity's
// tier, e.g. `Turn on “Kitchen ceiling” (light.kitchen_ceiling),
// brightness 40`. It is Prepare's text; see Prepare for what it checks.
func (c *Commander) Describe(cmd Command) (string, Tier, error) {
	p, err := c.Prepare(cmd)
	return p.Text, p.Tier, err
}

// describe writes the verb, the target and the validated value in key
// order.
func describe(e Entity, cmd Command) string {
	s := verbs[cmd.Action] + " " + target(e)
	if len(cmd.Value) > 0 {
		keys := make([]string, 0, len(cmd.Value))
		for k := range cmd.Value {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			v := cmd.Value[k] // validated: a number or an enum word
			if f, ok := toFloat(v); ok {
				v = shortNumber(f)
			}
			parts[i] = fmt.Sprintf("%s %v", k, v)
		}
		s += ", " + strings.Join(parts, ", ")
	}
	return s
}
