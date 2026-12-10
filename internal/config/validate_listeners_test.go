package config

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func listenerErrors(c *Config) []string {
	var me multiError
	validateListenerPorts(&me, c.startupListeners())
	return me.errs
}

func claudeCodeProvider(port int) ProviderConfig {
	p := ProviderConfig{Name: "cc", Type: "claude-code"}
	if port != 0 {
		p.ClaudeCode = &ClaudeCodeConfig{MCPPort: port}
	}
	return p
}

// Every pair of enabled listeners that share a port is refused, and the
// message names both settings and the port.
func TestListenerPortCollisionsAreRefused(t *testing.T) {
	cases := []struct {
		name  string
		setup func(c *Config)
		want  []string
	}{
		{"port and tls.port", func(c *Config) {
			c.Port = 19999
			c.TLS = TLSListenerConfig{Enabled: true, Port: 19999}
		}, []string{"port 19999", "port (HTTP/WebSocket listener, 127.0.0.1)", "tls.port (HTTPS listener, all interfaces)"}},
		{"port and tls.port with keep_plain", func(c *Config) {
			c.Port = 19999
			c.TLS = TLSListenerConfig{Enabled: true, Port: 19999, KeepPlain: true}
		}, []string{"port 19999", "port (HTTP/WebSocket listener, all interfaces)", "tls.port"}},
		{"tls default and an explicit mcp_port 18790", func(c *Config) {
			c.TLS.Enabled = true
			c.AI.Providers = append(c.AI.Providers, claudeCodeProvider(DefaultTLSPort))
		}, []string{"port 18790", "tls.port", `ai.providers["cc"].claude_code.mcp_port (MCP server, 127.0.0.1)`}},
		{"port and the default mcp_port", func(c *Config) {
			c.Port = DefaultMCPPort
			c.AI.Providers = append(c.AI.Providers, claudeCodeProvider(0))
		}, []string{"port 18791", "port (HTTP/WebSocket listener, all interfaces)", "claude_code.mcp_port"}},
		{"port and ssh default", func(c *Config) {
			c.Port = 2222
			c.SSH.Enabled = true
		}, []string{"port 2222", "port (", "ssh.listen_addr (SSH/TUI server, all interfaces)"}},
		{"tls.port and ssh", func(c *Config) {
			c.TLS = TLSListenerConfig{Enabled: true, Port: 19999}
			c.SSH = SSHServerConfig{Enabled: true, ListenAddr: "0.0.0.0:19999"}
		}, []string{"port 19999", "tls.port", "ssh.listen_addr"}},
		{"mcp_port and ssh on loopback", func(c *Config) {
			c.AI.Providers = append(c.AI.Providers, claudeCodeProvider(19999))
			c.SSH = SSHServerConfig{Enabled: true, ListenAddr: "localhost:19999"}
		}, []string{"port 19999", "claude_code.mcp_port", "ssh.listen_addr (SSH/TUI server, localhost)"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := minimalValidConfig()
			tc.setup(c)
			errs := listenerErrors(c)
			if len(errs) != 1 {
				t.Fatalf("got %d errors %q, want 1", len(errs), errs)
			}
			for _, w := range tc.want {
				if !strings.Contains(errs[0], w) {
					t.Errorf("error %q does not contain %q", errs[0], w)
				}
			}
			// The check is part of ValidateSemantic.
			if err := c.ValidateSemantic(); err == nil || !strings.Contains(err.Error(), "only one of them can bind it") {
				t.Errorf("ValidateSemantic = %v, want the collision", err)
			}
		})
	}
}

