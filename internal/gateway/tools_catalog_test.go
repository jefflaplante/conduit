package gateway

import (
	"encoding/json"
	"strings"
	"testing"

	"conduit/internal/ai"
	"conduit/internal/config"
	"conduit/internal/surface"
	"conduit/internal/tools"
	"conduit/internal/tools/debuglog"
	"conduit/internal/tools/types"
)

// The catalog only reads names, descriptions and parameters, so these
// services are never called.
type catalogBrain struct{ types.BrainService }
type catalogHome struct{ types.HomeService }

// modelCatalog is the tools array the model gets with every built-in tool
// that needs no build tag enabled.
func modelCatalog(t *testing.T) map[string]ai.Tool {
	t.Helper()
	gw, store := newTestGatewayWithSessions(t)
	gw.search = &SearchService{}
	ws := t.TempDir()
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{ContextDir: ws},
		Tools: config.ToolsConfig{
			EnabledTools: []string{
				"Read", "Write", "Edit", "Bash", "Glob", "MemorySearch", "Find", "Facts", "Brain", "Context", "Chain", "Code",
				"SessionsList", "SessionsSend", "SessionsSpawn", "SessionsCancel", "SessionStatus", "Tasks", "Gateway", "DebugLog",
				"WebSearch", "WebFetch", "Message", "StatusUpdate", "Tts", "Cron", "Image", "Canvas", "Widget", "Device", "Home",
				"google_workspace",
			},
			Sandbox: config.SandboxConfig{WorkspaceDir: ws, AllowedPaths: []string{ws}},
		},
	}
	reg := tools.NewRegistry(cfg.Tools)
	services := gw.buildToolServices(cfg, store, nil, nil, nil)
	services.Surface = surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	services.Home = catalogHome{}
	services.Brain = catalogBrain{}
	services.DebugLog = debuglog.NewRingBuffer(10)
	reg.SetServices(services)

	out := map[string]ai.Tool{}
	for _, tool := range convertToolsToAIFormat(reg) {
		out[tool.Name] = tool
	}
	for _, name := range cfg.Tools.EnabledTools {
		if _, ok := out[name]; !ok {
			t.Fatalf("%s is not in the catalog", name)
		}
	}
	return out
}

func catalogProps(tool ai.Tool) map[string]interface{} {
	props, _ := tool.Parameters["properties"].(map[string]interface{})
	return props
}

// TestToolCatalog_ParametersTheToolIgnoresStayOut: a parameter the tool does
// not act on makes the model believe something happened that did not.
func TestToolCatalog_ParametersTheToolIgnoresStayOut(t *testing.T) {
	catalog := modelCatalog(t)
	for name, ignored := range map[string][]string{
		"Brain":         {"entry_context", "force_groom"},
		"Cron":          {"target", "type"},
		"Image":         {"model", "extractText", "detectObjects"},
		"Message":       {"asVoice", "emoji", "messageId"},
		"SessionsSpawn": {"agentId"},
	} {
		for _, p := range ignored {
			if _, ok := catalogProps(catalog[name])[p]; ok {
				t.Errorf("%s offers %q, which it ignores", name, p)
			}
		}
	}
}

// TestToolCatalog_TextNamesRealParameters: examples in a description must
// use the names the schema declares.
func TestToolCatalog_TextNamesRealParameters(t *testing.T) {
	catalog := modelCatalog(t)
	cron := catalog["Cron"].Description
	if strings.Contains(cron, " type=") || !strings.Contains(cron, `jobType="system"`) {
		t.Error("the Cron examples must set jobType, not type")
	}
	if strings.Contains(catalog["Edit"].Description, "oldText") || !strings.Contains(catalog["Edit"].Description, "old_string") {
		t.Error("the Edit description must name old_string")
	}
	if strings.Contains(catalog["Code"].Description, "file_path") {
		t.Error("the Code example must call Read with path")
	}
	target, _ := catalogProps(catalog["Message"])["target"].(map[string]interface{})
	if d, _ := target["description"].(string); !strings.Contains(d, "channel:chat-id") {
		t.Errorf("Message target does not explain its format: %q", d)
	}
}

// TestToolCatalog_StaysSmall: the tools array opens every request and is
// read again whenever the provider's prompt cache misses. Raise a limit only
// for text the model needs.
func TestToolCatalog_StaysSmall(t *testing.T) {
	const maxTool, maxAll = 8000, 44000
	total := 0
	for name, tool := range modelCatalog(t) {
		raw, err := json.Marshal(tool.Parameters)
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{`"validation_hints"`, `"examples"`} {
			if strings.Contains(string(raw), key) {
				t.Errorf("%s sends %s to the model", name, key)
			}
		}
		if strings.Contains(tool.Description, "Usage examples:") {
			t.Errorf("%s sends its usage examples to the model", name)
		}
		size := len(tool.Description) + len(raw)
		if size > maxTool {
			t.Errorf("%s is %d characters, limit %d", name, size, maxTool)
		}
		total += size
	}
	if total > maxAll {
		t.Errorf("the catalog is %d characters, limit %d", total, maxAll)
	}
	t.Logf("catalog: %d characters", total)
}
