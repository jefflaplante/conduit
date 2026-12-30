package ai

// IsLocalServer reports whether baseURL names a server on this machine, the
// local network or a tailnet: one that may be oMLX, whose live request
// figures `conduit top` asks for.
func IsLocalServer(baseURL string) bool {
	return baseURL != "" && thinkingStyle("", baseURL) == thinkingStyleOMLX
}

// ContextWindowFor returns the prompt window of a provider's model ("" =
// the provider's default model).
func (r *Router) ContextWindowFor(provider, model string) int {
	if r == nil {
		return 0
	}
	return r.contextWindowForRoute(providerRoute{name: provider, model: model})
}
