package assistant

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/knowledge"
	"github.com/nwverse/persona/server/internal/assistant/larkxdm"
	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	"github.com/nwverse/persona/server/internal/assistant/schedule"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

// Outward conversations may read facts and commitments but never private profile notes or sync warnings.
func TestOutwardConversationsReadNoPrivateProfile(t *testing.T) {
	st := &memStore{}
	f := newFakeHub()
	f.inbox = newFakeInbox()
	s := newKBServiceOn(t, f, st)
	platformtest.SeedVisitorKB(t, kbEng(t, s), time.Now())
	ctx := context.Background()
	s.originSet(ctx, "mac", "twin", OriginInbox, "item-1", "")
	s.originSet(ctx, "mac", "lark", OriginLarkAgent, "lark", "lark")
	s.originSet(ctx, "mac", "ext", OriginExtension, "", "sample-ext")
	s.originSet(ctx, "mac", "opened", OriginUser, "", "sample-ext") // opened by an extension's token
	s.originSet(ctx, "mac", "chan", OriginChannel, "feishu", "")
	s.originSet(ctx, "mac", "mine", OriginUser, "", "")

	private := []string{"VIEW-PRIVATE", "GUESS-PRIVATE", "a guess", "[用户原话]", "[推断·仅供参考]"}
	shared := []string{"[事实] FACT-SHARED", "COMMIT-SHARED"}
	read := func(self string) (get, search string) {
		t.Helper()
		get, err := runTool(s, self, "kb_get", map[string]any{"kind": "people", "id": "p1"})
		if err != nil {
			t.Fatalf("%s kb_get: %v", self, err)
		}
		search, err = runTool(s, self, "kb_search", map[string]any{"query": "chats/dm-a", "kind": "people", "messages": false, "limit": 2})
		if err != nil {
			t.Fatalf("%s kb_search: %v", self, err)
		}
		return get, search
	}
	for _, self := range []string{"twin", "lark", "ext", "opened"} {
		get, search := read(self)
		for _, p := range private {
			if strings.Contains(get, p) || strings.Contains(search, p) {
				t.Errorf("%s read %q:\n%s\n%s", self, p, get, search)
			}
		}
		for _, w := range shared {
			if !strings.Contains(get, w) || !strings.Contains(search, w) {
				t.Errorf("%s lost %q:\n%s\n%s", self, w, get, search)
			}
		}
		header, hits, _ := strings.Cut(search, "\n")
		if !json.Valid([]byte(header)) || !strings.Contains(header, `"sync_warnings":[]`) || strings.Count(hits, "\n") != 2 {
			t.Errorf("%s: the skipped lines took up the limit:\n%s", self, search)
		}
	}
	for _, self := range []string{"mine", "chan", "unknown"} {
		get, _ := read(self)
		for _, w := range append(private, shared...) {
			if !strings.Contains(get, w) {
				t.Errorf("%s lost %q:\n%s", self, w, get)
			}
		}
	}

	// A conversation not noted yet while a start is under way on its machine might be one: it reads less.
	done := s.beginAssistantStartSpace("mac", "", "")
	if get, _ := read("starting"); strings.Contains(get, "VIEW-PRIVATE") {
		t.Errorf("a conversation starting read a view:\n%s", get)
	}
	done()
	if get, _ := read("starting"); !strings.Contains(get, "VIEW-PRIVATE") {
		t.Errorf("the user's conversation lost the view once no start was under way:\n%s", get)
	}

	// Where conversations come from cannot be read: none can be told from a side chat, so each is refused (#25702).
	s.origins.mu.Lock()
	s.origins.loaded = false
	s.origins.mu.Unlock()
	st.FailSettings(errors.New("down"))
	if _, err := runTool(s, "mine", "kb_get", map[string]any{"kind": "people", "id": "p1"}); err == nil || strings.Contains(err.Error(), "VIEW-PRIVATE") {
		t.Errorf("origins unreadable: %v", err)
	}
}

// Whatever the tool, a private line quoted in what it returns is dropped for such a conversation (conversation_read
// of a chat that showed a profile, say), and kept for the others.
func TestOutwardTextDropsQuotedPrivateLines(t *testing.T) {
	quoted := "user: who is it?\nassistant: - [用户原话] “too slow to answer”（出处：user）\n- [事实] leads the sample project"
	if got := outwardText(true, quoted); strings.Contains(got, "too slow") || !strings.Contains(got, "leads the sample project") {
		t.Fatalf("outward: %q", got)
	}
	if got := outwardText(false, quoted); got != quoted {
		t.Fatalf("the user's: %q", got)
	}
}

