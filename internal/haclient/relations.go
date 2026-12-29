package haclient

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"conduit/internal/entities/ha"
)

// What starts each automation and what it acts on. HA tells it only in the
// automation's configuration (automation/config), which may need an
// administrator's token. It is asked for beside the event loop, so a slow
// answer never holds up a state, and read into ids at once
// (ha.ParseAutomation): the configuration is not kept or logged.

// automationReloaded is fired when automations were edited. Not every
// token may subscribe to it; the registry events are enough without.
const automationReloaded = "automation_reloaded"

// RelationSink is a Sink that wants the automations' relations.
type RelationSink interface {
	Automations() []string
	SetRelations(refs map[string]ha.AutomationRefs)
}

// wantRelations asks for a round of relations.
func (s *session) wantRelations() {
	if s.relate == nil {
		return
	}
	select {
	case s.relate <- struct{}{}:
	default:
	}
}

// relations runs rounds until ctx is done or HA refuses.
func (s *session) relations(ctx context.Context, sink RelationSink) {
	subscribed := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.relate:
		}
		ids := sink.Automations()
		if len(ids) == 0 {
			continue
		}
		if !subscribed {
			subscribed = true
			_ = s.command(ctx, "subscribe_events", map[string]any{"event_type": automationReloaded}, nil)
		}
		refs, refused, err := s.automationRefs(ctx, ids)
		switch {
		case ctx.Err() != nil || errors.Is(err, errSessionClosed):
			return
		case refused != "":
			if s.c.relationsRefused.CompareAndSwap(false, true) {
				s.c.log.Info("home assistant: automations are shown without what starts them and what they act on: "+
					"the token may not read their configuration (an administrator's can)", "code", refused)
			}
			sink.SetRelations(nil)
			return
		case err != nil:
			s.c.log.Warn("home assistant: automations' relations not read", "error", err.Error())
		default:
			s.c.relationsRefused.Store(false)
			sink.SetRelations(refs)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.c.t.relationsGap):
		}
	}
}

// automationRefs reads the configuration of each automation. refused is
// HA's code when it does not tell this token at all; an automation it
// cannot find is left out.
func (s *session) automationRefs(ctx context.Context, ids []string) (refs map[string]ha.AutomationRefs, refused string, err error) {
	refs = make(map[string]ha.AutomationRefs, len(ids))
	for _, id := range ids {
		var res struct {
			Config json.RawMessage `json:"config"`
		}
		one, cancel := context.WithTimeout(ctx, s.c.t.requestTimeout)
		r, err := s.request(one, map[string]any{"type": "automation/config", "entity_id": id}, valueOf(&res))
		cancel()
		switch {
		case err != nil:
			return nil, "", err
		case !r.success && r.err != nil && (r.err.Code == "unauthorized" || r.err.Code == "unknown_command"):
			return nil, r.err.Code, nil
		case !r.success || r.decErr != nil:
			continue
		}
		refs[id] = ha.ParseAutomation(res.Config)
	}
	return refs, "", nil
}
