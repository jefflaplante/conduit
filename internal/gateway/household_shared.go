package gateway

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"conduit/internal/approval"

	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/shared"
	"conduit/internal/tools/types"
)

// sharedView is types.SharedService for one principal: the household
// space through internal/shared, which filters every read by audience in
// SQL, with names rendered for that principal.
type sharedView struct {
	h *household
	p principal.Principal
}

var _ types.SharedService = (*sharedView)(nil)

// read returns the caller and the store for a read; a nil store means
// nothing was ever written.
func (v *sharedView) read() (householdCaller, *shared.Store, error) {
	c, err := v.h.caller(v.p)
	if err != nil {
		return c, nil, err
	}
	s, err := v.h.openStore(false)
	return c, s, err
}

func (v *sharedView) write() (householdCaller, *shared.Store, error) {
	c, err := v.h.caller(v.p)
	if err != nil {
		return c, nil, err
	}
	s, err := v.h.openStore(true)
	return c, s, err
}

func (v *sharedView) People(context.Context) ([]types.SharedPerson, error) {
	c, err := v.h.caller(v.p)
	if err != nil {
		return nil, err
	}
	return c.people(v.h.now()), nil
}

func (v *sharedView) views(c householdCaller, items []shared.Item) []types.SharedItemView {
	out := make([]types.SharedItemView, 0, len(items))
	for _, it := range items {
		out = append(out, c.view(it, ""))
	}
	return out
}

func (v *sharedView) List(ctx context.Context, kind string, limit int) ([]types.SharedItemView, error) {
	c, s, err := v.read()
	if err != nil || s == nil {
		return nil, v.h.safeErr(v.p, "shared.list", err)
	}
	items, err := s.List(ctx, v.p, kind, limit)
	if err != nil {
		return nil, v.h.safeErr(v.p, "shared.list", err)
	}
	return v.views(c, items), nil
}

func (v *sharedView) Get(ctx context.Context, id string) (types.SharedItemView, error) {
	c, s, err := v.read()
	if err == nil && s == nil {
		err = shared.ErrNotFound
	}
	if err != nil {
		return types.SharedItemView{}, v.h.safeErr(v.p, "shared.get", err)
	}
	it, err := s.Get(ctx, v.p, id)
	if err != nil {
		return types.SharedItemView{}, v.h.safeErr(v.p, "shared.get", err)
	}
	return c.view(it, ""), nil
}

func (v *sharedView) Search(ctx context.Context, query string, limit int) ([]types.SharedItemView, error) {
	c, s, err := v.read()
	if err != nil || s == nil {
		return nil, v.h.safeErr(v.p, "shared.search", err)
	}
	items, err := s.Search(ctx, v.p, query, limit)
	if err != nil {
		return nil, v.h.safeErr(v.p, "shared.search", err)
	}
	return v.views(c, items), nil
}

func (v *sharedView) Create(ctx context.Context, in shared.NewItem) (types.SharedItemView, error) {
	if !humanPresent(ctx) {
		return types.SharedItemView{}, errNotLive
	}
	c, err := v.h.caller(v.p)
	if err != nil {
		return types.SharedItemView{}, err
	}
	if err := c.checkAudience(in.Audience, v.h.now()); err != nil {
		return types.SharedItemView{}, err
	}
	_, s, err := v.write()
	if err != nil {
		return types.SharedItemView{}, v.h.safeErr(v.p, "shared.create", err)
	}
	it, err := s.Create(ctx, v.p, in, c.caps(), v.h.now())
	if err != nil {
		return types.SharedItemView{}, v.h.safeErr(v.p, "shared.create", err)
	}
	v.h.recordWrite(ctx, v.p, "shared.create", it.ID, len(it.Title)+len(it.Body), it.Author, it.Audience, "created")
	return c.view(it, ""), nil
}