// visitorEnv is the owner's hub over real Postgres with the owner's private data seeded (platformtest), and the owner's
// conversations (main, a Lark chat) and Agent, a Lark /agent and what it opened, an Inbox one, and a DM visitor's full
// session, what it opened and the Agent it started, and a guest. Each start the visitor's tree asks for is checked
// closed while it is under way (before its origin or custody is noted).
type visitorEnv struct {
	t                                                                    *testing.T
	f                                                                    *fakeHub
	db                                                                   *db.DB
	store                                                                Store
	devs                                                                 *fleetDevs
	ext                                                                  *platformtest.VisitorExt
	s                                                                    *Service
	full, readOnly, child, lark, larkChild, inbox, chat, agent, ownAgent string
}

func newVisitorEnv(t *testing.T) *visitorEnv {
	ctx, now := t.Context(), time.Now().UTC().Truncate(time.Second)
	e := &visitorEnv{t: t, f: newFakeHub().withMachine(), db: todoTestDB(t), devs: newFleetDevs(), ext: &platformtest.VisitorExt{}}
	e.store, e.f.hello.KB, e.f.hello.OwnerNotes, e.f.items = e.db, &KBSettings{}, "OWNER-NOTES-PRIVATE", platformtest.VisitorTranscript(now)
	notes := true
	e.f.liveStates, e.f.settings = []any{platformtest.VisitorLiveState(now)}, &Settings{MachineID: "server", Main: "owner-main", AgentNotesDispatch: &notes, Rulebooks: []assistantwire.RulebookConfig{{Slug: "private-rules", Title: "Rules"}}}
	e.f.setSessions("server", proto.Session{SessionID: "agent-1", MachineID: "server", Title: "Agent", Agent: "claude", Status: proto.StatusIdle})
	e.devs.add("server", "OwnerMac").call = func(method string, params json.RawMessage) (any, error) { // the fake hub's node
		return e.f.DeviceCall(context.Background(), DeviceCall{Device: "server", Method: method, Params: params})
	}
	e.devs.setSessions("server", slices.Clone(e.f.sessions["server"]))
	e.f.onAssistantSend = func(f *fakeHub, a map[string]any) { // a start: its computer lists it from now on
		id, _ := a["new_session_id"].(string) // or the one the fake gives a start that asks for none
		f.sessions["server"] = append(f.sessions["server"], proto.Session{SessionID: cmp.Or(id, fmt.Sprint("s", f.made+1)), MachineID: "server",
			Cwd: "/home/u/.persona/assistant", Assistant: true, Status: proto.StatusIdle})
		e.devs.setSessions("server", slices.Clone(f.sessions["server"]))
	}
	for _, a := range platformtest.VisitorApps() {
		e.f.answerApp(a.App, a.Method, a.Answer)
	}
	platformtest.SeedVisitorStore(t, e.db, now)
	e.s = e.service(t.TempDir())
	mustDo(t, e.s.ensureTodosLoaded(ctx))
	_, err := e.s.saveTaskLink(ctx, "todo_visitor", assistantwire.TaskLinkInput{Kind: "doc", ExternalRef: "d1", Role: "reference", Label: "LINK-PRIVATE", URL: "https://example.com/private"}, true)
	mustDo(t, err)
	e.s.recordNotification(ctx, notificationEntry{kind: assistantwire.NotificationKindNotifyUser, title: "NOTIF-PRIVATE", machineID: "server", sessionID: "owner-main"})
	start := func(p StartParams) string {
		p.Text, p.MachineID = "hi", "server"
		sess, err := e.s.Start(ctx, p)
		mustDo(t, err)
		return sess.SessionID
	}
	start(StartParams{NewSessionID: "owner-main", Main: true, Origin: OriginUser})
	e.lark, e.inbox = start(StartParams{NewSessionID: "lark-agent", Origin: OriginLarkAgent, OriginRef: "oc_group"}), start(StartParams{NewSessionID: "inbox-twin", Origin: OriginInbox, OriginRef: "ibx_1"})
	e.chat = start(StartParams{NewSessionID: "owner-lark-chat", Origin: OriginChannel, OriginRef: "larkx"}) // the owner's own, as /agent opens it
	visit := func(sender string, full, readOnly bool) string {                                              // a DM from an allowlisted sender, as larkx hands it over
		mustDo(t, larkxComponent(e.s).Start(ctx, assistantwire.LarkxDMGuestTurn{RequestID: assistantwire.LarkxDMRequestID("req_" + sender),
			MessageID: assistantwire.LarkxDMRequestID("req_" + sender), ChatID: assistantwire.LarkxDMRequestChatID("oc_" + sender), SenderID: assistantwire.LarkxDMSenderID(sender),
			Question: "How is the project?", Mode: "auto", FullSession: full, ReadOnlyTools: readOnly, Review: "rules", MaxAnswer: 1000, ExpiresAt: now.Add(time.Hour)}))
		return e.started()
	}
	e.full, e.readOnly = visit("ou_full", true, false), visit("ou_ro", false, true)
	e.ownAgent, e.larkChild = e.open("owner-main", "agent_start", "owner"), e.open(e.lark, "conversation_new", "")
	e.child, e.agent = e.open(e.full, "conversation_new", "a visitor's conversation"), e.open(e.full, "agent_start", "a visitor's Agent")
	return e
}

