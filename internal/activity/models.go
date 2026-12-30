package activity

import (
	"sort"
	"time"
)

// ModelStats sums one route's calls of the last hour.
type ModelStats struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	// Active counts running calls that hold a slot, Waiting those that
	// wait for one.
	Active  int `json:"active"`
	Waiting int `json:"waiting"`

	Calls        int     `json:"calls"`
	Errors       int     `json:"errors"`
	PromptTokens int     `json:"prompt_tokens"`
	CachedTokens int     `json:"cached_tokens"`
	OutputTokens int     `json:"output_tokens"`
	CostUSD      float64 `json:"cost_usd"`
	// Speeds are 0 when unknown. LiveTokensPerSecond sums the running
	// calls; TokensPerSecond is what one reply got over the hour.
	LiveTokensPerSecond   float64   `json:"live_tokens_per_second"`
	TokensPerSecond       float64   `json:"tokens_per_second"`
	PromptTokensPerSecond float64   `json:"prompt_tokens_per_second"`
	FirstTokenP50         float64   `json:"first_token_p50_seconds"`
	FirstTokenP95         float64   `json:"first_token_p95_seconds"`
	LastUsed              time.Time `json:"last_used,omitzero"`
}

// Models returns the routes used in the last hour or right now, the
// busiest first.
func Models(live []CallView, recent []FinishedCall) []ModelStats {
	type agg struct {
		ModelStats
		genTok, genSec, prTok, prSec float64
		first                        []float64
	}
	byKey := map[string]*agg{}
	get := func(provider, model string) *agg {
		k := provider + "\x00" + model
		a := byKey[k]
		if a == nil {
			a = &agg{ModelStats: ModelStats{Provider: provider, Model: model}}
			byKey[k] = a
		}
		return a
	}
	for _, c := range live {
		a := get(c.Provider, c.Model)
		if c.Stage == StageWaiting {
			a.Waiting++
		} else {
			a.Active++
		}
		a.LiveTokensPerSecond += c.TokensPerSecond
	}
	for _, f := range recent {
		a := get(f.Provider, f.Model)
		a.Calls++
		if f.Failed {
			a.Errors++
		}
		a.PromptTokens += f.PromptTokens
		a.CachedTokens += f.CachedTokens
		a.OutputTokens += f.OutputTokens
		a.CostUSD += f.CostUSD
		a.genTok += f.genTokens
		a.genSec += f.genSeconds
		if f.PromptTokensPerSecond > 0 && f.PromptTokens > 0 {
			a.prTok += float64(f.PromptTokens)
			a.prSec += float64(f.PromptTokens) / f.PromptTokensPerSecond
		}
		if f.FirstTokenSeconds > 0 {
			a.first = append(a.first, f.FirstTokenSeconds)
		}
		if f.EndedAt.After(a.LastUsed) {
			a.LastUsed = f.EndedAt
		}
	}
	out := make([]ModelStats, 0, len(byKey))
	for _, a := range byKey {
		if a.genSec > 0 {
			a.TokensPerSecond = a.genTok / a.genSec
		}
		if a.prSec > 0 {
			a.PromptTokensPerSecond = a.prTok / a.prSec
		}
		sort.Float64s(a.first)
		a.FirstTokenP50, a.FirstTokenP95 = quantile(a.first, 0.5), quantile(a.first, 0.95)
		out = append(out, a.ModelStats)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if x, y := a.Active+a.Waiting, b.Active+b.Waiting; x != y {
			return x > y
		}
		if a.OutputTokens != b.OutputTokens {
			return a.OutputTokens > b.OutputTokens
		}
		return a.Provider+"/"+a.Model < b.Provider+"/"+b.Model
	})
	return out
}

// quantile picks from a sorted list by nearest rank; 0 for an empty one.
func quantile(sorted []float64, q float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	i := int(q*float64(len(sorted)) + 0.999999)
	return sorted[min(max(i-1, 0), len(sorted)-1)]
}