func (v *sharedView) Update(ctx context.Context, id string, u shared.Update) (types.SharedItemView, error) {
	if !humanPresent(ctx) {
		return types.SharedItemView{}, errNotLive
	}
	c, s, err := v.read()
	if err == nil && s == nil {
		err = shared.ErrNotFound
	}
	if err != nil {
		return types.SharedItemView{}, v.h.safeErr(v.p, "shared.update", err)
	}
	if u.Audience != nil {
		if err := c.checkAudience(*u.Audience, v.h.now()); err != nil {
			return types.SharedItemView{}, err
		}
	}
	// The audience before the change hears about it too (someone taken
	// off an item must learn to drop it).
	before, err := s.Get(ctx, v.p, id)
	if err != nil {
		return types.SharedItemView{}, v.h.safeErr(v.p, "shared.update", err)
	}
	it, err := s.Update(ctx, v.p, id, u, c.caps(), v.h.now())
	if err != nil {
		return types.SharedItemView{}, v.h.safeErr(v.p, "shared.update", err)
	}
	if it.Kind == shared.KindListItem {
		list, err := s.Get(ctx, v.p, it.ListID)
		if err != nil {
			return types.SharedItemView{}, v.h.safeErr(v.p, "shared.update", err)
		}
		v.h.recordWrite(ctx, v.p, "shared.update", it.ID, len(it.Title), list.Author, list.Audience, "updated")
		return c.view(list, ""), nil
	}
	v.h.recordWrite(ctx, v.p, "shared.update", it.ID, len(it.Title)+len(it.Body), before.Author,
		append(append([]string(nil), before.Audience...), it.Audience...), "updated")
	return c.view(it, ""), nil
}

func (v *sharedView) AppendItem(ctx context.Context, listID, text string) (types.SharedItemView, error) {
	if !humanPresent(ctx) {
		return types.SharedItemView{}, errNotLive
	}
	c, s, err := v.read()
	if err == nil && s == nil {
		err = shared.ErrNotFound
	}
	if err != nil {
		return types.SharedItemView{}, v.h.safeErr(v.p, "shared.append_item", err)
	}
	list, err := s.AppendItem(ctx, v.p, listID, text, c.caps(), v.h.now())
	if err != nil {
		return types.SharedItemView{}, v.h.safeErr(v.p, "shared.append_item", err)
	}
	entryID := ""
	if n := len(list.Entries); n > 0 {
		entryID = list.Entries[n-1].ID
	}
	v.h.recordWrite(ctx, v.p, "shared.append_item", entryID, len(text), list.Author, list.Audience, "updated")
	return c.view(list, ""), nil
}

func (v *sharedView) CheckItem(ctx context.Context, id string, checked bool) (types.SharedItemView, error) {
	if !humanPresent(ctx) {
		return types.SharedItemView{}, errNotLive
	}
	c, s, err := v.read()
	if err == nil && s == nil {
		err = shared.ErrNotFound
	}
	if err != nil {
		return types.SharedItemView{}, v.h.safeErr(v.p, "shared.check_item", err)
	}
	list, err := s.CheckItem(ctx, v.p, id, checked, v.h.now())
	if err != nil {
		return types.SharedItemView{}, v.h.safeErr(v.p, "shared.check_item", err)
	}
	v.h.recordWrite(ctx, v.p, "shared.check_item", id, 0, list.Author, list.Audience, "updated")
	return c.view(list, ""), nil
}

func (v *sharedView) Delete(ctx context.Context, id string) error {
	if !humanPresent(ctx) {
		return errNotLive
	}
	_, s, err := v.read()
	if err == nil && s == nil {
		err = shared.ErrNotFound
	}
	if err != nil {
		return v.h.safeErr(v.p, "shared.delete", err)
	}
	d, err := s.Delete(ctx, v.p, id, v.h.now())
	if err != nil {
		return v.h.safeErr(v.p, "shared.delete", err)
	}
	notifyID, change := d.ID, "deleted"
	if d.Kind == shared.KindListItem {
		notifyID, change = d.ListID, "updated"
	}
	v.h.audit(members.Event{Event: members.EventSharedWrite, Principal: v.p.ID, Tool: "Shared", Action: "shared.delete",
		Item: d.ID, SessionKey: types.RequestSessionKey(ctx)})
	targets, all := changeTargets(d.Author, d.Audience)
	targets[v.p.ID] = true
	v.h.notify(targets, all, notifyID, change)
	return nil
}