// open is what session's call of tool (conversation_new or agent_start) started; for a visitor's (starting names it),
// what the start's computer hears from it before the start answers is checked closed.
func (e *visitorEnv) open(session, tool, starting string) string {
	method, args, id := DeviceAssistantSend, `{"text":"look into the project"}`, ""
	if tool == "agent_start" {
		method, args = DeviceSessionStart, `{"machine":"server","cwd":"/home/u/work","prompt":"build it"}`
	}
	e.f.beforeNodeCall(method, func(_ context.Context, c DeviceCall) error {
		var a map[string]any
		mustDo(e.t, json.Unmarshal(c.Params, &a))
		e.f.mu.Lock()
		if id, _ = a["new_session_id"].(string); method == DeviceSessionStart {
			id = fmt.Sprint("s", e.f.agents+1)
			e.f.sessions["server"] = append(e.f.sessions["server"], proto.Session{SessionID: id, MachineID: "server", Cwd: "/home/u/work", Agent: "claude"})
			e.devs.setSessions("server", slices.Clone(e.f.sessions["server"]))
		}
		e.f.mu.Unlock()
		for _, sid := range []string{id, "not-noted-yet"} {
			if id != "" && starting != "" && starting != "owner" {
				e.on(starting+" starting", sid, method == DeviceAssistantSend).CheckRefused(e.t, e.ext, nil)
			}
		}
		return nil
	})
	defer e.f.beforeNodeCall(method, nil)
	if out, refused := e.on(session, session, true).Call(tool, args); refused {
		e.t.Fatalf("%s %s: %s", session, tool, out)
	}
	return cmp.Or(id, e.started())
}

// started is the conversation started last.
func (e *visitorEnv) started() string {
	e.f.mu.Lock()
	defer e.f.mu.Unlock()
	return e.f.sessions["server"][len(e.f.sessions["server"])-1].SessionID
}

// service is a Service over the store and the knowledge base in dir: a second one on the same is a restart.
func (e *visitorEnv) service(dir string) *Service {
	s := newServiceOnOpts(e.t, e.f, e.store, Options{KB: &knowledge.Options{Dir: dir}, Devices: e.devs})
	e.t.Cleanup(s.knowledge.End)
	s.SetExtensions(e.ext)
	platformtest.SeedVisitorKB(e.t, kbEng(e.t, s), time.Now())
	platformtest.SeedVisitorAgentNotes(e.t, dir)
	return s
}

// restart is the hub's restart over store (the origins, larkx's book, the custody and to-dos are read back from it).
func (e *visitorEnv) restart(store Store) {
	e.s.knowledge.End()
	e.store, e.s = store, e.service(e.s.knowledge.Dir())
}

// on is session (a conversation's, assistant, or an Agent's) as the checks reach it: as its computer sends mcp.call and
// mcp.tools.
func (e *visitorEnv) on(who, session string, assistant bool) platformtest.VisitorConversation {
	c := platformtest.On(e.t, func(ctx context.Context, m, method string, p json.RawMessage) (any, bool, error) {
		return e.s.NodeRequest(ctx, m, method, p)
	}, who, session, assistant)
	c.PersonalMemory = func() bool { return e.s.canReadPersonalMemory(e.t.Context(), "server", session) }
	return c
}

