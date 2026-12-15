//go:build !assistant_shard || assistant_models

package assistant

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/proto"
)

func names(list []proto.ManagedLauncher) []string {
	var out []string
	for _, l := range list {
		out = append(out, l.Name)
	}
	return out
}

func TestProviderOutOfScopeIsNotOfferedOrStarted(t *testing.T) {
	s, f := scopeService(t)
	f.launcherList = []proto.Launcher{{Name: "claude"}}
	addProvider(t, s, `{"name":"box","base_url":"https://gw.example.com","model":"m1","api_key":"sk-test-box-000000","share":"selected","scope_machines":["server"]}`)
	listed := func(machine string) bool {
		r := request(s, "GET", "/api/v1/machines/"+machine+"/launchers", "")
		if r.Code != 200 {
			t.Fatalf("%s: %d %s", machine, r.Code, r.Body)
		}
		return strings.Contains(r.Body.String(), `"name":"box"`)
	}
	if !listed("server") || listed("mac") {
		t.Fatalf("pickers: server %v mac %v", listed("server"), listed("mac"))
	}
	ctx := context.Background()
	if err := s.call(ctx, "mac", DeviceSessionStart, map[string]any{"launcher": "box", "cwd": "/tmp"}, nil); codeOf(err) != proto.CodeLauncherOutOfScope {
		t.Fatalf("start on mac: %v", err)
	}
	if err := s.call(ctx, "server", DeviceSessionStart, map[string]any{"launcher": "box", "cwd": "/tmp"}, nil); err != nil {
		t.Fatalf("start on server: %v", err)
	}
	if _, err := s.AgentStartParams(ctx, AgentStartParams{MachineID: "mac", Params: map[string]any{"launcher": "box"}}); codeOf(err) != proto.CodeLauncherOutOfScope {
		t.Fatalf("an app's start on mac: %v", err)
	}
	if r := request(s, "POST", "/api/v1/launchers/box/check?machine=mac", ""); r.Code != http.StatusConflict || !strings.Contains(r.Body.String(), proto.CodeLauncherOutOfScope) {
		t.Fatalf("availability test on mac: %d %s", r.Code, r.Body)
	}
}

// A provider that skips computers with their own service is not offered where the node says it has one.
func TestProviderSkipsComputersWithTheirOwnService(t *testing.T) {
	s, f := scopeService(t)
	f.launcherList = []proto.Launcher{{Name: "claude"}}
	f.ownServices = map[string]proto.OwnServiceState{
		"mac/claude":    {Agent: "claude", Known: true, Own: true, Via: "login"},
		"server/claude": {Agent: "claude", Known: true},
	}
	addProvider(t, s, `{"name":"fill","base_url":"https://gw.example.com","model":"m1","api_key":"sk-test-fill-00000"}`)
	if p := pickerOf(t, s, "mac", ""); slices.Contains(p.names(), "fill") {
		t.Fatalf("mac lists it: %v", p.names())
	}
	if p := pickerOf(t, s, "server", ""); !slices.Contains(p.names(), "fill") {
		t.Fatalf("server does not list it: %v", p.names())
	}
	if err := s.call(context.Background(), "mac", DeviceAssistantSend, map[string]any{"launcher": "fill", "text": "hi"}, nil); codeOf(err) != proto.CodeLauncherOwnService {
		t.Fatalf("a send on mac: %v", err)
	}
	// Still named to mac (its node decides at the pull): a start there says why rather than "no such command".
	f.mu.Lock()
	defer f.mu.Unlock()
	if !slices.Equal(names(f.catalog["mac"]), []string{"fill"}) {
		t.Fatalf("mac's catalog: %v", names(f.catalog["mac"]))
	}
}

func TestPickerOwnServiceKeepsTheLastAnswerWhenTimeRunsOut(t *testing.T) {
	s, f := scopeService(t)
	s.hub = &hubOver{Hub: f, deviceCall: func(ctx context.Context, p DeviceCall) (json.RawMessage, error) {
		if p.Method == models.DeviceLaunchersOwnService {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return f.DeviceCall(ctx, p)
	}}
	previous := proto.OwnServiceState{Agent: "claude", Known: true, Own: true, Via: "login"}
	s.models().ModelsConfigState().OwnMu.Lock()
	s.models().ModelsConfigState().Own = map[string]models.OwnSeen{"mac/claude": {St: previous, At: time.Now().Add(-2 * models.OwnServiceFresh)}}
	s.models().ModelsConfigState().OwnMu.Unlock()
	for _, tc := range []struct {
		name   string
		budget time.Duration
	}{
		{name: "deadline already expired", budget: -time.Second},
		{name: "shortened probe times out", budget: 50 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.WithValue(t.Context(), models.PickerDiscoveryDeadline{}, time.Now().Add(tc.budget))
			if got := s.models().OwnService(ctx, "mac", "claude"); got != previous {
				t.Fatalf("own service = %+v, want last answer %+v", got, previous)
			}
			if got, fresh := s.models().OwnServiceCached("mac", "claude"); got != previous || fresh {
				t.Fatalf("cached own service = %+v, fresh=%v, want the original stale answer", got, fresh)
			}
		})
	}
	current := proto.OwnServiceState{Agent: "claude", Known: true}
	f.mu.Lock()
	f.ownServices = map[string]proto.OwnServiceState{"mac/claude": current}
	f.mu.Unlock()
	s.hub = f
	if got := s.models().OwnService(t.Context(), "mac", "claude"); got != current {
		t.Fatalf("own service after a successful probe = %+v, want %+v", got, current)
	}
	if got, fresh := s.models().OwnServiceCached("mac", "claude"); got != current || !fresh {
		t.Fatalf("updated own service = %+v, fresh=%v, want the new answer", got, fresh)
	}
}
