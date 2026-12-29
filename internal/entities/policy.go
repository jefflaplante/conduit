package entities

import "fmt"

// Tier says how much ceremony a command needs.
//
//   - direct: a tap executes at once.
//   - confirm: every command needs a gateway-issued confirmation.
//   - locked: like confirm, and the entity is controllable only when its id
//     is on the allow list.
type Tier string

// Tiers, weakest first.
const (
	TierDirect  Tier = "direct"
	TierConfirm Tier = "confirm"
	TierLocked  Tier = "locked"
)

func (t Tier) rank() int {
	switch t {
	case TierDirect:
		return 0
	case TierConfirm:
		return 1
	case TierLocked:
		return 2
	}
	return -1
}

// ControlConfig is the "control" section of the gateway config. Every field
// is optional; an absent field takes the default shown in DefaultTiers and
// DefaultRate.
type ControlConfig struct {
	Tiers    *TierLists                `json:"tiers,omitempty"`
	Entities map[string]EntityOverride `json:"entities,omitempty"`
	Allow    []string                  `json:"allow,omitempty"`
	Rate     RateConfig                `json:"rate,omitempty"`
}

// TierLists assigns domains to tiers. A nil list keeps that tier's default
// domains; a present list (even empty) replaces them.
type TierLists struct {
	Direct  []string `json:"direct,omitempty"`
	Confirm []string `json:"confirm,omitempty"`
	Locked  []string `json:"locked,omitempty"`
}

// EntityOverride changes one entity's tier.
type EntityOverride struct {
	Tier Tier `json:"tier"`
}

// RateConfig bounds commands. Zero means the default; negative is an error.
type RateConfig struct {
	PerEntityBurst     int `json:"per_entity_burst,omitempty"`
	PerEntityPerMinute int `json:"per_entity_per_minute,omitempty"`
	GlobalBurst        int `json:"global_burst,omitempty"`
	GlobalPerMinute    int `json:"global_per_minute,omitempty"`
}

// DefaultTiers is used for any list absent from the config.
var DefaultTiers = TierLists{
	Direct:  []string{DomainLight, DomainSwitch, DomainFan, DomainMediaPlayer},
	Confirm: []string{DomainCover, DomainClimate, DomainValve},
	Locked:  []string{DomainLock, DomainAlarm, DomainButton},
}

// DefaultRate is used for any rate field left at zero.
var DefaultRate = RateConfig{PerEntityBurst: 5, PerEntityPerMinute: 60, GlobalBurst: 20, GlobalPerMinute: 300}

// alwaysLocked are the domains no configuration can weaken. This is a code
// rule, not a default.
var alwaysLocked = map[string]bool{DomainLock: true, DomainAlarm: true, DomainButton: true}

// AlwaysLocked reports whether every command to domain is that of a lock:
// a lock, an alarm panel, the unlock button of a door.
func AlwaysLocked(domain string) bool { return alwaysLocked[domain] }

// confirmByDefault are the domains that are confirm when no tier list
// names them, whether or not their source can command them: what a scene,
// script or automation does is opaque to the gateway (it may move a lock or a door).
// They are deliberately not in DefaultTiers, so a config that replaces
// the confirm list without naming them leaves them confirm (not the
// settable fallback, and never direct), and an owner can name them under
// direct or locked without restating the default confirm list.
var confirmByDefault = map[string]bool{DomainScene: true, DomainScript: true, DomainAutomation: true}

// NeverGrantable reports whether entities of domain may never be granted
// to a household member (multi-user design 6.4): locks, doors and alarm panels
// (always locked) and scenes, scripts and automations (what they do is opaque to the
// gateway). It is a code rule: the members registry refuses such a grant
// when it is written and when it is loaded, and the gateway checks it
// again on every decision.
func NeverGrantable(domain string) bool {
	return alwaysLocked[domain] || confirmByDefault[domain]
}

// readOnlyDomains never accept commands, whatever a source claims.
var readOnlyDomains = map[string]bool{DomainSensor: true, DomainBinarySensor: true}

// Policy is a validated ControlConfig. It is immutable; replace it with
// Registry.SetPolicy.
type Policy struct {
	domain map[string]Tier
	entity map[string]Tier
	allow  map[string]bool
	rate   RateConfig
}

