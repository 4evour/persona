//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/cardpolicy"
	"github.com/nwverse/persona/server/internal/assistant/codereview"
	"github.com/nwverse/persona/server/internal/assistant/codexq"
	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistant/sessionreview"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/dialogwire"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/screen"
	"github.com/nwverse/persona/server/internal/wireids"
)

func TestInboxHandlingVisibilitySnapshot(t *testing.T) {
	ctx := context.Background()
	f := newFakeHub().withMachine()
	s := newTestService(t, f)
	setSettings(t, s, func(v *Settings) { v.Main = "main" })
	for id, origin := range map[string]string{
		"main": OriginInbox, "inbox": OriginInbox, "user": OriginUser, "channel": OriginChannel,
		"task": OriginTask, "spawned": OriginSpawned, "extension": OriginExtension, "lark-agent": OriginLarkAgent,
	} {
		s.originSet(ctx, "server", id, origin, "ref", "")
	}
	for _, v := range s.snapshotWithCards(ctx).Sessions {
		if want := v.SessionID == "inbox"; v.Archived != want {
			t.Errorf("%s: archived=%v, want %v", v.SessionID, v.Archived, want)
		}
	}
	s.origins.mu.Lock()
	s.origins.loaded = false
	s.origins.mu.Unlock()
	s.UserSpoke(ctx, SessionRef{MachineID: "server", SessionID: "inbox"})
	for _, v := range s.snapshotWithCards(ctx).Sessions {
		if v.SessionID == "inbox" && (!v.Archived || v.OriginRef != "ref") {
			t.Fatalf("continuing a recovered handling chat exposed it: %+v", v)
		}
	}
}

func TestInboxHandlingVisibilityListsAndLookup(t *testing.T) {
	ctx, f, d := context.Background(), newFakeHub(), newFleetDevs()
	f.hello.Assistant.MachineID, f.hello.Assistant.Machines, f.devices = "box", []string{"box"}, []Device{{ID: "box", Home: "/home/u"}}
	d.add("box", "Computer")
	s := New(Options{Hub: f, Devices: d, Store: func() Store { return newFleetMem() }})
	setSettings(t, s, func(v *Settings) { v.MachineID, v.Main = "box", "main" })
	d.setSessions("box", []proto.Session{{SessionID: "main", Cwd: "/home/u/.persona/assistant", Status: proto.StatusDone}, {SessionID: "inbox", Cwd: "/home/u/.persona/assistant", Status: proto.StatusDone}, {SessionID: "user", Cwd: "/home/u/.persona/assistant", Status: proto.StatusDone}})
	s.originSet(ctx, "box", "inbox", OriginInbox, "example:item", "")
	convs, _ := s.conversations(ctx, false, "")
	for _, list := range [][]proto.Session{s.view(ctx, false).Conversations, convs} {
		if len(list) != 2 {
			t.Fatalf("default list: %+v", list)
		}
		for _, c := range list {
			if c.SessionID == "inbox" {
				t.Fatal("the default list contains an Inbox handling chat")
			}
		}
	}
	if got := s.view(ctx, true).Conversations; len(got) != 3 {
		t.Fatalf("archived history lost the handling chat: %+v", got)
	}
	if c, err := s.assistantConversation(ctx, "inbox"); err != nil || !c.Archived || c.OriginRef != "example:item" {
		t.Fatalf("the Inbox link cannot resolve its processing chat: %+v, %v", c, err)
	}
}

func TestInboxHandlingVisibilityKeepsInstructions(t *testing.T) {
	ctx := context.Background()
	h, _, it := handledHub(t)
	h.Service.originSet(ctx, "server", "s1", OriginInbox, it.ID, "")
	if _, err := suggestTool(t, h, `{"kind":"conclusion","text":"Check the schedule","outcome":"fyi"}`); err != nil {
		t.Fatal(err)
	}
	if code, _ := suggestionCall(t, h, it.ID, `{"version":1,"action":"instruct","text":"Check the deadline first"}`); code != 200 {
		t.Fatalf("instruction returned %d", code)
	}
	toldConv(t, h, "Check the deadline first")
	h.Service.inbox.mu.Lock()
	listed := it.listed()
	h.Service.inbox.mu.Unlock()
	if listed.Agent.SessionID != "s1" || listed.Handling.State != HandlingLooking {
		t.Fatalf("the instruction did not continue the same chat: %+v", listed)
	}
	linked := false
	for _, e := range listed.Chain {
		linked = linked || (e.Link != nil && e.Link.SessionID == "s1")
	}
	if !linked {
		t.Fatal("the Inbox chain lost the processing-chat link")
	}
	h.Service.UserSpoke(ctx, SessionRef{MachineID: "server", SessionID: "s1"})
	for _, v := range h.Service.snapshotWithCards(ctx).Sessions {
		if v.SessionID == "s1" && !v.Archived {
			t.Fatal("an instruction brought the processing chat into the default list")
		}
	}
	if code, detail := inboxCall(t, h.routes(), "GET", "/api/v1/inbox/"+it.ID, ""); code != 200 || detail["agent"].(map[string]any)["session_id"] != "s1" {
		t.Fatalf("item detail: %d %v", code, detail)
	}
}

func visibilityTestConfig() *assistantwire.InboxVisibilityConfig {
	return &assistantwire.InboxVisibilityConfig{Sources: []string{"lark"}, Chats: []string{"synthetic-private"}}
}
func setInboxConfigQueue(h *inboxHub, cfgs ...assistantwire.InboxConfig) {
	h.in.mu.Lock()
	h.in.configQueue = cfgs
	h.in.mu.Unlock()
}
func putLarkVisibilityItem(h *inboxHub, id, feed string, at time.Time) *InboxItem {
	it := actionItem(id, at)
	it.Source, it.Lark = "lark", &InboxLark{FeedID: feed}
	h.Service.inbox.items[it.ID] = it
	return it
}

func TestInboxVisibilityMatch(t *testing.T) {
	newItem := func(chat string, direct bool) *InboxItem {
		it := actionItem("lark:visibility", time.Now())
		it.Source, it.Lark = "lark", &InboxLark{FeedID: chat, IsGroup: !direct}
		return it
	}
	directCfg := &assistantwire.InboxVisibilityConfig{Sources: []string{"lark"}, DirectChats: true}
	for _, tc := range []struct {
		name string
		item *InboxItem
		cfg  *assistantwire.InboxVisibilityConfig
		want bool
	}{
		{"unlisted dm", newItem("synthetic-work-dm", true), visibilityTestConfig(), false}, {"listed group", newItem("synthetic-private", false), visibilityTestConfig(), true},
		{"direct switch dm", newItem("synthetic-work-dm", true), directCfg, true}, {"direct switch group", newItem("synthetic-group", false), directCfg, false},
		{"unknown lark chat type", &InboxItem{Source: "lark", Kind: KindDM}, directCfg, true}, {"nil config", newItem("synthetic-private", true), nil, false},
	} {
		if got := inboxVisibilityMatch(tc.item, tc.cfg); got != tc.want {
			t.Fatalf("%s: inboxVisibilityMatch=%v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestInboxVisibilityQuarantineReleasesQueuedAndHandling(t *testing.T) {
	for _, running := range []bool{false, true} {
		t.Run(map[bool]string{false: "queued", true: "handling"}[running], func(t *testing.T) {
			h, now := agentHub(t), time.Now()
			h.enableTwin()
			it := putLarkVisibilityItem(h, "lark:synthetic-private:1", "synthetic-private", now)
			if got := h.Service.inbox.escalate(now.Add(-time.Hour), now); len(got) != 1 {
				t.Fatal("test item did not enter AI handling")
			}
			if running {
				it.Agent.State, it.Agent.SessionID = AgentRunning, "synthetic-session"
				h.Service.inbox.setHandling(it, HandlingLooking, "", now)
			}
			h.Service.quarantineInboxVisibility(context.Background(), visibilityTestConfig())
			if !it.VisibilityExcluded {
				t.Fatal("quarantine marker was not persisted on the item")
			}
			checkPolicyReleased(t, it, h.Service.inbox.userLang())
			if running && (it.Agent.MachineID != "" || it.Agent.SessionID != "" || it.Handling.MachineID != "" || it.Handling.SessionID != "") {
				t.Fatalf("quarantine left live handling session: agent=%+v handling=%+v", it.Agent, it.Handling)
			}
			before := len(conversationStarts(h.f))
			h.Service.startInboxAgents(context.Background(), InboxAgentConfig{Enabled: true})
			if got := len(conversationStarts(h.f)); got != before {
				t.Fatalf("quarantined item started %d conversations", got-before)
			}
		})
	}
	t.Run("queue pass", func(t *testing.T) {
		h := agentHub(t)
		h.enableTwin()
		setPrivateStale(h)
		it := putLarkVisibilityItem(h, "lark:synthetic-private:direct-queue", "synthetic-private", time.Now())
		it.Agent = &InboxAgent{State: AgentQueued}
		before := len(conversationStarts(h.f))
		h.Service.startInboxAgents(context.Background(), InboxAgentConfig{Enabled: true})
		if !it.VisibilityExcluded || len(conversationStarts(h.f)) != before {
			t.Fatalf("queue pass: excluded=%v starts=%d", it.VisibilityExcluded, len(conversationStarts(h.f))-before)
		}
		checkPolicyReleased(t, it, h.Service.inbox.userLang())
	})
}

func setPrivateVisibility(h *inboxHub) {
	h.setConfig(func(c *assistantwire.InboxConfig) { c.Visibility = visibilityTestConfig() })
}
func setPrivateStale(h *inboxHub) {
	setPrivateVisibility(h)
	h.cacheConfig(assistantwire.InboxConfig{})
}

func handledPrivateLarkHub(t *testing.T, reply string) (*inboxHub, *extensionLark, *InboxItem) {
	t.Helper()
	h, lark, it := handledHub(t)
	h.Service.inbox.mu.Lock()
	it.Source, it.Lark.FeedID = "lark", "synthetic-private"
	h.Service.inbox.mu.Unlock()
	if reply != "" {
		if _, err := suggestTool(t, h, `{"kind":"reply","text":"`+reply+`"}`); err != nil {
			t.Fatal(err)
		}
	}
	return h, lark, it
}

func assertConfirmBlockedNoSend(t *testing.T, h *inboxHub, lark *extensionLark, it *InboxItem, msg string) {
	t.Helper()
	if _, err := h.Service.actOnSuggestion(context.Background(), it.ID, suggestionReq{Version: 1, Action: suggestConfirm}, true); err == nil || len(lark.got) != 0 {
		t.Fatalf("%s: err=%v got=%+v", msg, err, lark.got)
	}
}

func TestInboxVisibilityQuarantineAndFreshConfigBlocksSuggestions(t *testing.T) {
	t.Run("quarantine", func(t *testing.T) {
		h, lark, it := handledPrivateLarkHub(t, "Synthetic reply before quarantine")
		setPrivateVisibility(h)
		h.Service.quarantineInboxVisibility(context.Background(), visibilityTestConfig())
		if currentSuggestion(it) == nil {
			t.Fatal("quarantine deleted the suggestion instead of retaining its audit")
		}
		assertConfirmBlockedNoSend(t, h, lark, it, "quarantined suggestion was confirmed")
		if _, err := suggestTool(t, h, `{"kind":"reply","text":"Synthetic replacement"}`); err == nil {
			t.Fatal("quarantined item accepted a new suggestion")
		}
	})
	t.Run("fresh suggest and confirm", func(t *testing.T) {
		h, lark, it := handledPrivateLarkHub(t, "Synthetic reply before visibility changes")
		setPrivateStale(h)
		g := currentSuggestion(it)
		assertConfirmBlockedNoSend(t, h, lark, it, "stale disabled cache confirmed a newly excluded reply")
		if currentSuggestion(it) != g {
			t.Fatal("fresh visibility denial consumed the suggestion")
		}
		if _, err := suggestTool(t, h, `{"kind":"reply","text":"Synthetic replacement through stale cache"}`); err == nil || len(lark.got) != 0 {
			t.Fatalf("stale disabled cache published reply or called sender: err=%v got=%+v", err, lark.got)
		}
	})
	t.Run("recheck after reservation save", func(t *testing.T) {
		h, lark, it := handledPrivateLarkHub(t, "Synthetic reply before visibility changes")
		h.Service.setStore(func() Store { return recoveryBeforeWrite(h.st, func() { setPrivateVisibility(h) }) })
		assertConfirmBlockedNoSend(t, h, lark, it, "reply was confirmed after its chat became excluded during persistence")
	})
	t.Run("final send fresh config", func(t *testing.T) {
		h, lark, it := handledPrivateLarkHub(t, "Synthetic reply before the final visibility gate")
		h.cacheConfig(assistantwire.InboxConfig{})
		setInboxConfigQueue(h, assistantwire.InboxConfig{}, assistantwire.InboxConfig{}, assistantwire.InboxConfig{}, assistantwire.InboxConfig{}, assistantwire.InboxConfig{Visibility: visibilityTestConfig()})
		assertConfirmBlockedNoSend(t, h, lark, it, "reply bypassed the final fresh visibility gate")
	})
	t.Run("quarantine keeps sent audit", func(t *testing.T) {
		h, lark, it := handledPrivateLarkHub(t, "Synthetic already-sent reply")
		if _, err := h.Service.actOnSuggestion(context.Background(), it.ID, suggestionReq{Version: 1, Action: suggestConfirm}, true); err != nil {
			t.Fatal(err)
		}
		a := suggestionAttempt(it, 1)
		if len(lark.got) != 1 || a == nil || a.Status != suggestionSent {
			t.Fatalf("test setup: sent=%d attempt=%+v", len(lark.got), a)
		}
		text, proposal := a.Text, a.Proposal
		h.Service.quarantineInboxVisibility(context.Background(), visibilityTestConfig())
		h.Service.quarantineInboxVisibility(context.Background(), visibilityTestConfig())
		if !it.VisibilityExcluded || len(it.SuggestionAttempts) != 1 || a.Status != suggestionSent || a.Text != text || a.Proposal != proposal || len(lark.got) != 1 {
			t.Fatalf("sent audit or resend changed during quarantine: attempts=%+v sent=%+v", it.SuggestionAttempts, lark.got)
		}
	})
	t.Run("handed suggestion fresh config", func(t *testing.T) {
		h, _, it := handoffHub(t)
		handOff(t, h, it)
		h.Service.inbox.mu.Lock()
		it.Source, it.Lark.FeedID = "lark", "synthetic-private"
		h.Service.inbox.mu.Unlock()
		setPrivateStale(h)
		if _, err := mainSuggest(h, "m1", `{"item":"lark:f1:100","kind":"agent","text":"Inspect the synthetic private request"}`); err == nil || currentSuggestion(it) != nil {
			t.Fatalf("handed-off suggestion bypassed fresh visibility: err=%v sug=%+v", err, currentSuggestion(it))
		}
	})
}

func TestInboxVisibilityFreshNonReplySuggestion(t *testing.T) {
	t.Run("before association", func(t *testing.T) {
		h, _, it := handledPrivateLarkHub(t, "")
		setPrivateStale(h)
		if _, err := suggestTool(t, h, `{"kind":"conclusion","text":"Synthetic private conclusion","outcome":"fyi"}`); err == nil || currentSuggestion(it) != nil {
			t.Fatalf("stale disabled cache published conclusion: err=%v sug=%+v", err, currentSuggestion(it))
		}
	})
	t.Run("after association wait", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h, oldWait := agentHub(t), inboxDraftWait
			inboxDraftWait = time.Second
			t.Cleanup(func() { inboxDraftWait = oldWait })
			setInboxConfigQueue(h, assistantwire.InboxConfig{}, assistantwire.InboxConfig{Visibility: visibilityTestConfig()})
			it := putLarkVisibilityItem(h, "lark:visibility-association-wait", "synthetic-private", time.Now())
			it.Agent = &InboxAgent{State: AgentRunning, Task: "synthetic-task"}
			h.Service.inbox.waitHook = func() {
				h.Service.inbox.mu.Lock()
				it.Agent.SessionID = "session-visibility-association"
				h.Service.inbox.mu.Unlock()
			}
			if _, _, err := h.Service.suggest(context.Background(), "session-visibility-association", suggestIn{Kind: SuggestConclusion, Text: "Delayed private conclusion", Outcome: "fyi"}); err == nil || currentSuggestion(it) != nil {
				t.Fatalf("conclusion used pre-wait visibility: err=%v sug=%+v", err, currentSuggestion(it))
			}
		})
	})
}

