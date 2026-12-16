package models

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestModelConfigAssistantFitFiltersIncompatibleLaunchers(t *testing.T) {
	ctx := context.Background()

	t.Run("plain agy and omp omitted from assistant purposes but kept for agent.new", func(t *testing.T) {
		s, f, _ := modelService(t)
		f.answerNode(assistantwire.DeviceLaunchersList, func(string, json.RawMessage) (any, error) {
			return map[string]any{"launchers": []proto.Launcher{
				{Name: "claude"},
				{Name: "agy", Source: "zshrc", Agent: "agy", DisplayName: "Antigravity CLI"},
				{Name: "omp", Source: "zshrc", Agent: "omp", DisplayName: "Oh My Pi"},
			}}, nil
		})
		for _, id := range []string{"assistant", PurposeMain, PurposeSupervise, "schedule"} {
			p := purposeOf(t, s, id)
			if slices.Contains(p.ProviderIDs, "launcher.agy") || slices.Contains(p.ProviderIDs, "launcher.omp") {
				t.Fatalf("%s offered incompatible launchers: %v", id, p.ProviderIDs)
			}
		}
		agents := purposeOf(t, s, "agent.new")
		if !slices.Contains(agents.ProviderIDs, "launcher.agy") || !slices.Contains(agents.ProviderIDs, "launcher.omp") {
			t.Fatalf("agent.new missing agy/omp: %v", agents.ProviderIDs)
		}
	})

	t.Run("multi-machine provenance tracks which machine has assistant companion", func(t *testing.T) {
		s, f, _ := modelService(t)
		multi := map[string][]proto.Launcher{
			"server": {{Name: "claude"}, {Name: "agy", Source: "zshrc", Agent: "agy", DisplayName: "Antigravity CLI"}},
			"m2":     {{Name: "claude"}, {Name: "agy", Source: "agy", Agent: "agy", Assistant: true}},
		}
		f.devices = []assistantwire.Device{{ID: "server", Name: "server", Online: true}, {ID: "m2", Name: "m2", Online: true}}
		f.sessions["m2"] = nil
		f.hello.Assistant.Machines = []string{"server", "m2"}
		f.answerNode(assistantwire.DeviceLaunchersList, func(device string, _ json.RawMessage) (any, error) {
			return map[string]any{"launchers": multi[device]}, nil
		})
		if p := purposeOf(t, s, "assistant"); slices.Contains(p.ProviderIDs, "launcher.agy") {
			t.Fatalf("plain agy on server should not be offered for assistant: %v", p.ProviderIDs)
		}
		f.hello.Assistant.MachineID = "m2"
		if p := purposeOf(t, s, "assistant"); !slices.Contains(p.ProviderIDs, "launcher.agy") {
			t.Fatalf("companion agy on m2 should be offered for assistant: %v", p.ProviderIDs)
		}
	})

	t.Run("managed agy follows assistant machine companion and managed omp stays omitted", func(t *testing.T) {
		s, f, _ := modelService(t)
		putLaunchers(t, s,
			StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "agy-gw", Agent: "agy", BaseURL: "https://gw.example", Model: "m1"}},
			StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "omp-gw", Agent: "omp", BaseURL: "https://gw.example", Model: "m1"}},
		)
		// Unscanned machine (no catalog yet) keeps managed agy open, while managed omp is always rejected.
		if p := purposeOf(t, s, "assistant"); !slices.Contains(p.ProviderIDs, "launcher.agy-gw") || slices.Contains(p.ProviderIDs, "launcher.omp-gw") {
			t.Fatalf("unscanned machine managed compatibility mismatch: %v", p.ProviderIDs)
		}

		m2Launchers := []proto.Launcher{{Name: "claude"}}
		f.answerNode(assistantwire.DeviceLaunchersList, func(string, json.RawMessage) (any, error) {
			return map[string]any{"launchers": m2Launchers}, nil
		})
		s.ZshrcLaunchers(ctx, true)
		if p := purposeOf(t, s, "assistant"); slices.Contains(p.ProviderIDs, "launcher.agy-gw") {
			t.Fatalf("managed agy offered with empty-source fallback catalog and no agy companion: %v", p.ProviderIDs)
		}

		m2Launchers = []proto.Launcher{{Name: "claude"}, {Name: "agy", Source: "zshrc", Agent: "agy"}}
		s.InvalidateLauncherListCache("server")
		s.ZshrcLaunchers(ctx, true)
		if p := purposeOf(t, s, "assistant"); slices.Contains(p.ProviderIDs, "launcher.agy-gw") {
			t.Fatalf("managed agy offered without agy companion on machine: %v", p.ProviderIDs)
		}

		m2Launchers = []proto.Launcher{{Name: "claude"}, {Name: "agy", Source: "agy", Agent: "agy", Assistant: true}}
		s.InvalidateLauncherListCache("server")
		s.ZshrcLaunchers(ctx, true)
		if p := purposeOf(t, s, "assistant"); !slices.Contains(p.ProviderIDs, "launcher.agy-gw") {
			t.Fatalf("managed agy omitted despite agy companion on machine: %v", p.ProviderIDs)
		}
	})

	t.Run("disconnected companion marks existing agy binding incompatible", func(t *testing.T) {
		s, f, _ := modelService(t)
		list := []proto.Launcher{{Name: "claude"}, {Name: "agy", Source: "agy", Agent: "agy", Assistant: true}}
		f.answerNode(assistantwire.DeviceLaunchersList, func(string, json.RawMessage) (any, error) {
			return map[string]any{"launchers": list}, nil
		})
		cur := purposeOf(t, s, "assistant")
		body := fmt.Sprintf(`{"revision":%d,"provider":"launcher.agy"}`, cur.Revision)
		if r := modelRequest(s, http.MethodPatch, "assistant", body); r.Code != http.StatusOK {
			t.Fatalf("save launcher.agy with companion: %d %s", r.Code, r.Body.String())
		}

		list = []proto.Launcher{{Name: "claude"}, {Name: "agy", Source: "zshrc", Agent: "agy", DisplayName: "Antigravity CLI"}}
		s.InvalidateLauncherListCache("server")
		s.ZshrcLaunchers(ctx, true)

		after := purposeOf(t, s, "assistant")
		if after.Status != "供应商不存在或不兼容" && !strings.Contains(after.Status, "incompatible") {
			t.Fatalf("expected incompatible status when companion disconnects, got %q", after.Status)
		}
		if slices.Contains(after.ProviderIDs, "launcher.agy") {
			t.Fatalf("disconnected agy remained in ProviderIDs: %v", after.ProviderIDs)
		}
	})
}