// Configs that bind distinct sockets, or whose colliding listener is off,
// are accepted.
func TestListenerPortsAccepted(t *testing.T) {
	cases := map[string]func(c *Config){
		"defaults with everything on": func(c *Config) {
			c.TLS.Enabled = true
			c.SSH.Enabled = true
			c.AI.Providers = append(c.AI.Providers, claudeCodeProvider(0))
		},
		"tls on, plain moved to another port": func(c *Config) {
			c.Port = 19998
			c.TLS = TLSListenerConfig{Enabled: true, Port: 18789}
		},
		"acme on 443": func(c *Config) {
			c.TLS = TLSListenerConfig{Enabled: true, Port: 443, Mode: "acme"}
		},
		"tls off: port equal to the tls default": func(c *Config) {
			c.Port = DefaultTLSPort
		},
		"tls off: tls.port equal to port": func(c *Config) {
			c.TLS = TLSListenerConfig{Enabled: false, Port: 18789}
		},
		"ssh off: listen_addr equal to port": func(c *Config) {
			c.SSH = SSHServerConfig{Enabled: false, ListenAddr: ":18789"}
		},
		"no claude-code provider: port equal to the mcp default": func(c *Config) {
			c.Port = DefaultMCPPort
		},
		"explicit mcp_port honoured": func(c *Config) {
			c.TLS.Enabled = true
			c.AI.Providers = append(c.AI.Providers, claudeCodeProvider(19999))
		},
		"only the first claude-code provider starts the MCP server": func(c *Config) {
			c.AI.Providers = append(c.AI.Providers, claudeCodeProvider(19999), claudeCodeProvider(18789))
		},
		"ssh on port 0": func(c *Config) {
			c.SSH = SSHServerConfig{Enabled: true, ListenAddr: "127.0.0.1:0"}
		},
		"ssh address that does not parse is left to the ssh server": func(c *Config) {
			c.SSH = SSHServerConfig{Enabled: true, ListenAddr: "18789"}
		},
		"ssh on another address of the same port": func(c *Config) {
			c.TLS = TLSListenerConfig{Enabled: true, Port: 19999}
			c.Port = 19998
			c.AI.Providers = append(c.AI.Providers, claudeCodeProvider(19997))
			c.SSH = SSHServerConfig{Enabled: true, ListenAddr: "[::1]:19997"}
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			c := minimalValidConfig()
			setup(c)
			if errs := listenerErrors(c); len(errs) != 0 {
				t.Errorf("refused: %q", errs)
			}
		})
	}
}

func TestHostsOverlap(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"", "127.0.0.1", true},
		{"::", "::1", true},
		{"[::]", "10.0.0.1", true},
		{"0.0.0.0", "127.0.0.1", true},
		{"0.0.0.0", "localhost", true},
		{"0.0.0.0", "::1", false},
		{"localhost", "127.0.0.1", true},
		{"LOCALHOST", "[::1]", true},
		{"localhost", "10.0.0.1", false},
		{"127.0.0.1", "127.0.0.1", true},
		{"127.0.0.1", "::1", false},
		{"127.0.0.1", "127.0.0.2", false},
		{"gateway.example", "gateway.example", true},
		{"gateway.example", "127.0.0.1", false},
	}
	for _, tc := range cases {
		if got := hostsOverlap(tc.a, tc.b); got != tc.want {
			t.Errorf("hostsOverlap(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
		if got := hostsOverlap(tc.b, tc.a); got != tc.want {
			t.Errorf("hostsOverlap(%q, %q) = %v, want %v", tc.b, tc.a, got, tc.want)
		}
	}
}

// Every shipped config binds distinct sockets. config.skills.json predates
// the current schema (ai.providers is an object there) and does not load at
// all; any other file that stops decoding fails the test.
func TestShippedConfigsHaveNoListenerCollisions(t *testing.T) {
	notDecodable := map[string]bool{"config.skills.json": true}
	var files []string
	for _, root := range []string{"../../configs", "../../deploy/kubernetes/base"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() && strings.HasSuffix(path, ".json") {
				files = append(files, path)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(files) < 5 {
		t.Fatalf("found only %d config files: %v", len(files), files)
	}
	for _, path := range files {
		t.Run(path, func(t *testing.T) {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var c Config
			if err := json.Unmarshal(data, &c); err != nil {
				if notDecodable[filepath.Base(path)] {
					t.Skipf("does not decode (known): %v", err)
				}
				t.Fatalf("does not decode: %v", err)
			}
			if errs := listenerErrors(&c); len(errs) != 0 {
				t.Errorf("listener collisions: %q", errs)
			}
		})
	}
}