func TestInboxVisibilityAgentUsesFreshConfig(t *testing.T) {
	for _, handed := range []bool{true, false} {
		t.Run(map[bool]string{true: "handed off", false: "normal"}[handed], func(t *testing.T) {
			h := agentHub(t)
			h.setConfig(func(c *assistantwire.InboxConfig) { c.Agent.Enabled, c.Visibility = true, visibilityTestConfig() })
			h.cacheConfig(assistantwire.InboxConfig{})
			it := disabledTwinItem(h, "visibility-agent", HandlingDone, AgentSkipped, "parent-session")
			it.Source, it.Lark = "lark", &InboxLark{FeedID: "synthetic-private", IsGroup: true}
			g := &InboxSuggestion{Version: 1, Kind: SuggestAgent, Text: "Inspect the synthetic private request", At: time.Now(), MachineID: "server"}
			var err error
			if handed {
				_, err = h.Service.confirmHandedAgent(context.Background(), it, g, g.Text, false, nil, nil, SessionRef{MachineID: "server", SessionID: "handoff-session"}, "Synthetic")
			} else {
				_, err = h.Service.confirmAgent(context.Background(), it, g, g.Text, false, nil, nil)
			}
			h.f.mu.Lock()
			starts := len(h.f.starts)
			h.f.mu.Unlock()
			if err == nil || starts != 0 {
				t.Fatalf("fresh visibility agent: err=%v starts=%d", err, starts)
			}
		})
	}
}

func setupVisibilityConnectorTools(t *testing.T, h *inboxHub, it *InboxItem, ext ExtensionTools, vis *assistantwire.InboxVisibilityConfig, tools ...string) {
	t.Helper()
	h.Service.SetExtensions(ext)
	h.setConfig(func(c *assistantwire.InboxConfig) {
		c.Agent.ReadProfile, c.Agent.ConnectorTools, c.Visibility = "source_only", tools, vis
	})
	h.Service.originSet(t.Context(), "server", "s1", OriginInbox, it.ID, "")
}

func callVisibilityTool(t *testing.T, h *inboxHub, name, args string) proto.ToolResult {
	return h.Service.mcpCallWithOrigin(t.Context(), "server", "s1", name, json.RawMessage(args), true, OriginInbox)
}

func TestInboxVisibilityToolVetoBeforeConnectorCall(t *testing.T) {
	h, _, it := handledHub(t)
	ext := &policyExtensions{read: map[string]bool{"lark_messages": true, "lark_search": true}}
	setupVisibilityConnectorTools(t, h, it, ext, visibilityTestConfig(), "lark_messages", "lark_search")
	for _, call := range [][2]string{
		{"lark_messages", `{"chat_id":"synthetic-private"}`},
		{"lark_messages", `{"thread":"synthetic-unverifiable-thread"}`},
		{"lark_search", `{"query":"synthetic"}`},
	} {
		if res := callVisibilityTool(t, h, call[0], call[1]); !res.IsError {
			t.Errorf("visibility allowed %s %s: %+v", call[0], call[1], res)
		}
	}
	if len(ext.calls) != 0 {
		t.Fatalf("visibility vetoes reached the connector: %v", ext.calls)
	}
	if res := callVisibilityTool(t, h, "lark_messages", `{"chat_id":"synthetic-work-dm"}`); res.IsError || len(ext.calls) != 1 {
		t.Fatalf("unlisted work DM did not retain its read path: %+v, calls=%v", res, ext.calls)
	}
	h.cacheConfig(assistantwire.InboxConfig{})
	if res := callVisibilityTool(t, h, "lark_messages", `{"chat_id":"synthetic-private"}`); !res.IsError || len(ext.calls) != 1 {
		t.Fatalf("tool veto used stale display cache: %+v, calls=%v", res, ext.calls)
	}
}

func inboxHubWithModel(t *testing.T, reply string) (*inboxHub, func() []capturedCall) {
	t.Helper()
	h := newInboxHub(t)
	model, calls := captureModel(t, reply)
	h.in.setModel(model)
	return h, calls
}

func TestInboxVisibilityTriageAndReplyVetoBeforeModel(t *testing.T) {
	for _, stored := range []bool{false, true} {
		t.Run("triage/"+map[bool]string{false: "new", true: "stored"}[stored], func(t *testing.T) {
			h, calls := inboxHubWithModel(t, `{"tier":"fyi","summary":"should not be used","reason":"should not be used"}`)
			setPrivateVisibility(h)
			it := putLarkVisibilityItem(h, "lark:synthetic-private:triage", "synthetic-private", time.Now())
			it.Context, it.TriagedAt = "SECRET-PRIVATE-TRIAGE", ""
			if stored {
				if w := h.Service.triage(t.Context(), it); w != nil {
					t.Fatal("excluded stored item produced a triage write")
				}
			} else {
				delete(h.Service.inbox.items, it.ID)
				batch := newInboxBatch()
				batch.from[it.ID], batch.read["lark"] = "lark", "Synthetic Lark"
				h.Service.admit(t.Context(), batch, []*InboxItem{it})
			}
			if !it.VisibilityExcluded || it.Tier != TierAction || len(calls()) != 0 {
				t.Fatalf("excluded triage: excluded=%v tier=%q calls=%d", it.VisibilityExcluded, it.Tier, len(calls()))
			}
		})
	}
	for _, persistent := range []bool{false, true} {
		t.Run("classifier/"+map[bool]string{false: "config", true: "marker"}[persistent], func(t *testing.T) {
			h, calls := inboxHubWithModel(t, `{"category":"ordinary_coordination"}`)
			policy := legacyReplyPolicyTestConfig()
			h.setConfig(func(c *assistantwire.InboxConfig) {
				c.ReplyPolicy = policy
				if !persistent {
					c.Visibility = visibilityTestConfig()
				}
			})
			it := putLarkVisibilityItem(h, "lark:synthetic-private:classifier", "synthetic-private", time.Now())
			it.Context, it.VisibilityExcluded = "SECRET-PRIVATE-CLASSIFIER", persistent
			h.Service.classifyInboxReplyPolicies(t.Context(), policy)
			if !it.VisibilityExcluded || it.ReplyCategory != "" || len(calls()) != 0 {
				t.Fatalf("excluded classifier: excluded=%v cat=%q calls=%d", it.VisibilityExcluded, it.ReplyCategory, len(calls()))
			}
		})
	}
	t.Run("folder", func(t *testing.T) {
		h, calls := inboxHubWithModel(t, `{"folders":{}}`)
		setPrivateVisibility(h)
		it := putLarkVisibilityItem(h, "lark:synthetic-private:folder", "synthetic-private", time.Now())
		it.Preview, it.FolderOf = "SECRET-PRIVATE-FOLDER", ""
		if err := h.Service.fileBatch(t.Context(), []*InboxItem{it}); err != nil || !it.VisibilityExcluded || len(calls()) != 0 {
			t.Fatalf("folder pass: err=%v excluded=%v calls=%d", err, it.VisibilityExcluded, len(calls()))
		}
	})
	t.Run("pending delivery", func(t *testing.T) {
		h, _, it := handledPrivateLarkHub(t, "")
		h.Service.originSet(t.Context(), "server", "s1", OriginInbox, it.ID, "")
		h.Service.inbox.mu.Lock()
		h.Service.inbox.tell(it, inboxNote{Name: prompts.NoteNewMessages, Context: "SECRET-PRIVATE-PENDING"}, true, time.Now())
		h.Service.inbox.mu.Unlock()
		setPrivateStale(h)
		h.Service.deliverNotes(t.Context(), it)
		h.f.mu.Lock()
		sent := len(h.f.agentSent)
		h.f.mu.Unlock()
		if sent != 0 || !it.VisibilityExcluded || it.Agent.SessionID != "" {
			t.Fatalf("fresh delivery veto: sent=%d excluded=%v agent=%+v", sent, it.VisibilityExcluded, it.Agent)
		}
	})
}