func TestModelLaunchJSONIsDerivedAndReadOnly(t *testing.T) {
	s, _, _ := modelService(t)
	r := modelRequest(s, "GET", "", "")
	var list struct {
		Purposes []map[string]any `json:"purposes"`
	}
	if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &list) != nil {
		t.Fatalf("%d %s", r.Code, r.Body)
	}
	var sample []map[string]any
	for _, p := range list.Purposes {
		item := map[string]any{"id": p["id"], "kind": p["kind"]}
		if launch, ok := p["launch"]; ok {
			item["launch"] = launch
		}
		sample = append(sample, item)
		want := map[string]string{
			"assistant":       "headless",
			"agent.new":       "engine",
			"inbox.agent":     "headless",
			"lark.agent":      "headless",
			PurposeLarkxGuest: "headless",
			PurposeMain:       "headless",
			PurposeSupervise:  "headless",
			"meeting.room":    "headless",
			PurposeReviewCode: "engine",
		}[p["id"].(string)]
		if want == "" {
			if _, ok := p["launch"]; ok {
				t.Fatalf("non-launcher serialized launch: %v", p)
			}
		} else if p["launch"] != want {
			t.Fatalf("catalog: %v, want %s", p, want)
		}
		detail := purposeOf(t, s, p["id"].(string))
		if detail.Launch != want {
			t.Fatalf("detail: %+v, want %s", detail, want)
		}
	}
	raw, err := json.Marshal(sample)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("GET /api/v1/model-config: purposes=%s", raw)
	for _, verb := range []string{"PATCH", "PUT"} {
		if r := modelRequest(s, verb, "assistant", `{"revision":0,"launch":"engine"}`); r.Code != 400 {
			t.Fatalf("%s accepted a derived field: %d %s", verb, r.Code, r.Body)
		}
	}
}

func TestClaudeAPIWarningExcludesClientAndPreviewsWithoutCredentials(t *testing.T) {
	s, f, _ := modelService(t)
	putLaunchers(t, s, StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "proxy", Kind: "launcher", BaseURL: "http://localhost:12345", Model: "claude-example"}, KeySealed: "invalid-must-not-be-opened"})
	ctx := context.Background()
	if got := s.BindingAPIWarning(ctx, "launcher", assistantwire.ModelBinding{Provider: "launcher.proxy"}); got != "" {
		t.Fatal(got)
	}
	if got := s.BindingAPIWarning(ctx, "api", assistantwire.ModelBinding{Provider: "launcher.claude", Model: "claude-example"}); got != "" {
		t.Fatal(got)
	}
	if got := s.BindingAPIWarning(ctx, "api", assistantwire.ModelBinding{Provider: "launcher.proxy"}); got == "" {
		t.Fatal("background Messages launcher lost warning")
	}
	for _, body := range []string{`{"name":"proxy"}`, `{"base_url":"https://api.anthropic.com","model":"alias"}`, `{"purpose":"kb","binding":{"provider":"launcher.proxy"}}`} {
		w := httptest.NewRecorder()
		f.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/launchers/api-risk", strings.NewReader(body)))
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 || out["api_warning"] == "" {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		if strings.Contains(w.Body.String(), "invalid-must") {
			t.Fatal("credential leaked")
		}
	}
}