// NewPolicy validates cfg. The rules it enforces:
//
//   - A domain may appear in at most one tier list.
//   - lock, alarm_control_panel and button (a door) may only be listed as locked; listing
//     them under direct or confirm is an error. Omitting them changes
//     nothing: they are locked regardless.
//   - sensor and binary_sensor may not be listed: they are never
//     controllable, so a tier would mean nothing.
//   - A per-entity override needs a valid id and a valid tier. For those
//     entities the only allowed override is locked (it
//     can never be weakened). For sensor and binary_sensor no override is
//     allowed. For every other domain any tier is allowed, weaker or
//     stricter than the domain's.
//   - Allow-list ids must be valid ids. Being on the list only matters for
//     locked-tier entities.
//   - Rate fields must not be negative.
func NewPolicy(cfg ControlConfig) (*Policy, error) {
	p := &Policy{domain: map[string]Tier{}, entity: map[string]Tier{}, allow: map[string]bool{}}
	lists := DefaultTiers
	if cfg.Tiers != nil {
		if cfg.Tiers.Direct != nil {
			lists.Direct = cfg.Tiers.Direct
		}
		if cfg.Tiers.Confirm != nil {
			lists.Confirm = cfg.Tiers.Confirm
		}
		if cfg.Tiers.Locked != nil {
			lists.Locked = cfg.Tiers.Locked
		}
	}
	for _, l := range []struct {
		tier    Tier
		domains []string
	}{{TierDirect, lists.Direct}, {TierConfirm, lists.Confirm}, {TierLocked, lists.Locked}} {
		for _, d := range l.domains {
			if !validDomain(d) {
				return nil, fmt.Errorf("control.tiers.%s: %q is not a valid domain", l.tier, d)
			}
			if prev, dup := p.domain[d]; dup {
				return nil, fmt.Errorf("control.tiers: domain %q is listed under both %s and %s", d, prev, l.tier)
			}
			if alwaysLocked[d] && l.tier != TierLocked {
				return nil, fmt.Errorf("control.tiers.%s: domain %q is always locked", l.tier, d)
			}
			if readOnlyDomains[d] {
				return nil, fmt.Errorf("control.tiers.%s: domain %q is read-only and takes no tier", l.tier, d)
			}
			p.domain[d] = l.tier
		}
	}
	for d := range alwaysLocked {
		p.domain[d] = TierLocked
	}
	for id, o := range cfg.Entities {
		if !ValidID(id) {
			return nil, fmt.Errorf("control.entities: %q is not a valid entity id", id)
		}
		if o.Tier.rank() < 0 {
			return nil, fmt.Errorf("control.entities.%s: tier %q is not direct, confirm or locked", id, o.Tier)
		}
		d := DomainOf(id)
		if alwaysLocked[d] && o.Tier != TierLocked {
			return nil, fmt.Errorf("control.entities.%s: domain %q is always locked", id, d)
		}
		if readOnlyDomains[d] {
			return nil, fmt.Errorf("control.entities.%s: domain %q is read-only and takes no tier", id, d)
		}
		p.entity[id] = o.Tier
	}
	for _, id := range cfg.Allow {
		if !ValidID(id) {
			return nil, fmt.Errorf("control.allow: %q is not a valid entity id", id)
		}
		p.allow[id] = true
	}
	r := cfg.Rate
	if r.PerEntityBurst < 0 || r.PerEntityPerMinute < 0 || r.GlobalBurst < 0 || r.GlobalPerMinute < 0 {
		return nil, fmt.Errorf("control.rate: values must not be negative")
	}
	if r.PerEntityBurst == 0 {
		r.PerEntityBurst = DefaultRate.PerEntityBurst
	}
	if r.PerEntityPerMinute == 0 {
		r.PerEntityPerMinute = DefaultRate.PerEntityPerMinute
	}
	if r.GlobalBurst == 0 {
		r.GlobalBurst = DefaultRate.GlobalBurst
	}
	if r.GlobalPerMinute == 0 {
		r.GlobalPerMinute = DefaultRate.GlobalPerMinute
	}
	p.rate = r
	return p, nil
}

// DefaultPolicy is the policy of an empty ControlConfig.
func DefaultPolicy() *Policy {
	p, err := NewPolicy(ControlConfig{})
	if err != nil {
		panic("entities: default policy invalid: " + err.Error()) // a bug in the defaults above
	}
	return p
}

func validDomain(d string) bool {
	if d == "" || len(d) > 40 {
		return false
	}
	for i := 0; i < len(d); i++ {
		if c := d[i]; !(c >= 'a' && c <= 'z' || c == '_') {
			return false
		}
	}
	return true
}

// TierOf returns the tier of an entity. settable says whether its source
// has a command path; it only matters for domains the policy does not list,
// which are confirm when settable and direct (inert) otherwise, except
// scene, script and automation, which are confirm either way
// (confirmByDefault).
func (p *Policy) TierOf(id string, settable bool) Tier {
	d := DomainOf(id)
	if alwaysLocked[d] {
		return TierLocked
	}
	if readOnlyDomains[d] {
		return TierDirect
	}
	if t, ok := p.entity[id]; ok {
		return t
	}
	if t, ok := p.domain[d]; ok {
		return t
	}
	if settable || confirmByDefault[d] {
		return TierConfirm
	}
	return TierDirect
}

// Controllable applies the policy to a source's claim that it can command
// the entity: sensors never are, and locked-tier entities only when allowed.
func (p *Policy) Controllable(id string, sourceSays bool) bool {
	if !sourceSays || readOnlyDomains[DomainOf(id)] {
		return false
	}
	if p.TierOf(id, true) == TierLocked && !p.allow[id] {
		return false
	}
	return true
}

// Rate returns the effective rate limits.
func (p *Policy) Rate() RateConfig { return p.rate }