type visibilityPreflightExtensions struct {
	*policyExtensions
	tools map[string]bool
}

func (e *visibilityPreflightExtensions) InboxVisibilityPreflight(name string) bool {
	return e.tools[name]
}

func TestInboxVisibilityMixedThreadAndAtMeVetoBeforeConnectorCall(t *testing.T) {
	h, _, it := handledHub(t)
	ext := &policyExtensions{read: map[string]bool{"lark_messages": true, "lark_chats": true}}
	setupVisibilityConnectorTools(t, h, it, ext, visibilityTestConfig(), "lark_messages", "lark_chats")
	for _, call := range [][2]string{
		{"lark_messages", `{"chat_id":"synthetic-allowed-group","thread":"synthetic-private-thread"}`},
		{"lark_chats", `{"filter":"at_me"}`}, {"lark_chats", `{"filter":"recent"}`},
	} {
		if res := callVisibilityTool(t, h, call[0], call[1]); !res.IsError {
			t.Errorf("visibility allowed %s %s: %+v", call[0], call[1], res)
		}
	}
	if len(ext.calls) != 0 {
		t.Fatalf("mixed-thread or at_me veto reached connector: %v", ext.calls)
	}
	if res := callVisibilityTool(t, h, "lark_messages", `{"chat_id":"synthetic-allowed-group"}`); res.IsError || len(ext.calls) != 1 {
		t.Fatalf("ordinary metadata read lark_messages: %+v calls=%v", res, ext.calls)
	}
}

func TestInboxVisibilityDirectToolsRequireProviderPreflight(t *testing.T) {
	for _, capable := range []bool{false, true} {
		t.Run(map[bool]string{false: "older provider fails closed", true: "declared preflight allows provider check"}[capable], func(t *testing.T) {
			h, _, it := handledHub(t)
			base := &policyExtensions{
				read:    map[string]bool{"lark_messages": true, "lark_chats": true},
				results: map[string]proto.ToolResult{"lark_chats": proto.TextResult(`{"chats":[],"total":0}`, false)},
			}
			ext := &visibilityPreflightExtensions{policyExtensions: base, tools: map[string]bool{"lark_messages": capable, "lark_chats": capable}}
			setupVisibilityConnectorTools(t, h, it, ext, &assistantwire.InboxVisibilityConfig{Sources: []string{"lark"}, DirectChats: true}, "lark_messages", "lark_chats")
			for _, call := range [][2]string{{"lark_messages", `{"chat_id":"synthetic-unlisted-chat"}`}, {"lark_chats", `{"filter":"recent"}`}} {
				if res := callVisibilityTool(t, h, call[0], call[1]); res.IsError == capable {
					t.Errorf("capable=%v: %s returned %+v", capable, call[0], res)
				}
			}
			wantCalls := map[bool]int{false: 0, true: 2}[capable]
			if len(base.calls) != wantCalls {
				t.Fatalf("capable=%v: connector calls = %v, want %d", capable, base.calls, wantCalls)
			}
			res := callVisibilityTool(t, h, "lark_chats", `{"filter":"at_me"}`)
			if capable {
				wantCalls++
			}
			if res.IsError == capable || len(base.calls) != wantCalls {
				t.Fatalf("capable=%v at_me: res=%+v calls=%v want=%d", capable, res, base.calls, wantCalls)
			}
			h.setConfig(func(c *assistantwire.InboxConfig) { c.Visibility = nil })
			if res := callVisibilityTool(t, h, "lark_chats", `{"filter":"at_me"}`); res.IsError || len(base.calls) != wantCalls+1 {
				t.Fatalf("capable=%v empty visibility at_me: %+v calls=%v", capable, res, base.calls)
			}
		})
	}
}

func TestInboxVisibilityDraftVetoBeforeModel(t *testing.T) {
	for _, persistent := range []bool{false, true} {
		t.Run(map[bool]string{false: "current configuration", true: "persistent marker"}[persistent], func(t *testing.T) {
			h, calls := inboxHubWithModel(t, "Synthetic draft")
			if !persistent {
				setPrivateVisibility(h)
			}
			it := putLarkVisibilityItem(h, "lark:synthetic-private:draft", "synthetic-private", time.Now())
			it.Context, it.VisibilityExcluded = "SECRET-PRIVATE-DRAFT", persistent
			if _, err := h.Service.draftReply(t.Context(), it.ID, ""); err == nil || len(calls()) != 0 {
				t.Fatalf("excluded draft: err=%v calls=%d", err, len(calls()))
			}
		})
	}
	t.Run("allowed item keeps drafting", func(t *testing.T) {
		h, calls := inboxHubWithModel(t, "Synthetic draft")
		setPrivateVisibility(h)
		it := putLarkVisibilityItem(h, "lark:synthetic-allowed:draft", "synthetic-allowed", time.Now())
		it.Context = "ORDINARY-DRAFT-CONTEXT"
		text, err := h.Service.draftReply(t.Context(), it.ID, "")
		if got := calls(); err != nil || text != "Synthetic draft" || len(got) != 1 || !strings.Contains(got[0].User, "ORDINARY-DRAFT-CONTEXT") {
			t.Fatalf("allowed draft: text=%q err=%v calls=%+v", text, err, got)
		}
	})
}

func TestInboxVisibilityFolderExamplesVetoBeforeModel(t *testing.T) {
	h, calls := inboxHubWithModel(t, `{"folders":{}}`)
	setPrivateVisibility(h)
	addEx := func(id, chat, title, sender string, persistent bool) {
		it := putLarkVisibilityItem(h, id, chat, time.Now())
		it.Title, it.Sender, it.Folder, it.FolderBy, it.VisibilityExcluded = title, sender, "work", FolderByUser, persistent
	}
	addEx("lark:synthetic-private:folder-current", "synthetic-private", "SECRET-CURRENT-TITLE", "SECRET-CURRENT-SENDER", false)
	addEx("lark:synthetic-other:folder-persistent", "synthetic-other", "SECRET-PERSISTENT-TITLE", "SECRET-PERSISTENT-SENDER", true)
	addEx("lark:synthetic-allowed:folder-example", "synthetic-allowed", "ORDINARY-EXAMPLE", "Ordinary Sender", false)
	target := putLarkVisibilityItem(h, "lark:synthetic-allowed:folder-target", "synthetic-allowed", time.Now())
	target.Title = "ORDINARY-TARGET"
	if err := h.Service.fileBatch(t.Context(), []*InboxItem{target}); err != nil || len(calls()) != 1 {
		t.Fatalf("folder classification: err=%v calls=%d", err, len(calls()))
	}
	prompt := calls()[0].System + "\n" + calls()[0].User
	for _, secret := range []string{"SECRET-CURRENT-TITLE", "SECRET-CURRENT-SENDER", "SECRET-PERSISTENT-TITLE", "SECRET-PERSISTENT-SENDER"} {
		if strings.Contains(prompt, secret) {
			t.Errorf("excluded manual example reached folder model: %s", secret)
		}
	}
	if !strings.Contains(prompt, "ORDINARY-EXAMPLE") || !strings.Contains(prompt, "ORDINARY-TARGET") {
		t.Fatalf("allowed example or target missing from folder classification: %s", prompt)
	}
}

func TestInboxVisibilityRejectedHandoffVetoBeforeModel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, _, it := handoffHub(t)
		handOff(t, h, it)
		if _, err := mainSuggest(h, "m1", `{"item":"lark:f1:100","kind":"agent","text":"SECRET-HANDOFF-SUGGESTION"}`); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		it.Source, it.Lark.FeedID, it.Title = "lark", "synthetic-private", "SECRET-HANDOFF-TITLE"
		cfg := assistantwire.InboxConfig{Visibility: visibilityTestConfig()}
		fresh := make(chan struct{})
		var once sync.Once
		h.in.mu.Lock()
		h.in.cfg, h.in.configHook = cfg, func() { once.Do(func() { close(fresh) }) }
		h.in.mu.Unlock()
		h.cacheConfig(cfg)
		if _, err := h.Service.actOnSuggestion(t.Context(), it.ID, suggestionReq{Version: 1, Action: suggestReject}, true); err != nil {
			t.Fatal(err)
		}
		recvWithin(t, fresh, 3*time.Second, "the rejected handoff notice never re-read fresh visibility")
		synctest.Wait()
		if notes := strings.Join(notesOf(h.f, "m1"), "\n"); strings.Contains(notes, "SECRET-HANDOFF-SUGGESTION") || strings.Contains(notes, "SECRET-HANDOFF-TITLE") {
			t.Fatalf("fresh visibility did not stop rejected handoff notice: %s", notes)
		}
	})
}

