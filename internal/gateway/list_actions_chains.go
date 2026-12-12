package gateway

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"conduit/internal/chain"
	"conduit/internal/surface"
	"conduit/internal/tapchain"
)

// Which chains a tap on a list row may run (internal/tapchain): one gate,
// asked when a tile that names a chain is written, when a swipe arrives
// and again when its chain is about to run. A name is never enough: the
// owner approved a chain's content, and the file must still have it.

// tapChainGate is the gateway's surface.TapChainGate.
type tapChainGate struct{ g *Gateway }

func (g *Gateway) itemDB() *sql.DB {
	if g.itemActions.q == nil || g.itemActions.q.db == nil {
		return nil
	}
	return g.itemActions.q.db()
}

// validateTapChain is the part of loading a chain that needs the tool
// registry: every step names a tool this gateway has, and the chain's own
// structure holds (dependencies, variables).
func (g *Gateway) validateTapChain(c *chain.Chain) error {
	reg := g.itemToolRegistry()
	if reg == nil {
		return errors.New("no tool registry")
	}
	if errs := chain.ValidateChain(c, &tapChainExec{reg: reg}); len(errs) > 0 {
		return errs[0]
	}
	return nil
}

// checkTapChain is the gate.
func (g *Gateway) checkTapChain(name string) tapchain.Verdict {
	return tapchain.Check(g.itemDB(), g.itemChainsDir(), name, g.validateTapChain)
}

func (t tapChainGate) CheckTapChain(name string) surface.TapChainVerdict {
	v := t.g.checkTapChain(name)
	out := surface.TapChainVerdict{Reason: v.Reason, NeedsApproval: v.NeedsApproval, SHA256: v.SHA256}
	if v.Chain != nil {
		out.Description = v.Chain.Description
		for _, s := range tapchain.Steps(v.Chain) {
			out.Steps = append(out.Steps, s.Line())
		}
	}
	return out
}

// ApproveTapChain records an approval given by answering a prompt. The
// file is read again: what is stored is what the owner was shown.
func (t tapChainGate) ApproveTapChain(name, sum string) error {
	v := t.g.checkTapChain(name)
	if v.Chain == nil {
		return fmt.Errorf("chain %q: %s", name, v.Reason)
	}
	if v.SHA256 != sum {
		return fmt.Errorf("chain %q changed since the owner was asked", name)
	}
	if err := tapchain.Approve(t.g.itemDB(), name, sum, tapchain.HowPrompt, time.Now()); err != nil {
		return err
	}
	t.g.logger.Info("list row actions: a chain was approved for taps", "component", "surface",
		"event", "tap_chain.approved", "chain", name, "sha256", sum, "how", tapchain.HowPrompt)
	return nil
}

// warnTapChainsKey says once, at start, that the old allowlist no longer
// decides anything.
func (g *Gateway) warnTapChainsKey() {
	cfg := g.currentConfig()
	if cfg == nil || len(cfg.Surface.List.TapChains) == 0 {
		return
	}
	g.logger.Warn("surface.list.tap_chains is no longer used: a tap runs a chain only after the owner approved its content (`conduit chain approve <name>`, or the prompt a home tile put raises); the key can be removed",
		"component", "surface", "chains", cfg.Surface.List.TapChains)
}