func (v *sharedView) Published(context.Context) (string, error) {
	if !v.p.IsOwner() {
		return "", errPublishedOnly
	}
	if _, err := v.h.caller(v.p); err != nil {
		return "", err
	}
	text, err := shared.ReadPublished(v.h.dir, members.MaxPublishedBytes)
	return text, v.h.safeErr(v.p, "shared.published", err)
}

// SetPublished asks the owner, in their own live conversation, to confirm
// the exact new published notes (review H1): they go into every member's
// prompt, so the agent never writes them unattended. The prompt shows the
// whole resulting text (or that the notes are removed), says that it
// replaces the current text, and the confirmation is bound to that text
// by its fingerprint; nothing is written until the owner replies. It
// returns the confirmation code.
func (v *sharedView) SetPublished(ctx context.Context, raw string) (string, error) {
	if !v.p.IsOwner() {
		return "", errPublishedOnly
	}
	if _, err := v.h.caller(v.p); err != nil {
		return "", err
	}
	if !liveTurn(ctx) || v.h.approvals == nil {
		return "", errNotLive
	}
	text, err := shared.CleanText(raw)
	if err != nil {
		return "", err
	}
	text = strings.TrimSpace(text)
	if len(text) > members.MaxPublishedBytes {
		return "", fmt.Errorf("%w (%d bytes)", shared.ErrPublishedTooLarge, members.MaxPublishedBytes)
	}
	current, err := shared.ReadPublished(v.h.dir, members.MaxPublishedBytes)
	if err != nil {
		return "", v.h.safeErr(v.p, "shared.publish", err)
	}
	action := approval.Action{
		Kind:        "shared.publish",
		Audit:       map[string]string{"bytes": strconv.Itoa(len(text))},
		Fingerprint: approval.Fingerprint("shared.publish", map[string]string{"text": text}),
	}
	switch {
	case text == "":
		action.Title = "Remove the household notes every member sees"
		action.Fields = []approval.Field{{Name: "Effect", Value: fmt.Sprintf("the current notes (%d bytes) are deleted", len(current))}}
	case current != "":
		action.Title = "Replace the household notes every member sees"
		action.Fields = []approval.Field{
			{Name: "Effect", Value: fmt.Sprintf("the current notes (%d bytes) are replaced by the text below", len(current))},
			{Name: "New notes, exactly as members will see them", Value: text},
		}
	default:
		action.Title = "Publish household notes every member sees"
		action.Fields = []approval.Field{{Name: "Notes, exactly as members will see them", Value: text}}
	}
	exec := func(ectx context.Context, t approval.Ticket) (string, error) {
		if t.Principal != principal.OwnerID {
			return "", errPublishedOnly
		}
		if _, err := v.h.caller(principal.Owner); err != nil {
			return "", err
		}
		n, err := shared.WritePublished(v.h.dir, text, members.MaxPublishedBytes)
		if err != nil {
			return "", v.h.safeErr(v.p, "shared.publish", err)
		}
		v.h.audit(members.Event{Event: members.EventSharedWrite, Principal: principal.OwnerID, Tool: "Shared",
			Action: "shared.publish", Item: "published", Bytes: n, SessionKey: t.SessionKey})
		if n == 0 {
			return "Household notes removed.", nil
		}
		return fmt.Sprintf("Household notes saved (%d bytes).", n), nil
	}
	t, err := v.h.approvals.Request(ctx, action, exec)
	if err != nil {
		return "", errRelayConfirm
	}
	return t.Code, nil
}
