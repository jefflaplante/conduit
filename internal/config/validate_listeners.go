package config

import (
	"fmt"
	"net"
	"strconv"
	"strings"
)

// DefaultSSHListenAddr is the SSH/TUI server's address when ssh.listen_addr
// is unset. internal/ssh applies the same default; it is repeated here so
// the port collision check sees the address the server will bind.
const DefaultSSHListenAddr = ":2222"

// startupListener is one TCP socket the gateway binds on the host when it
// starts. The tailnet listener is not one: it lives on the embedded
// Tailscale node's own network stack and binds no host port.
type startupListener struct {
	setting string // config key that sets the port, named in errors
	what    string // what listens there
	host    string // bind host; "" means every interface
	port    int
}

// startupListeners lists the listeners that the loaded config enables.
// Disabled listeners are left out: they bind nothing.
func (c *Config) startupListeners() []startupListener {
	var ls []startupListener

	// Plain HTTP/WebSocket listener (always on).
	host := ""
	if strings.HasPrefix(c.HTTPListenAddr(), "127.0.0.1:") {
		host = "127.0.0.1"
	}
	ls = append(ls, startupListener{setting: "port", what: "HTTP/WebSocket listener", host: host, port: c.Port})

	// HTTPS listener: every interface (gateway/tls_listener.go binds ":port").
	if c.TLS.Enabled {
		ls = append(ls, startupListener{setting: "tls.port", what: "HTTPS listener", host: "", port: c.TLS.ListenPort()})
	}

	// MCP server for the claude-code provider: loopback only. The gateway
	// starts it for the first claude-code provider only
	// (gateway.setupMCPForClaudeCode), so only that one is checked.
	for _, p := range c.AI.Providers {
		if p.Type != "claude-code" {
			continue
		}
		ls = append(ls, startupListener{
			setting: fmt.Sprintf("ai.providers[%q].claude_code.mcp_port", p.Name),
			what:    "MCP server",
			host:    "127.0.0.1",
			port:    p.ClaudeCodeOrDefault().MCPPort,
		})
		break
	}

	// SSH/TUI server. An address that does not parse is left to the SSH
	// server, which reports it when it tries to listen.
	if c.SSH.Enabled {
		addr := c.SSH.ListenAddr
		if addr == "" {
			addr = DefaultSSHListenAddr
		}
		if h, p, err := net.SplitHostPort(addr); err == nil {
			if port, err := strconv.Atoi(p); err == nil {
				ls = append(ls, startupListener{setting: "ssh.listen_addr", what: "SSH/TUI server", host: h, port: port})
			}
		}
	}
	return ls
}

// validateListenerPorts refuses a config in which two enabled listeners
// would bind the same port on overlapping addresses. The second bind would
// fail at startup: for the HTTP and HTTPS listeners that stops the gateway,
// while the MCP and SSH servers only log the failure and the gateway runs
// without them (the MCP server's .mcp.json then points Claude Code at
// whichever listener holds the port).
func validateListenerPorts(me *multiError, ls []startupListener) {
	for i := range ls {
		for j := i + 1; j < len(ls); j++ {
			a, b := ls[i], ls[j]
			// Port 0 asks the kernel for a free port: it never collides.
			if a.port <= 0 || a.port != b.port || !hostsOverlap(a.host, b.host) {
				continue
			}
			me.add("port %d is used by both %s (%s, %s) and %s (%s, %s): only one of them can bind it; set one of them to another port",
				a.port, a.setting, a.what, describeHost(a.host), b.setting, b.what, describeHost(b.host))
		}
	}
}

func describeHost(h string) string {
	if isWildcardHost(h) {
		return "all interfaces"
	}
	return h
}

// isWildcardHost reports a bind host that covers every interface.
func isWildcardHost(h string) bool {
	switch strings.Trim(h, "[]") {
	case "", "0.0.0.0", "::":
		return true
	}
	return false
}

// hostsOverlap reports whether two bind hosts can conflict on one port.
// A wildcard ("" or "::", which Go binds dual-stack) overlaps everything;
// "0.0.0.0" overlaps every IPv4 address and host name; "localhost"
// overlaps every loopback address; two IP addresses overlap when equal.
// A host name other than localhost is not resolved (validation does no
// DNS), so it only overlaps the same name and the wildcards.
func hostsOverlap(a, b string) bool {
	a = strings.ToLower(strings.Trim(a, "[]"))
	b = strings.ToLower(strings.Trim(b, "[]"))
	if a == "" || a == "::" || b == "" || b == "::" {
		return true
	}
	ipA, ipB := net.ParseIP(a), net.ParseIP(b)
	if a == "0.0.0.0" || b == "0.0.0.0" {
		other := ipB
		if b == "0.0.0.0" {
			other = ipA
		}
		return other == nil || other.To4() != nil
	}
	if a == "localhost" || b == "localhost" {
		other, otherIP := b, ipB
		if b == "localhost" {
			other, otherIP = a, ipA
		}
		return other == "localhost" || (otherIP != nil && otherIP.IsLoopback())
	}
	if ipA != nil && ipB != nil {
		return ipA.Equal(ipB)
	}
	return a == b
}