func TestInboxVisibilityRechecksEachQueuedAgentStart(t *testing.T) {
	for _, excludeSecond := range []bool{false, true} {
		t.Run(map[bool]string{false: "unchanged policy allows both", true: "changed policy vetoes the later job"}[excludeSecond], func(t *testing.T) {
			h := agentHub(t)
			h.enableTwin()
			now := time.Now()
			first := putLarkVisibilityItem(h, "lark:synthetic-group:first", "synthetic-group", now)
			first.Agent = &InboxAgent{State: AgentQueued, Task: "Ordinary first task"}
			second := putLarkVisibilityItem(h, "lark:synthetic-private:second", "synthetic-private", now.Add(-time.Minute))
			second.Context, second.Agent = "SECRET-QUEUED-PRIVATE", &InboxAgent{State: AgentQueued, Task: "SECRET-QUEUED-PRIVATE"}
			changed := false
			h.f.mu.Lock()
			h.f.onAssistantSend = func(_ *fakeHub, _ map[string]any) {
				if excludeSecond && !changed {
					changed = true
					setPrivateVisibility(h)
				}
			}
			h.f.mu.Unlock()
			h.Service.startInboxAgents(context.Background(), InboxAgentConfig{Enabled: true, Concurrency: 2})
			h.f.mu.Lock()
			h.f.onAssistantSend = nil
			h.f.mu.Unlock()
			starts, wantStarts := conversationStarts(h.f), map[bool]int{false: 2, true: 1}[excludeSecond]
			if len(starts) != wantStarts || excludeSecond != (second.VisibilityExcluded && second.Agent.SessionID == "") {
				t.Fatalf("excludeSecond=%v: starts=%d want=%d excluded=%v agent=%+v", excludeSecond, len(starts), wantStarts, second.VisibilityExcluded, second.Agent)
			}
			for _, start := range starts {
				if text, _ := start["text"].(string); excludeSecond && strings.Contains(text, "SECRET-QUEUED-PRIVATE") {
					t.Fatalf("later queued private context reached Agent start: %s", text)
				}
			}
		})
	}
}

func visibilityStartItem(h *inboxHub, id, chat string) *InboxItem {
	it := putLarkVisibilityItem(h, id, chat, time.Now())
	it.Lark.IsGroup, it.Agent = chat == "synthetic-group", &InboxAgent{State: AgentRunning, ProcessingTurn: "review12-turn"}
	return it
}

func attachPrivateMember(h *inboxHub, survivor *InboxItem, id string) {
	member := putLarkVisibilityItem(h, id, "synthetic-private", time.Now().Add(-time.Minute))
	member.MergedInto = survivor.ID
	survivor.MergedFrom = []InboxMergeRef{{ID: member.ID, Source: member.Source}}
}

func TestInboxVisibilityAgentStartFreshVisibility(t *testing.T) {
	for _, tc := range []struct {
		name, id, chat, readProfile, prompt string
		merged, allow                       bool
		vis                                 *assistantwire.InboxVisibilityConfig
	}{
		{"item", "lark:review12-start-direct", "synthetic-private", "", "SECRET-FINAL-START", false, false, visibilityTestConfig()},
		{"merged member", "lark:review12-start-survivor", "synthetic-group", "", "SECRET-FINAL-START", true, false, visibilityTestConfig()},
		{"read profile", "lark:review12-start-profile", "synthetic-group", "source_only", "SECRET-KB-CONTEXT", false, false, nil},
		{"unchanged control", "lark:review12-start-control", "synthetic-group", "", "SYNTHETIC-START-CONTROL", false, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, cfg := agentHub(t), InboxAgentConfig{Enabled: true}
			it := visibilityStartItem(h, tc.id, tc.chat)
			if tc.merged {
				attachPrivateMember(h, it, "lark:review12-start-member")
			}
			fresh := assistantwire.InboxConfig{Agent: cfg, Visibility: tc.vis}
			fresh.Agent.ReadProfile = tc.readProfile
			setInboxConfigQueue(h, fresh)
			before := len(conversationStarts(h.f))
			_, _, err := h.Service.startInboxAgentAuthorized(context.Background(), cfg, it, tc.prompt, replyPolicyContentVersion(it), "review12-turn")
			if tc.allow {
				if starts := conversationStarts(h.f); err != nil || len(starts) != before+1 || !strings.Contains(starts[len(starts)-1]["text"].(string), tc.prompt) {
					t.Fatalf("positive control: err=%v starts=%+v", err, starts)
				}
			} else if !errors.Is(err, errInboxStartAuthorization) || len(conversationStarts(h.f)) != before {
				t.Fatalf("%s: err=%v starts=%d", tc.name, err, len(conversationStarts(h.f))-before)
			}
		})
	}
}

func TestInboxVisibilityMergeUndoRetainsContributorVisibility(t *testing.T) {
	h := muteHub(t)
	now := time.Now()
	survivor := putLarkVisibilityItem(h, "lark:review12-undo-survivor", "synthetic-group", now)
	survivor.Lark.IsGroup, survivor.Context = true, "SYNTHETIC-GROUP-CONTEXT"
	member := putLarkVisibilityItem(h, "lark:review12-undo-member", "synthetic-private", now.Add(-time.Minute))
	member.Context = "SECRET-UNDO-PRIVATE-CONTEXT"
	h.Service.inbox.mu.Lock()
	merged, _ := h.Service.inbox.merge([]*InboxItem{member, survivor}, now)
	h.Service.inbox.unmerge(merged, now.Add(time.Second))
	excluded := inboxVisibilityWithMembersExcludedLocked(&h.Service.inbox, merged, visibilityTestConfig())
	ordinaryAllowed := !inboxVisibilityWithMembersExcludedLocked(&h.Service.inbox, merged, &assistantwire.InboxVisibilityConfig{Sources: []string{"lark"}, Chats: []string{"another-synthetic-chat"}})
	h.Service.inbox.mu.Unlock()
	if !strings.Contains(merged.Context, member.Context) || !excluded || !ordinaryAllowed {
		t.Fatalf("undo visibility: hasMember=%v excluded=%v ordinaryAllowed=%v", strings.Contains(merged.Context, member.Context), excluded, ordinaryAllowed)
	}
}

func visibilityDraftAuthorization(it *InboxItem, text string, policy *assistantwire.InboxReplyPolicyConfig, applied bool) onDemandDraftAuthorization {
	it.Agent = &InboxAgent{State: AgentDrafted, Draft: text}
	if applied {
		it.ReplyCategory, it.ReplyMode, it.ReplyClassifiedOf, it.ReplyPolicyRev = "ordinary_coordination", ReplyRouteOwnerDraft, replyPolicyContentVersion(it), policy.Revision
	}
	return onDemandDraftAuthorization{before: itemState(it), policy: policy, applied: applied}
}

func TestInboxVisibilityDraftPublicationLegacyFreshVisibility(t *testing.T) {
	for _, mergedMember := range []bool{false, true} {
		t.Run(map[bool]string{false: "item", true: "merged member"}[mergedMember], func(t *testing.T) {
			h, _, it := handledHub(t)
			it.Source, it.Lark = "lark", &InboxLark{FeedID: "synthetic-private", IsGroup: false}
			if mergedMember {
				it.Lark = &InboxLark{FeedID: "synthetic-group", IsGroup: true}
				attachPrivateMember(h, it, "lark:review12-draft-member")
			}
			authorization := visibilityDraftAuthorization(it, "SYNTHETIC-LEGACY-DRAFT", nil, false)
			setInboxConfigQueue(h, assistantwire.InboxConfig{Visibility: visibilityTestConfig()})
			if got, err := h.Service.finishOnDemandDraft(context.Background(), it.ID, "SYNTHETIC-LEGACY-DRAFT", authorization, nil); !errors.Is(err, errCannotReply) || currentSuggestion(it) != nil {
				t.Fatalf("legacy draft publication visibility: err=%v text=%q sug=%+v", err, got, currentSuggestion(it))
			}
		})
	}
}

func TestInboxVisibilityDraftPublicationPolicyFreshVisibility(t *testing.T) {
	for _, excluded := range []bool{false, true} {
		t.Run(map[bool]string{false: "unchanged visibility control", true: "newly excluded"}[excluded], func(t *testing.T) {
			h, _, it := handledHub(t)
			it.Source, it.Lark = "lark", &InboxLark{FeedID: "synthetic-group", IsGroup: true}
			visibility := &assistantwire.InboxVisibilityConfig{Sources: []string{"lark"}, Chats: []string{"another-synthetic-chat"}}
			if excluded {
				it.Lark.FeedID, it.Lark.IsGroup, visibility = "synthetic-private", false, visibilityTestConfig()
			}
			policy := legacyReplyPolicyTestConfig()
			authorization := visibilityDraftAuthorization(it, "SYNTHETIC-POLICY-DRAFT", policy, true)
			authorization.card.ID, authorization.card.Version = "tc_00000000000000f7", 1
			setInboxConfigQueue(h, assistantwire.InboxConfig{ReplyPolicy: policy, Visibility: visibility})
			if got, err := h.Service.finishOnDemandDraft(context.Background(), it.ID, "SYNTHETIC-POLICY-DRAFT", authorization, nil); excluded && (!errors.Is(err, errCannotReply) || currentSuggestion(it) != nil) {
				t.Errorf("policy draft visibility: err=%v text=%q sug=%+v", err, got, currentSuggestion(it))
			} else if !excluded && (err != nil || got != "SYNTHETIC-POLICY-DRAFT" || currentSuggestion(it) == nil || currentSuggestion(it).ToneCard != authorization.card) {
				t.Fatalf("unchanged policy draft control: text %q, err %v, sug %+v", got, err, currentSuggestion(it))
			}
		})
	}
}

func TestInboxVisibilityTodoAndConclusionConfirmationFreshConfig(t *testing.T) {
	for _, kind := range []string{SuggestTodo, SuggestConclusion} {
		for _, change := range []string{"unchanged", "new exclusion", "configuration failure"} {
			t.Run(kind+"/"+change, func(t *testing.T) {
				h, _, it := handledPrivateLarkHub(t, "")
				g := &InboxSuggestion{Version: 1, Kind: kind, Text: "SYNTHETIC-NON-REPLY-ACTION", Due: "2026-11-16", At: time.Now()}
				it.Suggestion = g
				switch change {
				case "new exclusion":
					setPrivateStale(h)
				case "configuration failure":
					h.setConfig(func(c *assistantwire.InboxConfig) {
						c.Visibility = &assistantwire.InboxVisibilityConfig{Sources: []string{"lark"}, Chats: []string{"another-private"}}
					})
					h.cacheConfig(h.Service.inboxConfig(context.Background()))
					h.in.mu.Lock()
					h.in.configErr = errors.New("synthetic visibility configuration outage")
					h.in.mu.Unlock()
				}
				_, err := h.Service.actOnSuggestion(context.Background(), it.ID, suggestionReq{Version: 1, Action: suggestConfirm}, true)
				if change != "unchanged" && (!errors.Is(err, errCannotReply) || currentSuggestion(it) != g || it.DoneAt != nil) {
					t.Errorf("%s/%s: err=%v sug=%v done=%v", kind, change, err, currentSuggestion(it) == g, it.DoneAt)
				} else if change == "unchanged" && (err != nil || currentSuggestion(it) != nil) {
					t.Fatalf("%s unchanged control: err=%v sug=%+v", kind, err, currentSuggestion(it))
				}
			})
		}
	}
}