// A private-DM visitor's conversations and Agents read like outward ones and have only what they keep: none of the
// owner's surfaces, memory, notes or own life in their context, also while starting, after a restart and when where
// they came from is lost in part or cannot be read. The owner, Lark /agent (and what it opened) and the Inbox keep what
// they had (platformtest.VisitorBoundary).
func TestVisitorConversationsReadLikeOutwardOnes(t *testing.T) {
	e := newVisitorEnv(t)
	check := func(t *testing.T) {
		platformtest.VisitorBoundary{Ext: e.ext, Visitors: []platformtest.VisitorConversation{e.on("full session", e.full, true), e.on("its child", e.child, true)},
			Agents: []platformtest.VisitorConversation{e.on("its Agent", e.agent, false)}, OwnerAgent: e.on("owner's Agent", e.ownAgent, false),
			Guest: e.on("read-only guest", e.readOnly, true), Owner: e.on("owner", "owner-main", true), Lark: e.on("Lark /agent", e.lark, true),
			LarkChild: e.on("what Lark /agent opened", e.larkChild, true), Inbox: e.on("Inbox", e.inbox, true), Chat: e.on("owner's Lark chat", e.chat, true)}.Check(t)
		platformtest.CheckVisitorContext(t, func(session string) string {
			got := e.s.Context(t.Context(), ContextParams{MachineID: "server", SessionID: session, RecoveryID: "r1", Query: "everything"})
			return got.Text + got.Recovery
		}, "owner-main", e.full, e.child)
	}
	t.Run("before restart", check)
	t.Run("visitor keeps", func(t *testing.T) {
		platformtest.CheckVisitorKeeps(t, e.on("full session", e.full, true), larkxdm.ReplyTool, func() int { return len(e.f.appParams(AppChannels, ChannelsSend)) })
		if p := e.f.started(); len(p) != 2 || !strings.Contains(fmt.Sprint(p[0]["prompt"]), "AGENT-NOTE-PRIVATE") || strings.Contains(fmt.Sprint(p[1]["prompt"]), "AGENT-NOTE-PRIVATE") {
			t.Errorf("the owner's Agent notes reach the visitor's Agent, or not the owner's:\n%v", p)
		}
		out, _ := e.on("full session", e.full, true).Call("schedule_followup", `{"at":"`+time.Now().Add(time.Hour).Format(time.RFC3339)+`","prompt":"check again","new_conversation":true}`)
		sc, err := e.s.schedule().LockedSchedule(t.Context())
		mustDo(t, err)
		task := sc.Tasks[max(0, slices.IndexFunc(sc.Tasks, func(t schedule.Task) bool { return strings.Contains(t.Prompt, "check again") }))]
		sc.Mu.Unlock()
		if run, err := e.s.startTaskConversation(t.Context(), task, "check again", schedule.TaskExecution{MachineID: "server", Launcher: "claude"}, ""); err != nil {
			t.Errorf("the follow-up it scheduled did not run: %s %+v %v", out, task, err)
		} else {
			e.on("its scheduled run", run.SessionID, true).CheckClosed(t, e.ext)
		}
	})
	e.restart(e.db)
	t.Run("after restart", check)
	t.Run("where it came from lost or unreadable", func(t *testing.T) {
		platformtest.LoseVisitorMarks(t, e.db, originsKey, e.child)
		e.restart(e.db)
		e.on("its child, its marks lost", e.child, true).CheckClosed(t, e.ext)
		e.restart(&platformtest.FailingSettings{DB: e.db, Unreadable: []string{originsKey, "assistant.larkx_dm_sessions"}})
		for _, c := range []platformtest.VisitorConversation{e.on("full session, books unreadable", e.full, true), e.on("its Agent, books unreadable", e.agent, false)} {
			if out, refused := c.Call("mail_list", `{}`); !refused {
				t.Errorf("%s ran mail_list: %s", c.Who, out)
			}
		}
		e.restart(&platformtest.FailingSettings{DB: e.db, Unwritable: []string{originsKey}})
		last := e.started()
		if out, refused := e.on("full session", e.full, true).Call("conversation_new", `{"text":"again"}`); !refused || e.started() != last {
			t.Errorf("a conversation the visitor's opened started without its origin noted: %s", out)
		}
	})
}
