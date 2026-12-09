package tools

import (
	"context"
	"testing"

	"conduit/internal/config"
	"conduit/internal/entities"
	"conduit/internal/tools/types"
)

// offHome is a HomeService that has nothing; registration only needs one.
type offHome struct{}

func (offHome) HomeEnabled() bool                          { return false }
func (offHome) HomeStatus() types.HomeStatus               { return types.HomeStatus{} }
func (offHome) HomeList(entities.Filter) []entities.Entity { return nil }
func (offHome) HomeGet(string) (entities.Entity, bool)     { return entities.Entity{}, false }
func (offHome) HomePrepare(entities.Command) (types.HomePrepared, error) {
	return types.HomePrepared{}, &entities.Error{Code: entities.CodeUnavailable, Msg: "off"}
}
func (offHome) HomeExecute(context.Context, entities.Prepared, types.HomeCaller) entities.Result {
	return entities.Result{Code: entities.CodeUnavailable}
}
func (offHome) HomeAudit(string, string, entities.Tier, string, string, types.HomeCaller) {}

// The Home tool exists only with a HomeService (home.enabled), and the
// model can call it only when it is also in enabled_tools.
func TestRegistry_HomeToolRegistrationAndEnablement(t *testing.T) {
	r := NewRegistry(config.ToolsConfig{EnabledTools: []string{"Home"}})
	r.SetServices(&types.ToolServices{})
	if r.HasTool("Home") || r.IsToolEnabled("Home") {
		t.Fatal("Home registered without home devices")
	}
	r = NewRegistry(config.ToolsConfig{EnabledTools: []string{"Home"}})
	r.SetServices(&types.ToolServices{Home: offHome{}})
	if !r.HasTool("Home") || !r.IsToolEnabled("Home") {
		t.Fatal("Home not registered and enabled")
	}
	r = NewRegistry(config.ToolsConfig{})
	r.SetServices(&types.ToolServices{Home: offHome{}})
	if !r.HasTool("Home") || r.IsToolEnabled("Home") {
		t.Fatal("Home enabled without being listed")
	}
}