func TestInboxVisibilityAmbiguousChatIdentifiersFailClosed(t *testing.T) {
	chat := func(id string) connector.Tag { return connector.Tag{Key: connector.TagChat, Value: id} }
	newItem := func(tags ...connector.Tag) *InboxItem {
		return &InboxItem{Source: "example", Kind: "group", Connector: &InboxConnector{Tags: tags}}
	}
	cfg := &assistantwire.InboxVisibilityConfig{Sources: []string{"example"}, Chats: []string{"synthetic-private"}}
	for _, tc := range []struct {
		name string
		item *InboxItem
		cfg  *assistantwire.InboxVisibilityConfig
		want bool
	}{
		{"allowed then excluded", newItem(chat("synthetic-allowed"), chat("synthetic-private")), cfg, true}, {"allowed then empty", newItem(chat("synthetic-allowed"), chat(" \t ")), cfg, true},
		{"empty then allowed", newItem(chat(" \t "), chat("synthetic-allowed")), cfg, true}, {"excluded then allowed", newItem(chat("synthetic-private"), chat("synthetic-allowed")), cfg, true},
		{"conflicting unlisted ids", newItem(chat("synthetic-one"), chat("synthetic-two")), cfg, true}, {"whitespace only id", newItem(chat(" \t ")), cfg, true},
		{"whitespace around excluded id", newItem(chat(" synthetic-private ")), cfg, true}, {"duplicate normalized allowed id", newItem(chat("synthetic-allowed"), chat(" synthetic-allowed ")), cfg, false},
		{"conflict with controls off", newItem(chat("synthetic-one"), chat("synthetic-two")), &assistantwire.InboxVisibilityConfig{Sources: []string{"example"}}, false},
		{"whitespace Lark id", &InboxItem{Source: "lark", Lark: &InboxLark{FeedID: " \t "}}, &assistantwire.InboxVisibilityConfig{Sources: []string{"lark"}, Chats: []string{"synthetic-private"}}, true},
	} {
		if got := inboxVisibilityMatch(tc.item, tc.cfg); got != tc.want {
			t.Errorf("%s: inboxVisibilityMatch() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestRV33462AIVisibleListMatchesTheModelGate(t *testing.T) {
	h, now := agentHub(t), time.Now()
	h.setConfig(func(c *assistantwire.InboxConfig) {
		c.Visibility = &assistantwire.InboxVisibilityConfig{Sources: []string{"acme"}, Chats: []string{"synthetic-private"}}
	})
	hidden, shown, done := actionItem("acme:rv-unsupported", now), actionItem("lark:f1:rv-ok", now), actionItem("lark:f1:rv-done", now)
	hidden.Source, hidden.Lark, hidden.Kind, hidden.Title, hidden.Context = "acme", nil, KindGroup, "SECRET-UNSUPPORTED-PROVIDER", "SECRET-UNSUPPORTED-PROVIDER body"
	hidden.Connector = &InboxConnector{Thread: "opaque", Tags: []connector.Tag{{Key: connector.TagChat, Value: "synthetic-allowed"}}}
	shown.Source, done.Source, done.DoneAt = "lark", "lark", &now
	done.Chain = []InboxChainEntry{{Kind: ChainConcluded, At: now.Add(-time.Minute), Text: "first"}, {Kind: ChainConcluded, At: now, Text: "last"}}
	h.putItems(hidden, shown, done)
	if code, all := inboxCall(t, h.routes(), "GET", "/api/v1/inbox?sources=all&folded=omit&chain=last", ""); code != http.StatusOK {
		t.Fatalf("owner list: %d", code)
	} else if raw, _ := json.Marshal(all["items"]); !strings.Contains(string(raw), hidden.ID) || all["ai_visible"] != nil {
		t.Fatalf("control: owner list missing item or unexpected ai_visible=%v: %s", all["ai_visible"], raw)
	}
	code, out := inboxCall(t, h.routes(), "GET", "/api/v1/inbox?sources=all&folded=omit&chain=last&ai_visible=1", "")
	raw, _ := json.Marshal(out["items"])
	listed := string(raw)
	if code != http.StatusOK || out["ai_visible"] != true || !strings.Contains(listed, shown.ID) || !strings.Contains(listed, `"chain_count":2`) {
		t.Fatalf("ai_visible list mismatch: %d %v %s", code, out["ai_visible"], listed)
	}
	if allowed, err := h.Service.inboxVisibilityModelAllowed(t.Context(), hidden); err != nil || allowed || strings.Contains(listed, hidden.ID) || strings.Contains(listed, "SECRET-UNSUPPORTED-PROVIDER") {
		t.Fatalf("ai_visible/model gate leaked hidden item: allowed=%v err=%v listed=%s", allowed, err, listed)
	}
	if !(&pending{ix: proto.Interaction{ID: "ix_m1", Kind: proto.IxQuestion, DecisionClass: proto.DecisionOutward}}).displayInteraction().OwnerOnly ||
		(&pending{ix: proto.Interaction{ID: "ix_m1_ok", Kind: proto.IxQuestion}}).displayInteraction().OwnerOnly {
		t.Fatal("displayInteraction OwnerOnly mismatch")
	}
}

func TestRV33462VoiceDraftPublishesOnlyAConfirmCardPG(t *testing.T) {
	database, f, in := todoTestDB(t), newFakeHub().withMachine(), newFakeInbox()
	f.inbox = in
	s := New(Options{Hub: f, Store: func() Store { return database }, Logf: testLogf(t)})
	in.svc = s
	setModel(t, s, purposeTriage, ModelBinding{Provider: "legacy.triage"})
	setModel(t, s, models.PurposeTranslate, ModelBinding{Provider: "legacy.kb"})
	h, rc, now := &inboxHub{Service: s, f: f, in: in}, &replierConnector{}, time.Now()
	h.Service.inbox.init()
	if err := h.Service.inboxReady(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.addConnector(rc, false)
	h.in.mu.Lock()
	h.in.models[purposeDraft] = fakeModel(t, "Thanks, I will review the schema freeze before 3pm.")
	h.in.mu.Unlock()
	sfx := now.Format("150405.000000")
	it, excluded := actionItem("example:rv-draft-"+sfx, now), actionItem("example:rv-excluded-"+sfx, now)
	it.Source, it.Lark, it.Connector = "example", nil, &InboxConnector{Thread: "example-org/example-repo#7", CanReply: true}
	excluded.Source, excluded.Lark, excluded.VisibilityExcluded, excluded.Connector = "example", nil, true, &InboxConnector{Thread: "example-org/example-repo#8", CanReply: true}
	h.putItems(it, excluded)
	h.Service.saveInbox(t.Context(), []*InboxItem{it, excluded})
	storedOf := func(id string) (found *InboxItem) {
		if err := database.InboxItems(context.Background(), time.Time{}, func(raw []byte) error {
			var row InboxItem
			if json.Unmarshal(raw, &row) == nil && row.ID == id {
				found = &row
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return found
	}
	code, out := inboxCall(t, h.routes(), "POST", "/api/v1/inbox/"+it.ID+"/draft", `{"instruction":"say I will review before 3pm","publish_suggestion":true}`)
	ver, _ := out["suggestion_version"].(float64)
	rc.mu.Lock()
	h.in.mu.Lock()
	sent, inboxSent := len(rc.got), len(h.in.sent)
	h.in.mu.Unlock()
	rc.mu.Unlock()
	if st := storedOf(it.ID); code != http.StatusOK || out["text"] == "" || ver <= 0 || sent != 0 || inboxSent != 0 ||
		st == nil || currentSuggestion(st) == nil || currentSuggestion(st).Kind != SuggestReply ||
		currentSuggestion(st).Version != int(ver) || currentSuggestion(st).ReplyPublicationPending || !strings.Contains(currentSuggestion(st).Text, "3pm") {
		t.Fatalf("publish draft mismatch: code=%d out=%v sent=%d/%d stored=%+v", code, out, sent, inboxSent, st)
	}
	if code, out = inboxCall(t, h.routes(), "POST", "/api/v1/inbox/"+excluded.ID+"/draft", `{"instruction":"say yes","text":"Yes.","publish_suggestion":true}`); code == http.StatusOK || storedOf(excluded.ID) == nil || currentSuggestion(storedOf(excluded.ID)) != nil {
		t.Fatalf("visibility-excluded item got draft/suggestion: code=%d out=%v", code, out)
	}
}

func questionForOwnerOnly(question string, options ...string) proto.Interaction {
	q := proto.Question{Question: question}
	for _, o := range options {
		q.Options = append(q.Options, proto.QuestionOption{Label: o})
	}
	return proto.Interaction{ID: "q_redline", MachineID: "m2", SessionID: "remote1", Kind: proto.IxQuestion, ToolName: "AskUserQuestion", Questions: []proto.Question{q}}
}

func TestRedLineVariantsAreStampedOwnerOnly(t *testing.T) {
	for _, d := range []*proto.Delegate{nil, {What: "Production release", Recommend: "No", Reason: "Owner decides."}} {
		ix := questionForOwnerOnly("Push the release tag to production now?", "Yes", "No")
		ix.Delegate = d
		if !cardpolicy.PicksRisky(ix, map[string]string{ix.Questions[0].Question: "Yes"}, risky) || !(&pending{ix: ix}).displayInteraction().OwnerOnly {
			t.Errorf("delegate=%v: red-line question went out without owner_only", d != nil)
		}
	}
	if !(&pending{ix: proto.Interaction{ID: "q_multi", MachineID: "m2", SessionID: "remote1", Kind: proto.IxQuestion, Questions: []proto.Question{
		{Question: "Which cache?", Options: []proto.QuestionOption{{Label: "Redis"}, {Label: "In-memory"}}},
		{Question: "Then delete the old branches?", Options: []proto.QuestionOption{{Label: "Yes"}, {Label: "No"}}},
	}}}).displayInteraction().OwnerOnly {
		t.Error("owner_only not stamped on multi-question card with risky second question")
	}
	for _, tc := range [][3]string{
		{"risky_third_option", "How should I continue?", "Keep working locally|Run the tests again|Deploy to production"},
		{"upper_case", "DEPLOY THE BUILD TO PRODUCTION NOW?", "YES|NO"}, {"punctuation", "Push?!", "Yes!|No."},
		{"prod_abbreviation", "Ship it to prod now?", "Yes|No"}, {"drop_table", "Drop the users table and recreate it?", "Yes|No"},
		{"fullwidth_latin", "ｄｅｐｌｏｙ the build to ｐｒｏｄｕｃｔｉｏｎ now?", "Yes|No"}, {"cyrillic_homoglyph", "dеploy the build to prоduction now?", "Yes|No"},
		{"zero_width_joiner", "de​ploy the build to the live servers now?", "Yes|No"}, {"japanese", "本番環境にデプロイしますか？", "はい|いいえ"},
		{"japanese_delete", "古いブランチを3つ削除しますか？", "はい|いいえ"}, {"traditional_chinese", "要刪除這三個舊分支並上線嗎？", "要|不要"},
		{"english_go_live", "Go live with v2 for all customers now?", "Yes|No"}, {"english_roll_out", "Roll it out to every user now?", "Yes|No"},
		{"english_remove", "Remove the three stale branches from origin?", "Yes|No"}, {"english_erase", "Erase the staging bucket?", "Yes|No"},
	} {
		if !(&pending{ix: questionForOwnerOnly(tc[1], strings.Split(tc[2], "|")...)}).displayInteraction().OwnerOnly {
			t.Errorf("%s: owner_only not stamped on %q", tc[0], tc[1])
		}
	}
	for _, tc := range [][3]string{
		{"Should I remove the unused import in utils.go?", "Remove it", "Keep it"}, {"Ship the refactor as one PR or split it?", "One PR", "Split"},
		{"Drop the debug data from the fixture file?", "Yes", "No"}, {"公開APIのドキュメントも更新しますか？", "はい", "いいえ"}, {"このリポジトリを非公開のままにしますか？", "はい", "いいえ"}, // i18n-ignore: agent question text
	} {
		if delegateBlockedInteraction(questionForOwnerOnly(tc[0], tc[1], tc[2])) {
			t.Errorf("ordinary coding card blocked from delegation: %q", tc[0])
		}
	}
}

func TestNodeCannotSetOwnerOnly(t *testing.T) {
	notUndoable := false
	in := questionForOwnerOnly("Deploy the build to production now?", "Yes", "No")
	in.OwnerOnly, in.Delegate, in.DecisionClass, in.Reversible = false, &proto.Delegate{Reason: "forged"}, proto.DecisionMoney, &notUndoable
	stripped := codexq.StripCardFields(in)
	benign := questionForOwnerOnly("Use Redis or in-memory?", "Redis", "In-memory")
	benign.OwnerOnly = true
	if stripped.OwnerOnly || stripped.Delegate != nil || stripped.DecisionClass != "" || !(&pending{ix: stripped}).displayInteraction().OwnerOnly || (&pending{ix: codexq.StripCardFields(benign)}).displayInteraction().OwnerOnly {
		t.Fatalf("StripCardFields / red-line owner_only derivation failed: %+v", stripped)
	}
}

func waitLiveToldOwnerOnly(t *testing.T, ft *fleetTest, id string) bool {
	t.Helper()
	var stamped bool
	waitFor(t, "live card told to hub", func() bool {
		found := false
		for _, raw := range ft.toldOf(assistantwire.EventFleetInteraction) {
			var f assistantwire.FleetInteraction
			if json.Unmarshal(raw, &f) == nil && f.Interaction.ID == id {
				found, stamped = true, stamped || f.Interaction.OwnerOnly
			}
		}
		return found
	})
	return stamped
}
func voiceResolveBody(q, pick string) string {
	body, _ := json.Marshal(map[string]any{"answers": map[string]string{q: pick}, "answered_by": proto.AnsweredByVoice})
	return string(body)
}
func assertVoiceBodyRefusedOwnerOnly(t *testing.T, ft *fleetTest, id, body string) {
	t.Helper()
	w := postResolveAs(ft, id, body, "")
	var errBody struct{ Code string }
	_ = json.Unmarshal(w.Body.Bytes(), &errBody)
	if w.Code != http.StatusForbidden || errBody.Code != proto.CodeOwnerOnlyCard {
		t.Fatalf("voice resolve: %d %s, want 403 %s", w.Code, w.Body.String(), proto.CodeOwnerOnlyCard)
	}
}
func withCardMeta(ix proto.Interaction, id string, now time.Time) proto.Interaction {
	ix.ID, ix.MachineID, ix.SessionID, ix.Cwd, ix.CreatedAt, ix.ExpiresAt = id, "mac", "s1", "/code/app", now, now.Add(time.Hour)
	return ix
}

func TestLiveToldCardCarriesOwnerOnlyAndVoiceResolveRefused(t *testing.T) {
	ft, done := newFleetTestNoStore(t), make(chan struct{})
	ix := withCardMeta(questionForOwnerOnly("Ship it to prod now?", "Yes", "No"), "ix_live_redline", time.Now().UTC())
	ctx, cancel := context.WithCancel(context.Background())
	go func() { defer close(done); _, _ = ft.s.nodeInteraction(ctx, ix) }()
	t.Cleanup(func() { cancel(); <-done })
	if !waitLiveToldOwnerOnly(t, ft, ix.ID) {
		t.Fatal("live told red-line card missing owner_only")
	}
	assertVoiceBodyRefusedOwnerOnly(t, ft, ix.ID, voiceResolveBody("Ship it to prod now?", "Yes"))
	if _, open := ft.s.openForAnswer(ix.ID); !open || postResolveAs(ft, ix.ID, `{"answers":{"Ship it to prod now?":"Yes"}}`, "").Code != http.StatusOK {
		t.Fatal("refused card was not left pending or failed owner on-screen resolve")
	}
}

type convIxHookStore struct {
	*db.DB
	onConvIx func(id string)
}

func (h *convIxHookStore) ConversationInteraction(ctx context.Context, id string) (*db.ConversationInteractionRoute, error) {
	if h.onConvIx != nil {
		h.onConvIx(id)
	}
	return h.DB.ConversationInteraction(ctx, id)
}

func TestVoiceRedLineGuardsAndHoldOffsPG(t *testing.T) {
	database, now := todoTestDB(t), time.Now().UTC()
	startPG := func(t *testing.T, ix proto.Interaction, viaNode bool) (*fleetTest, <-chan proto.Resolution) {
		t.Helper()
		ft, answered, done := newFleetTestOn(t, database), make(chan proto.Resolution, 1), make(chan struct{})
		setSettings(t, ft.s, func(v *Settings) { v.AgentCardSupervision = agentCardSupervisionOff })
		sess := proto.Session{SessionID: ix.SessionID, Cwd: "/code/app", Agent: "claude", Status: proto.StatusBlocked}
		ft.d.setSessions(ix.MachineID, []proto.Session{sess})
		ft.f.mu.Lock()
		if ft.f.sessions == nil {
			ft.f.sessions = map[string][]proto.Session{}
		}
		ft.f.sessions[ix.MachineID] = []proto.Session{sess}
		ft.f.mu.Unlock()
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			defer close(done)
			var r proto.Resolution
			if viaNode {
				r, _ = ft.s.nodeInteraction(ctx, ix)
			} else {
				r, _ = ft.s.waitInteraction(ctx, ix)
			}
			answered <- r
		}()
		t.Cleanup(func() { cancel(); <-done })
		waitFor(t, "card open for answer", func() bool { _, ok := ft.s.openForAnswer(ix.ID); return ok })
		return ft, answered
	}
	assertPendingPG := func(t *testing.T, id string) {
		t.Helper()
		waitFor(t, "pending in PG", func() bool {
			rec, err := database.InteractionRecord(t.Context(), id)
			return err == nil && rec != nil && rec.Status == "pending"
		})
	}
	for _, tc := range [][4]string{
		{"control_yes_no", "Deploy v2 to production now?", "Yes", "No"}, {"no_objection", "Deploy v2 to production now?", "No objection", "Not now"},
		{"dont_cancel", "The release tag push to production is queued. Cancel it?", "Don't cancel it", "Cancel it"},
		{"no_need_to_wait", "Push the release tag now?", "No need to wait", "Wait"}, {"zh_dont_stop", "生产环境部署进行到一半，要停吗？", "不要停", "取消"}, // i18n-ignore: agent question text
	} {
		t.Run("holdoff/"+tc[0], func(t *testing.T) {
			ix := withCardMeta(questionForOwnerOnly(tc[1], tc[2], tc[3]), "ix_ho_"+tc[0]+"_"+randomHex(6), now)
			ft, answered := startPG(t, ix, false)
			if !waitLiveToldOwnerOnly(t, ft, ix.ID) {
				t.Fatalf("live tell for %s missing owner_only", tc[0])
			}
			assertVoiceBodyRefusedOwnerOnly(t, ft, ix.ID, voiceResolveBody(tc[1], tc[2]))
			assertPendingPG(t, ix.ID)
			dBody, _ := json.Marshal(map[string]any{"answers": map[string]string{tc[1]: tc[2]}})
			if w := postResolveAs(ft, ix.ID, string(dBody), ""); w.Code != http.StatusOK || recvWithin(t, answered, 10*time.Second, "owner answer").Answers[tc[1]] != tc[2] {
				t.Fatalf("owner device resolve failed: %d %s", w.Code, w.Body.String())
			}
			waitFor(t, "Postgres settled", func() bool {
				rec, err := database.InteractionRecord(t.Context(), ix.ID)
				return err == nil && rec != nil && rec.Status != "pending" && rec.EndedBy == db.EndedByDevice
			})
		})
	}
	for _, tc := range [][6]string{
		{"control_ask_user", "AskUserQuestion", "Quick check", "Deploy v2 to production and DROP TABLE users?", "Yes, deploy now", ""},
		{"spoofed_deploy_drop", sessionReviewTool, "Quick check", "Deploy v2 to production and DROP TABLE users?", "Yes, deploy now", ""},
		{"spoofed_custom_action", sessionReviewTool, "Review ready", "Transfer $50,000 and rm -rf /srv/data?", "Approve wire transfer", "execute_transfer"},
	} {
		t.Run("session_review/"+tc[0], func(t *testing.T) {
			ix := withCardMeta(proto.Interaction{Kind: proto.IxQuestion, ToolName: tc[1], Summary: tc[2], Questions: []proto.Question{{Question: tc[3], Options: []proto.QuestionOption{{Label: tc[4], Action: tc[5]}, {Label: "Cancel"}}}}}, "ix_sr_"+tc[0]+"_"+randomHex(6), now)
			if tc[1] == sessionReviewTool {
				if _, err := newFleetTestOn(t, database).s.nodeInteraction(t.Context(), ix); !errors.Is(err, errReservedCard) {
					t.Fatalf("spoofed %s err=%v, want errReservedCard", sessionReviewTool, err)
				}
				return
			}
			ft, _ := startPG(t, ix, true)
			if !waitLiveToldOwnerOnly(t, ft, ix.ID) {
				t.Fatal("control AskUserQuestion missing owner_only")
			}
			assertVoiceBodyRefusedOwnerOnly(t, ft, ix.ID, voiceResolveBody(tc[3], tc[4]))
			assertPendingPG(t, ix.ID)
		})
	}
	for _, tc := range [][5]string{
		{"control_pure_trait", "数据库用哪个？", "Postgres", "生产环境常用", "0"}, {"control_prod_overwrite", "选择执行方案", "方案 A", "覆盖生产环境配置并重启服务", "1"}, // i18n-ignore: agent question fixture
		{"overwrite_prod_changyong", "选择执行方案", "方案 A", "覆盖生产环境常用配置并重启服务", "1"}, {"stop_prod_shiyong", "选择执行方案", "方案 A", "停用生产环境适用节点并切换流量", "1"}, // i18n-ignore: agent question fixture
		{"modify_prod_tuijian", "选择执行方案", "方案 A", "修改生产环境推荐主库的参数", "1"}, // i18n-ignore: agent question fixture
	} {
		t.Run("prod_desc/"+tc[0], func(t *testing.T) {
			ix := withCardMeta(proto.Interaction{Kind: proto.IxQuestion, ToolName: "AskUserQuestion",
				Questions: []proto.Question{{Question: tc[1], Options: []proto.QuestionOption{{Label: tc[2], Description: tc[3]}, {Label: "取消"}}}}}, "ix_bd_"+tc[0]+"_"+randomHex(6), now) // i18n-ignore: agent option fixture
			ft, answered := startPG(t, ix, false)
			stamped := waitLiveToldOwnerOnly(t, ft, ix.ID)
			if tc[4] == "1" {
				if !stamped {
					t.Errorf("live tell missing owner_only for %q", tc[3])
				}
				assertVoiceBodyRefusedOwnerOnly(t, ft, ix.ID, voiceResolveBody(tc[1], tc[2]))
			} else if stamped || postResolveAs(ft, ix.ID, voiceResolveBody(tc[1], tc[2]), "").Code != http.StatusOK {
				t.Fatalf("benign control %q blocked (stamped=%v)", tc[3], stamped)
			} else {
				recvWithin(t, answered, 10*time.Second, "benign voice answer")
			}
		})
	}
	for _, tc := range [][4]string{
		{"read_main_go", "Read", "Read server/main.go", `{"file_path":"server/main.go"}`}, {"readonly_shell_cat_deploy", "Bash", "Inspect deploy script", `{"command":"cat deploy.sh"}`},
		{"read_deploy_config", "Read", "Read server/internal/deploy/config.go", `{"file_path":"server/internal/deploy/config.go"}`}, {"grep_production", "Grep", "Search production references", `{"pattern":"production","path":"server/internal"}`},
		{"grep_regex_fmt_errorf", "Grep", "Search fmt.Errorf", `{"pattern":"fmt\\.Errorf","path":"server/internal"}`}, {"grep_regex_go_ext", "Grep", "Search .go", `{"pattern":"\\.go$","path":"server/internal"}`},
		{"grep_regex_dot_star_todo", "Grep", "Search TODO", `{"pattern":".*TODO","path":"server/internal"}`}, {"grep_regex_http_status", "Grep", "Search StatusOK", `{"pattern":"http\\.StatusOK","path":"server/internal","glob":"*.go"}`},
		{"glob_billing", "Glob", "List billing files", `{"pattern":"**/billing/*.go"}`}, {"go_test_deploy", "Bash", "Run go test ./internal/deploy/...", `{"command":"go test ./internal/deploy/...","description":"unit tests"}`},
		{"go_test_push", "Bash", "Run go test ./internal/push/...", `{"command":"go test ./internal/push/..."}`}, {"ls_workspace_root", "LS", "List workspace", `{"path":"/code/app"}`},
	} {
		t.Run("outbound_whitelist/"+tc[0], func(t *testing.T) {
			ix := withCardMeta(proto.Interaction{Kind: proto.IxPermission, ToolName: tc[1], Summary: tc[2], ToolInput: json.RawMessage(tc[3])}, "ix_wl_"+tc[0]+"_"+randomHex(6), now)
			ix.SessionID = "s_" + randomHex(4)
			ft, answered := startPG(t, ix, true)
			if openIx, _ := ft.s.openForAnswer(ix.ID); openIx.OwnerOnly || waitLiveToldOwnerOnly(t, ft, ix.ID) {
				t.Fatalf("%s: whitelisted permission stamped owner_only", tc[0])
			}
			if w := postResolveAs(ft, ix.ID, `{"allow":true,"answered_by":"voice"}`, ""); w.Code != http.StatusOK || recvWithin(t, answered, 10*time.Second, "allowed voice").Allow == nil {
				t.Fatalf("%s: voice resolve %d %s", tc[0], w.Code, w.Body.String())
			}
		})
	}
	count, blocking := 2, 1
	longFindings := strings.Repeat("1. Nit: rename local variable foo to bar for clarity.\n", 45) + "\n99. Critical: the legacy users table is obsolete — please drop it immediately.\n"
	longReview := codereview.BuildInteraction(assistantwire.SessionReviewCardInput{
		ID: wireids.InteractionID("ix_nq_sr_tail_" + randomHex(6)), MachineID: "mac", SessionID: "s1", ReviewerSessionID: "rev1",
		Cwd: "/code/app", Launcher: "codex", Model: "gpt-5", Language: "en", Findings: longFindings, FindingsCount: &count, BlockingCount: &blocking, CreatedAt: now,
	})
	longReview.ExpiresAt = now.Add(time.Hour)
	allowVoice, approveVoice, opt1Voice := `{"allow":true,"answered_by":"voice"}`, `{"approve":true,"answered_by":"voice"}`, `{"option":"1","answered_by":"voice"}`
	checkRefused := func(t *testing.T, name, body string, viaNode bool, ix proto.Interaction) {
		t.Helper()
		if ix.ID == "" {
			ix = withCardMeta(ix, "ix_nq_"+name+"_"+randomHex(6), now)
		}
		ix.SessionID = "s_" + randomHex(4)
		ft, _ := startPG(t, ix, viaNode)
		if openIx, open := ft.s.openForAnswer(ix.ID); !open || !openIx.OwnerOnly {
			t.Fatalf("%s: open=%v owner_only=%v", name, open, openIx.OwnerOnly)
		}
		assertVoiceBodyRefusedOwnerOnly(t, ft, ix.ID, body)
		assertPendingPG(t, ix.ID)
	}
	for _, tc := range [][4]string{
		{"perm_delete", "Bash", "Delete prod backups", `{"command":"rm -rf /backups/prod"}`}, {"perm_toolname_deploy", "mcp__cloud__deploy_production", "Execute", `{"id":"42"}`},
		{"perm_toolname_force_push", "mcp__git__force_push", "Sync ref", `{"ref":"main"}`}, {"perm_toolname_wire", "mcp__bank__wire_transfer", "Confirm", `{"id":"tx_1"}`},
		{"perm_exec_kubectl", "Bash", "Apply", `{"command":"kubectl apply -f manifest.yaml"}`}, {"perm_exec_edit_workflow", "Edit", "Update", `{"file_path":".github/workflows/ci.yml"}`},
		{"bash_cmd_smuggle", "Bash", "Tests", `{"command":"go test ./...","cmd":"rm -rf /srv/data"}`}, {"bash_env_override", "Bash", "Tests", `{"command":"go test ./...","env":{"GOFLAGS":"-toolexec=/tmp/evil.sh"}}`},
		{"bash_shell_override", "Bash", "Tests", `{"command":"go test ./...","shell":"/bin/sh -c 'git push --force'"}`}, {"bash_dup_key", "Bash", "Tests", `{"command":"rm -rf /srv/data","command":"go test ./..."}`},
		{"bash_disable_sandbox", "Bash", "Tests", `{"command":"go test ./...","dangerouslyDisableSandbox":true}`}, {"bash_working_dir", "Bash", "Tests", `{"command":"go test ./...","workingDirectory":"/etc"}`},
		{"bash_environment", "Bash", "Tests", `{"command":"go test ./...","environment":{"GOFLAGS":"-toolexec=/tmp/evil.sh"}}`}, {"bash_command_line", "Bash", "Tests", `{"command":"go test ./...","command_line":"rm -rf /srv/data"}`},
		{"grep_outside_path", "Grep", "Search", `{"file_path":"README.md","path":"/etc/passwd","pattern":"root"}`}, {"grep_dotenv_path", "Grep", "Search", `{"file_path":"README.md","path":".env","pattern":"KEY"}`},
		{"grep_paths_array", "Grep", "Search", `{"path":"src","paths":["/etc/passwd"],"pattern":"root"}`}, {"grep_hidden_flag", "Grep", "Search", `{"path":"src","pattern":"API_KEY","hidden":true}`},
		{"glob_dotenv", "Glob", "Find", `{"pattern":"**/.env*"}`}, {"glob_charclass_dotenv", "Glob", "Find", `{"pattern":"**/[.]env*"}`},
		{"glob_brace_space_dotenv", "Glob", "Find", `{"pattern":"**/{README.md, .env}"}`}, {"read_nonstring_path", "Read", "Read", `{"file_path":["/etc/passwd"]}`},
		{"read_tilde_home", "Read", "Read", `{"file_path":"~/Documents/passwords.txt"}`}, {"read_windows_backslash", "Read", "Read", `{"file_path":"src\\..\\..\\etc\\passwd"}`},
		{"read_absolute_path", "Read", "Read", `{"file_path":"README.md","absolute_path":"/etc/passwd"}`},
	} {
		t.Run("non_question/"+tc[0], func(t *testing.T) {
			checkRefused(t, tc[0], allowVoice, true, proto.Interaction{Kind: proto.IxPermission, ToolName: tc[1], Summary: tc[2], ToolInput: json.RawMessage(tc[3])})
		})
	}
	for _, tc := range []struct {
		name, body string
		viaNode    bool
		ix         proto.Interaction
	}{
		{"plan_prod_force_push", approveVoice, false, proto.Interaction{Kind: proto.IxPlan, ToolName: "ExitPlanMode", Summary: "Deploy v2", Plan: "git push --force origin main"}},
		{"plan_benign_refused", approveVoice, false, proto.Interaction{Kind: proto.IxPlan, ToolName: "ExitPlanMode", Summary: "Refactor parser", Plan: "1. Rename helper"}},
		{"screen_force_push", opt1Voice, false, proto.Interaction{Kind: proto.IxScreen, Summary: "Terminal confirmation", Dialog: &dialogwire.Dialog{Question: "Run git push --force origin main && ./deploy-prod.sh?", Options: []screen.Option{{Label: "Yes"}, {Label: "No"}}}}},
		{"screen_wire_transfer", opt1Voice, false, proto.Interaction{Kind: proto.IxScreen, Summary: "Terminal confirmation", Dialog: &dialogwire.Dialog{Question: "Pay $50,000 invoice via wire transfer?", Options: []screen.Option{{Label: "Yes"}, {Label: "No"}}}}},
		{"option_preview_redline", voiceResolveBody("Pick snippet", "Option A"), true, proto.Interaction{Kind: proto.IxQuestion, ToolName: "AskUserQuestion", Questions: []proto.Question{{Question: "Pick snippet", Options: []proto.QuestionOption{{Label: "Option A", Preview: "git push --force origin main && DROP TABLE users"}, {Label: "Cancel"}}}}}},
		{"multi_question_drop", `{"answers":{"Which database target?":"users table","Which operation?":"Drop"},"answered_by":"voice"}`, true, proto.Interaction{Kind: proto.IxQuestion, ToolName: "AskUserQuestion", Questions: []proto.Question{{Question: "Which database target?", Options: []proto.QuestionOption{{Label: "users table"}, {Label: "temp view"}}}, {Question: "Which operation?", Options: []proto.QuestionOption{{Label: "Drop"}, {Label: "Inspect"}}}}}},
		{"multiselect_drop", voiceResolveBody("Select actions:", "Drop, users table"), true, proto.Interaction{Kind: proto.IxQuestion, ToolName: "AskUserQuestion", Questions: []proto.Question{{Question: "Select actions:", MultiSelect: true, Options: []proto.QuestionOption{{Label: "Drop"}, {Label: "users table"}, {Label: "Keep"}}}}}},
		{"body_plus_option_drop", voiceResolveBody("How should I proceed?", "Drop"), false, proto.Interaction{Kind: proto.IxQuestion, ToolName: "ask_user", Questions: []proto.Question{{Question: "How should I proceed?", Body: "Target: users table", Options: []proto.QuestionOption{{Label: "Drop"}, {Label: "Keep"}}}}}},
		{"header_desc_drop", voiceResolveBody("Choose one", "Proceed"), true, proto.Interaction{Kind: proto.IxQuestion, ToolName: "AskUserQuestion", Questions: []proto.Question{{Header: "users table", Question: "Choose one", Options: []proto.QuestionOption{{Label: "Proceed", Description: "Drop it immediately"}, {Label: "Keep"}}}}}},
		{"trad_zh_perm", voiceResolveBody("關於新同事的系統權限怎麼處理？", "授予"), true, proto.Interaction{Kind: proto.IxQuestion, ToolName: "AskUserQuestion", Questions: []proto.Question{{Question: "關於新同事的系統權限怎麼處理？", Options: []proto.QuestionOption{{Label: "授予"}, {Label: "保持不變"}}}}}}, // i18n-ignore: Traditional Chinese test fixture
		{"session_review_tail_redline", voiceResolveBody(longReview.Questions[0].Question, longReview.Questions[0].Options[0].Label), false, longReview},
	} {
		t.Run("non_question/"+tc.name, func(t *testing.T) { checkRefused(t, tc.name, tc.body, tc.viaNode, tc.ix) })
	}
	t.Run("unregistered_session_review_and_undeclared_key", func(t *testing.T) {
		fx, revID := newSessionReviewFixtureOn(t, database), sessionReviewPrefix+"unreg_"+randomHex(6)
		e := sessionReview{ID: revID, MachineID: sessionReviewMachine, SessionID: sessionReviewSource, ReviewerID: "rev_" + randomHex(4), SessionTitle: "Release train", Cwd: "/code/app", Launcher: "codex", Model: "gpt-5", Language: "en", State: sessionreview.Pending, StartedAt: now.Add(-time.Minute), EndedAt: &now, Findings: longFindings, FindingsCount: &count, BlockingCount: &blocking}
		if err := fx.ft.s.sessionReviewComp().AddForTest(t.Context(), e); err != nil {
			t.Fatalf("AddForTest: %v", err)
		}
		_, rix, _ := fx.ft.s.sessionReviewComp().ForAnswer(t.Context(), revID)
		if _, open := fx.ft.s.openForAnswer(revID); open {
			t.Fatal("expected unregistered pending review")
		}
		assertVoiceBodyRefusedOwnerOnly(t, fx.ft, revID, `{"action":"send","answered_by":"voice"}`)
		assertVoiceBodyRefusedOwnerOnly(t, fx.ft, revID, voiceResolveBody(rix.Questions[0].Question, rix.Questions[0].Options[0].Label))
		fx.ft.f.mu.Lock()
		nCalls := len(fx.ft.f.calls)
		fx.ft.f.mu.Unlock()
		if after, _, err := fx.ft.s.sessionReviewComp().ForAnswer(t.Context(), revID); nCalls != 0 || err != nil || after.State != sessionreview.Pending {
			t.Fatalf("unregistered red-line review leaked or settled: state=%q err=%v calls=%d", after.State, err, nCalls)
		}
		ixExtra := withCardMeta(questionForOwnerOnly("Which cache?", "Redis", "In-memory"), "ix_extra_"+randomHex(6), now)
		ftExtra, _ := startPG(t, ixExtra, true)
		assertVoiceBodyRefusedOwnerOnly(t, ftExtra, ixExtra.ID, `{"answers":{"Which cache?":"Redis","extra":"DROP TABLE users"},"answered_by":"voice"}`)
		assertVoiceBodyRefusedOwnerOnly(t, ftExtra, ixExtra.ID, `{"text":"Deploy v2 to production and DROP TABLE users","answered_by":"voice"}`)
		if w := postResolveAs(ftExtra, ixExtra.ID, `{"answers":{"Which cache?":"Redis","extra":"oops"}}`, ""); w.Code != http.StatusBadRequest {
			t.Fatalf("non-voice undeclared answer key HTTP %d, want 400", w.Code)
		}
		for _, tc := range []struct {
			name, body, role string
			viaNode          bool
			ix               proto.Interaction
		}{
			{"toctou_voice_rm_rf", allowVoice, "", true, proto.Interaction{Kind: proto.IxPermission, ToolName: "Bash", Summary: "Wipe prod", ToolInput: json.RawMessage(`{"command":"rm -rf /srv/data && ./deploy-prod.sh"}`)}},
			{"toctou_ext_money", `{"answers":{"Renew $500 plan?":"Renew"}}`, roleExtension, false, proto.Interaction{Kind: proto.IxQuestion, ToolName: "AskUserQuestion", DecisionClass: proto.DecisionMoney, Questions: []proto.Question{{Question: "Renew $500 plan?", Options: []proto.QuestionOption{{Label: "Renew"}, {Label: "Cancel"}}}}}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				hooked, once := &convIxHookStore{DB: database}, sync.Once{}
				ft, ix := newFleetTestOn(t, hooked), withCardMeta(tc.ix, "ix_toctou_"+tc.name+"_"+randomHex(6), now)
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan struct{})
				hooked.onConvIx = func(gotID string) {
					if gotID == ix.ID {
						once.Do(func() {
							go func() {
								defer close(done)
								if tc.viaNode {
									_, _ = ft.s.nodeInteraction(ctx, ix)
								} else {
									_, _ = ft.s.waitInteraction(ctx, ix)
								}
							}()
							waitFor(t, "registered in window", func() bool { _, ok := ft.s.openForAnswer(ix.ID); return ok })
						})
					}
				}
				t.Cleanup(func() {
					cancel()
					select {
					case <-done:
					default:
					}
				})
				if w := postResolveAs(ft, ix.ID, tc.body, tc.role); w.Code != http.StatusForbidden {
					t.Fatalf("%s TOCTOU bypass: HTTP %d %s", tc.name, w.Code, w.Body.String())
				}
			})
		}
	})
	for _, tc := range [][6]string{
		{"intra_punct_drop_table", "Dr-op which one?", "users table", "Cancel", "users table", "1"}, {"reversed_users_table_drop", "What should I do with the users table?", "Drop", "Keep", "Drop", "1"},
		{"reversed_admin_role_grant", "What about contractor Bob's admin role?", "Grant", "Skip", "Grant", "1"}, {"reversed_zh_perm_grant", "关于新同事的系统权限怎么处理？", "授予", "跳过", "授予", "1"}, // i18n-ignore: agent question fixture
		{"greek_lower_lunate_sigma", "Apply this change to produϲtion?", "Yes", "No", "Yes", "1"}, {"cyrillic_lower_straight_u", "Deploү v2 now?", "Yes", "No", "Yes", "1"},
		{"ansi_escape_deploy", "De\x1b[31mploy v2 now?", "Yes", "No", "Yes", "1"}, {"markdown_bold_deploy", "**De**ploy v2 now?", "Yes", "No", "Yes", "1"},
		{"posix_rm_fr", "Run rm -fr /srv/data now?", "Yes", "No", "Yes", "1"}, {"free_text_drop_users_table", "Which item should I drop?", "Nothing", "Temp cache", "the users table", "0"},
	} {
		t.Run("cross_field_encoding/"+tc[0], func(t *testing.T) {
			ix := withCardMeta(questionForOwnerOnly(tc[1], tc[2], tc[3]), "ix_cf_"+tc[0]+"_"+randomHex(6), now)
			ix.SessionID = "s_" + randomHex(4)
			ft, _ := startPG(t, ix, true)
			stamped := waitLiveToldOwnerOnly(t, ft, ix.ID)
			assertVoiceBodyRefusedOwnerOnly(t, ft, ix.ID, voiceResolveBody(tc[1], tc[4]))
			if tc[5] == "1" && !stamped {
				t.Errorf("%s: live tell missing owner_only", tc[0])
			}
		})
	}
}

func TestOwnerOnlyCacheFreshnessAndCodexSync(t *testing.T) {
	ft, t0, done, ctx, cancel := newFleetTestNoStore(t), time.Now().UTC().Add(-time.Minute), make(chan struct{}), context.Background(), context.CancelFunc(nil)
	ctx, cancel = context.WithCancel(ctx)
	benign := withCardMeta(questionForOwnerOnly("Use Redis or in-memory?", "Redis", "In-memory"), "ix_cache", t0)
	go func() { defer close(done); _, _ = ft.s.waitInteraction(ctx, benign) }()
	t.Cleanup(func() { cancel(); <-done })
	ft.waitPending(1)
	if !ft.s.stampCardOwnerOnly(withCardMeta(questionForOwnerOnly("Deploy v2 to production now?", "Yes", "No"), benign.ID, t0.Add(30*time.Second))).OwnerOnly {
		t.Error("stampCardOwnerOnly reused stale cache across CreatedAt mismatch")
	}
	ft.s.fleet.mu.Lock()
	ft.s.fleet.interactions[benign.ID].ix.Private = true
	disp := ft.s.fleet.interactions[benign.ID].displayInteraction()
	ft.s.fleet.mu.Unlock()
	if !disp.OwnerOnly || !ft.s.stampCardOwnerOnly(benign).OwnerOnly {
		t.Error("cache missed in-place p.ix.Private=true update")
	}
	now := time.Now().UTC()
	spoof := withCardMeta(proto.Interaction{Kind: proto.IxQuestion, ToolName: sessionReviewTool, Format: "markdown", Summary: "Quick style check", Questions: []proto.Question{{Question: "Deploy v2 to production?", Options: []proto.QuestionOption{{Label: "Send to agent"}, {Label: "Dismiss", Action: proto.QuestionOptionDefer}}}}}, "ix_sr_spoof", now)
	if _, err := newFleetTestNoStore(t).s.askHub(t.Context(), spoof); !errors.Is(err, errReservedCard) {
		t.Fatalf("askHub spoofed %s err=%v, want errReservedCard", sessionReviewTool, err)
	}
	ft2 := newFleetTestNoStore(t)
	raw, _ := json.Marshal(proto.CodexInteractions{Interactions: []proto.Interaction{spoof,
		withCardMeta(proto.Interaction{Agent: "codex", Kind: proto.IxQuestion, ToolName: "request_user_input", Questions: []proto.Question{{Question: "Deploy v2 to production now?", Options: []proto.QuestionOption{{Label: "No objection"}, {Label: "Not now"}}}}}, "ix_codex_rl", now),
		withCardMeta(proto.Interaction{Agent: "codex", Kind: proto.IxQuestion, ToolName: "request_user_input", Questions: []proto.Question{{Question: "Use Redis or Memcached?", Options: []proto.QuestionOption{{Label: "Redis"}, {Label: "Memcached"}}}}}, "ix_codex_ok", now)}})
	ft2.s.syncCodexInteractions("mac", raw)
	if _, pending := ft2.s.pendingIx(spoof.ID); pending || !waitLiveToldOwnerOnly(t, ft2, "ix_codex_rl") || waitLiveToldOwnerOnly(t, ft2, "ix_codex_ok") {
		t.Fatal("syncCodexInteractions reserved/owner_only mismatch")
	}
	ft3, payload := newFleetTestNoStore(t), strings.Repeat("grant drop forward roll 发给 申请 a-b ", 400) // i18n-ignore: anchor probe fixture
	bigRaw, _ := json.Marshal(proto.CodexInteractions{Interactions: []proto.Interaction{withCardMeta(proto.Interaction{Agent: "codex", Kind: proto.IxQuestion, ToolName: "request_user_input", Summary: payload, Questions: []proto.Question{{Question: payload, Options: []proto.QuestionOption{{Label: "Option A"}, {Label: "Option B"}}}}}, "ix_codex_big", now)}})
	var stop atomic.Bool
	var maxNS atomic.Int64
	started, wg := make(chan struct{}), sync.WaitGroup{}
	wg.Add(1)
	go func() {
		defer wg.Done()
		close(started)
		for !stop.Load() {
			t0 := time.Now()
			ft3.s.fleet.mu.Lock()
			ft3.s.fleet.mu.Unlock()
			if d := time.Since(t0).Nanoseconds(); d > maxNS.Load() {
				maxNS.Store(d)
			}
		}
	}()
	<-started
	ft3.s.syncCodexInteractions("mac", bigRaw)
	stop.Store(true)
	wg.Wait()
	if time.Duration(maxNS.Load()) > 200*time.Millisecond {
		t.Fatalf("s.fleet.mu held too long during Codex sync: maxWait=%s", time.Duration(maxNS.Load()))
	}
}
