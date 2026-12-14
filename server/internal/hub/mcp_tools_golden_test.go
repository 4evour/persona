package hub

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/webpublishadapt/integration"
	"github.com/nwverse/persona/server/internal/knowledgeuihost"
	"github.com/nwverse/persona/server/internal/mcptoolgolden"
	"github.com/nwverse/persona/server/internal/moduleswitch"
	"github.com/nwverse/persona/server/internal/proto"
)

// The MCP tools the hub offers, as they go over the wire (json.Marshal compacts the schemas; the goldens are indented
// for reading, which is a function of the same bytes). One golden a tool, an index a list, and for the assistant's
// variants only their difference from its list (mcptoolgolden, #11252), so a change to one tool rewrites one small
// file. docs/assistant/prompts.md: regenerate with UPDATE_GOLDEN=1, which also deletes the goldens of removed tools.
// The connectors', Cua's and ego's are the manager's (extmgr's connector_tools goldens, its answer to
// extensions.hub_call connector_tools); the hub lists them with its own and the assistant's, in the same order.
// This is the list with built-in modules at their defaults, the history import's tools apart (below). Core-only keeps
// its separate contract in the assistant's module tests.
func TestGoldenMCPTools(t *testing.T) {
	if !knowledgeuihost.InBuild(moduleswitch.Set{}) {
		t.Skip("the complete MCP goldens need the built-in knowledge UI and Health modules")
	}
	checked := func(tools []proto.Tool) []proto.Tool {
		mcptoolgolden.CheckSchemas(t, tools)
		return tools
	}
	dir := mcptoolgolden.Dir
	h := newTestHub(t)
	// The manager answers as its golden says (extmgr TestGoldenConnectorTools), for the case at hand.
	manager := func(name string) {
		f := fakeExtOf(h)
		f.on(fakeConnectorTools, func(raw json.RawMessage) (any, error) {
			var a struct {
				Assistant bool `json:"assistant"`
			}
			_ = json.Unmarshal(raw, &a)
			file := name
			if !a.Assistant {
				file = "agent"
			}
			b, err := os.ReadFile(filepath.Join("..", "extmgr", "testdata", "prompts", "connector_tools."+file+".golden"))
			if err != nil {
				return nil, err
			}
			var out json.RawMessage = b
			return out, nil
		})
	}
	manager("assistant")
	connectAssistantWithModulesOff(t, h, assistant.ReadModuleSwitch(t.Context(), nil, t.Logf))
	assistantTools := checked(h.mcpTools(true))
	mcptoolgolden.CheckList(t, dir, "assistant", assistantTools)
	mcptoolgolden.CheckList(t, dir, "agent", checked(h.mcpTools(false)))
	// With GitHub signed in: its read tools after the hub's own, for the assistant only.
	manager("assistant_with_github")
	mcptoolgolden.CheckVariant(t, dir, "assistant_with_github", "assistant", assistantTools, checked(h.mcpTools(true)))
	mcptoolgolden.CheckList(t, dir, "agent", checked(h.mcpTools(false)))
	// With iMessage handed to Persona (the switch is on by default): its read tools too.
	manager("assistant_with_imessage")
	mcptoolgolden.CheckVariant(t, dir, "assistant_with_imessage", "assistant", assistantTools, checked(h.mcpTools(true)))
	mcptoolgolden.CheckList(t, dir, "agent", checked(h.mcpTools(false)))
	// The history import's tools are listed only while its standard extension's importer runs (#32048), which the fake
	// host above never has: a real host runs it here (Postgres), and the tools keep their own list.
	t.Run("knowledge-history", func(t *testing.T) {
		names, history := knowledgeuihost.Tools(moduleswitch.Set{}), []proto.Tool(nil)
		fakeExtOf(h).installations, _ = integration.StartPackage(t, integration.Database(t), integration.ShortTempDir(t), "", knowledgeuihost.ModuleID, nil)
		eventually(t, 15*time.Second, "the knowledge history tools", func() bool {
			h.refreshAssistantTools()
			history = slices.DeleteFunc(h.mcpTools(true), func(tool proto.Tool) bool { return !slices.Contains(names, tool.Name) })
			return len(history) == len(names)
		})
		mcptoolgolden.CheckSchemas(t, history)
		mcptoolgolden.CheckList(t, dir, knowledgeuihost.ModuleID, history)
	})
}

// The whole-list goldens the per-tool files replaced (#11252). A branch written before the split that merges main can
// keep or recreate them while the per-tool files stay stale (#11475), so their return fails here with the fix.
func TestNoWholeListMCPToolGoldens(t *testing.T) {
	old, err := filepath.Glob(filepath.Join("testdata", "prompts", "mcp_tools.*.golden"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range old {
		t.Errorf("%s is a whole-list golden replaced by %s/<list>/<tool>.golden (#11252): delete it, then rerun UPDATE_GOLDEN=1 go test ./internal/hub -run TestGoldenMCPTools so the tool your branch changed is in its own file", f, mcptoolgolden.Dir)
	}
}
