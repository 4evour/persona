package models

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

func scopeNames(list []proto.ManagedLauncher) []string {
	var out []string
	for _, l := range list {
		out = append(out, l.Name)
	}
	return out
}

func addProvider(t *testing.T, s *Component, body string) LauncherView {
	t.Helper()
	r := request(s, "POST", "/api/v1/launchers", body)
	if r.Code != http.StatusOK {
		t.Fatalf("add: %d %s", r.Code, r.Body)
	}
	var out struct {
		Launcher LauncherView `json:"launcher"`
	}
	if err := json.Unmarshal(r.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.Launcher
}

func pull(t *testing.T, s *Component, machine, name string, own *proto.OwnServiceState) (proto.ManagedLauncher, error) {
	t.Helper()
	params := map[string]any{"name": name}
	if own != nil {
		params["own_service"] = own
	}
	raw, _ := json.Marshal(params)
	out, err := s.PullLauncher(context.Background(), machine, raw)
	if err != nil {
		return proto.ManagedLauncher{}, err
	}
	var res struct {
		Launcher proto.ManagedLauncher `json:"launcher"`
	}
	b, _ := json.Marshal(out)
	_ = json.Unmarshal(b, &res)
	return res.Launcher, nil
}

func codeOf(err error) string {
	var re *rpc.Error
	if errors.As(err, &re) {
		return re.Code
	}
	return ""
}

type picker struct {
	Launchers   []proto.Launcher      `json:"launchers"`
	Unavailable []UnavailableLauncher `json:"unavailable"`
}

func (p picker) names() []string {
	var out []string
	for _, l := range p.Launchers {
		out = append(out, l.Name)
	}
	return out
}

func pickerOf(t *testing.T, s *Component, machine, purpose string) picker {
	t.Helper()
	path := "/api/v1/machines/" + machine + "/launchers"
	if purpose != "" {
		path += "?purpose=" + purpose
	}
	r := request(s, "GET", path, "")
	if r.Code != http.StatusOK {
		t.Fatalf("%s: %d %s", path, r.Code, r.Body)
	}
	var out picker
	if err := json.Unmarshal(r.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestProviderPullFollowsScope(t *testing.T) {
	s, _ := scopeService(t)
	addProvider(t, s, `{"name":"box","base_url":"https://gw.example.com","model":"m1","api_key":"sk-test-box-000000","share":"selected","scope_machines":["server"]}`)
	addProvider(t, s, `{"name":"skipper","base_url":"https://gw.example.com","model":"m1","api_key":"sk-test-skip-00000"}`)
	if l, err := pull(t, s, "server", "box", nil); err != nil || l.APIKey != "sk-test-box-000000" || l.Withheld {
		t.Fatalf("in scope: %+v %v", l, err)
	}
	if _, err := pull(t, s, "mac", "box", nil); codeOf(err) != proto.CodeLauncherOutOfScope {
		t.Fatalf("out of scope: %v", err)
	}
	if l, err := pull(t, s, "work", "skipper", &proto.OwnServiceState{Agent: "claude", Known: true}); err != nil || l.APIKey == "" {
		t.Fatalf("a legacy work computer in share=all scope: %+v %v", l, err)
	}
	if _, err := pull(t, s, "work", "box", nil); codeOf(err) != proto.CodeLauncherOutOfScope {
		t.Fatalf("out of scope on legacy work computer: %v", err)
	}
	if _, err := pull(t, s, "mac", "nothing", nil); codeOf(err) != proto.CodeLauncherOutOfScope {
		t.Fatalf("no such provider: %v", err)
	}
	own := &proto.OwnServiceState{Agent: "claude", Known: true, Own: true, Via: "login"}
	if _, err := pull(t, s, "mac", "skipper", own); codeOf(err) != proto.CodeLauncherOwnService {
		t.Fatalf("own service: %v", err)
	}
	if l, err := pull(t, s, "mac", "skipper", &proto.OwnServiceState{Agent: "claude", Known: true}); err != nil || l.APIKey == "" {
		t.Fatalf("no own service: %+v %v", l, err)
	}
	// A pending computer gets nothing (the devices' Answer refuses before NodeAnswer; scopeReason itself never runs there).
}

func TestProviderKeyForOneComputer(t *testing.T) {
	s, _ := scopeService(t)
	// the first provider with a key is the API purposes' automatic pick (it cannot be deleted): not this one
	addProvider(t, s, `{"name":"anchor","base_url":"https://gw.example.com","model":"m1","api_key":"sk-test-anchor-000"}`)
	addProvider(t, s, `{"name":"gw","base_url":"https://gw.example.com","model":"m1","api_key":"sk-test-main-00000","own_service":"use"}`)
	if r := request(s, "PUT", "/api/v1/launchers/gw", `{"base_url":"https://gw.example.com","model":"m1","machine_keys":{"mac":"sk-test-mac-000000"}}`); r.Code != 200 {
		t.Fatalf("set: %d %s", r.Code, r.Body)
	} else if strings.Contains(r.Body.String(), "sk-test") || !strings.Contains(r.Body.String(), `"key_machines":["mac"]`) {
		t.Fatalf("view: %s", r.Body)
	}
	if l, _ := pull(t, s, "mac", "gw", nil); l.APIKey != "sk-test-mac-000000" {
		t.Fatalf("mac's key: %q", l.APIKey)
	}
	if l, _ := pull(t, s, "server", "gw", nil); l.APIKey != "sk-test-main-00000" {
		t.Fatalf("server's key: %q", l.APIKey)
	}
	if r := request(s, "GET", "/api/v1/launchers", ""); strings.Contains(r.Body.String(), "sk-test") {
		t.Fatal("the list returned a key")
	}
	if r := request(s, "PUT", "/api/v1/launchers/gw", `{"base_url":"https://gw.example.com","model":"m1","machine_keys":{"mac":""}}`); r.Code != 200 {
		t.Fatalf("remove: %d %s", r.Code, r.Body)
	}
	if l, _ := pull(t, s, "mac", "gw", nil); l.APIKey != "sk-test-main-00000" {
		t.Fatalf("mac after removal: %q", l.APIKey)
	}
	request(s, "PUT", "/api/v1/launchers/gw", `{"base_url":"https://gw.example.com","model":"m1","machine_keys":{"mac":"sk-test-mac-000000"}}`)
	if r := request(s, "DELETE", "/api/v1/launchers/gw", ""); r.Code != 200 {
		t.Fatalf("delete: %d %s", r.Code, r.Body)
	}
	if keys, err := s.ReadMachineKeys(context.Background()); err != nil || len(keys) != 0 {
		t.Fatalf("a deleted provider's keys stayed: %+v %v", keys, err)
	}
}

// A computer out of scope does not list the provider, and nothing starts with it there.

// New Agent's picker says why a provider is missing on a computer whose harness has a service of its own (#8109), as
// the main chat's model panel does: listed off with its own-service reason there, not where it runs, and not for a
// provider out of the computer's scope (its scope is the user's choice) or one that is used everywhere.
func TestNewAgentPickerSaysWhyAProviderSkipsThisComputer(t *testing.T) {
	s, f := scopeService(t)
	f.launcherList = []proto.Launcher{{Name: "claude"}}
	f.ownServices = map[string]proto.OwnServiceState{
		"mac/claude":    {Agent: "claude", Known: true, Own: true, Via: "login"},
		"server/claude": {Agent: "claude", Known: true},
	}
	addProvider(t, s, `{"name":"fill","display_name":"DeepSeek","base_url":"https://gw.example.com","model":"m1","api_key":"sk-test-fill-00000"}`)
	addProvider(t, s, `{"name":"box","base_url":"https://gw.example.com","model":"m1","api_key":"sk-test-box-000000","share":"selected","scope_machines":["server"]}`)
	addProvider(t, s, `{"name":"everywhere","base_url":"https://gw.example.com","model":"m1","api_key":"sk-test-use-000000","own_service":"use"}`)
	addProvider(t, s, `{"kind":"api","api":"messages","name":"direct","base_url":"https://gw.example.com","model":"m1","api_key":"sk-test-api-000000","own_service":"skip"}`)
	addProvider(t, s, `{"name":"dup","base_url":"https://gw.example.com","model":"m1","api_key":"sk-test-dup-000000"}`)
	// an alias by the same name in the computers' rc files since: where the provider is left out, the alias is listed
	f.launcherList = append(f.launcherList, proto.Launcher{Name: "dup"})
	for _, purpose := range []string{"", "agent.new"} {
		mac := pickerOf(t, s, "mac", purpose)
		if slices.Contains(mac.names(), "fill") || !slices.Contains(mac.names(), "everywhere") || !slices.Contains(mac.names(), "dup") {
			t.Fatalf("%q: mac lists %v", purpose, mac.names())
		}
		if len(mac.Unavailable) != 1 {
			t.Fatalf("%q: mac's unavailable: %+v", purpose, mac.Unavailable)
		}
		u := mac.Unavailable[0]
		if u.Name != "fill" || u.DisplayName != "DeepSeek" || u.Kind != "launcher" || u.Code != proto.CodeLauncherOwnService {
			t.Fatalf("%q: mac's unavailable: %+v", purpose, u)
		}
		if !strings.Contains(u.Reason, "DeepSeek") || !strings.Contains(u.Reason, "Claude Code") {
			t.Fatalf("%q: reason %q", purpose, u.Reason)
		}
		if server := pickerOf(t, s, "server", purpose); !slices.Contains(server.names(), "fill") || len(server.Unavailable) != 0 {
			t.Fatalf("%q: server lists %v, unavailable %+v", purpose, server.names(), server.Unavailable)
		}
	}
	// Turning the rule off for it, as docs/integrations/launchers.md has the PUT: the provider as read with that field
	// changed. The field alone is not an edit (base_url and model are sent on every PUT, as on POST).
	if r := request(s, "PUT", "/api/v1/launchers/fill", `{"own_service":"use"}`); r.Code != http.StatusBadRequest {
		t.Fatalf("PUT with own_service alone: %d %s", r.Code, r.Body)
	}
	r := request(s, "GET", "/api/v1/launchers/fill", "")
	var read struct {
		Launcher map[string]any `json:"launcher"`
	}
	if err := json.Unmarshal(r.Body.Bytes(), &read); err != nil || read.Launcher == nil {
		t.Fatalf("GET: %v %s", err, r.Body)
	}
	read.Launcher["own_service"] = "use"
	body, _ := json.Marshal(read.Launcher)
	if r := request(s, "PUT", "/api/v1/launchers/fill", string(body)); r.Code != http.StatusOK {
		t.Fatalf("PUT as read with own_service use: %d %s", r.Code, r.Body)
	}
	if mac := pickerOf(t, s, "mac", ""); !slices.Contains(mac.names(), "fill") || len(mac.Unavailable) != 0 {
		t.Fatalf("after turning the rule off, mac lists %v, unavailable %+v", mac.names(), mac.Unavailable)
	}
}

// A provider whose latest check failed. Where its own-service rule leaves it out anyway, that rule is the reason the
// pickers give, the main chat's as New Agent's: with the check passing it would still not be listed. Where it would
// run, the check alone keeps it out of the launchers: every picker lists it off for that (#14535; the main chat's too
// since #19402), never as skipped for its own-service rule.
func TestAFailedCheckDoesNotChangeTheOwnServiceReason(t *testing.T) {
	s, f := scopeService(t)
	f.launcherList = []proto.Launcher{{Name: "claude"}}
	f.ownServices = map[string]proto.OwnServiceState{
		"mac/claude":    {Agent: "claude", Known: true, Own: true, Via: "login"},
		"server/claude": {Agent: "claude", Known: true},
	}
	addProvider(t, s, `{"name":"fill","display_name":"DeepSeek","base_url":"https://gw.example.com","model":"m1","api_key":"sk-test-fill-00000"}`)
	failed := func(machine string) *LauncherHealth {
		return &LauncherHealth{Machine: machine, Launcher: "fill", State: HealthFailing, Error: "exit status 1", CheckedAt: time.Now()}
	}
	s.HealthState().Loaded = true
	s.HealthState().Recs = map[string]*LauncherHealth{HealthKey("mac", "fill"): failed("mac"), HealthKey("server", "fill"): failed("server")}
	fill := func(p picker) (UnavailableLauncher, bool) {
		i := slices.IndexFunc(p.Unavailable, func(u UnavailableLauncher) bool { return u.Name == "fill" })
		if i < 0 {
			return UnavailableLauncher{}, false
		}
		return p.Unavailable[i], true
	}
	for _, purpose := range []string{"", "agent.new", "assistant"} {
		mac := pickerOf(t, s, "mac", purpose)
		if u, ok := fill(mac); slices.Contains(mac.names(), "fill") || !ok || u.Code != proto.CodeLauncherOwnService {
			t.Fatalf("%q: mac lists %v, unavailable %+v", purpose, mac.names(), mac.Unavailable)
		}
		server := pickerOf(t, s, "server", purpose)
		u, ok := fill(server)
		if slices.Contains(server.names(), "fill") || !ok || u.Code != UnavailableUnhealthy {
			t.Fatalf("%q: server lists %v, unavailable %+v", purpose, server.names(), server.Unavailable)
		}
	}
	// The check passing again: the server lists it, the mac still says why not.
	s.HealthState().Recs = map[string]*LauncherHealth{}
	if server := pickerOf(t, s, "server", ""); !slices.Contains(server.names(), "fill") {
		t.Fatalf("server after the check passed: %v", server.names())
	}
	if _, ok := fill(pickerOf(t, s, "mac", "")); !ok {
		t.Fatal("mac stopped saying why after the check passed")
	}
}

// launchers.agents_default tells a node the provider and model Model Settings › Agents names, for pi (#8194): only a
// provider pi can use and the computer is in scope for, names only, never the key.
func TestAgentsDefaultForPi(t *testing.T) {
	s, _ := scopeService(t)
	addProvider(t, s, `{"name":"box","base_url":"https://gw.example.com","model":"m1","api_key":"sk-test-box-000000","share":"selected","scope_machines":["server"]}`)
	addProvider(t, s, `{"name":"gem","agent":"agy","base_url":"https://gm.example.com","model":"g1","api_key":"sk-test-gem-000000"}`)
	ask := func(machine string) map[string]any {
		t.Helper()
		out := s.AgentsDefault(context.Background(), machine)
		b, _ := json.Marshal(out)
		if strings.Contains(string(b), "sk-test") {
			t.Fatalf("a key in the answer: %s", b)
		}
		return out
	}
	setModel(t, s, "agent.new", assistantwire.ModelBinding{Provider: "launcher.box", Model: "m2", Effort: "high"})
	if got := ask("server"); got["launcher"] != "box" || got["model"] != "m2" || got["effort"] != "high" {
		t.Fatalf("in scope: %v", got)
	}
	if got := ask("mac"); len(got) != 0 {
		t.Fatalf("out of scope: %v", got)
	}
	setModel(t, s, "agent.new", assistantwire.ModelBinding{Provider: "launcher.gem"})
	if got := ask("server"); len(got) != 0 {
		t.Fatalf("a provider pi cannot use: %v", got)
	}
	var list struct {
		Launchers []LauncherView `json:"launchers"`
	}
	_ = json.Unmarshal(request(s, "GET", "/api/v1/launchers", "").Body.Bytes(), &list)
	pi := map[string]bool{}
	for _, l := range list.Launchers {
		pi[l.Name] = l.Pi
	}
	if !pi["box"] || pi["gem"] {
		t.Fatalf("pi in the list: %v", pi)
	}
}
