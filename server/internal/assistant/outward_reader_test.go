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
	done := s.beginAssistantStart("mac")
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
// conversations (main, a Lark chat), a Lark /agent and an Inbox one, and a DM visitor's full session, child and guest.
type visitorEnv struct {
	t                                        *testing.T
	f                                        *fakeHub
	db                                       *db.DB
	devs                                     *fleetDevs
	ext                                      *platformtest.VisitorExt
	s                                        *Service
	full, readOnly, child, lark, inbox, chat string
}

func newVisitorEnv(t *testing.T) *visitorEnv {
	ctx, now := t.Context(), time.Now().UTC().Truncate(time.Second)
	e := &visitorEnv{t: t, f: newFakeHub().withMachine(), db: todoTestDB(t), devs: newFleetDevs(), ext: &platformtest.VisitorExt{}}
	e.f.hello.KB, e.f.items = &KBSettings{}, platformtest.VisitorTranscript(now)
	e.f.settings = &Settings{MachineID: "server", Main: "owner-main", Rulebooks: []assistantwire.RulebookConfig{{Slug: "private-rules", Title: "Rules"}}}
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
	if out, refused := e.on("full session", e.full).Call("conversation_new", `{"text":"look into the project"}`); refused {
		t.Fatalf("the full session could not open a conversation: %s", out)
	}
	e.child = e.started()
	return e
}

// started is the conversation started last.
func (e *visitorEnv) started() string {
	e.f.mu.Lock()
	defer e.f.mu.Unlock()
	return e.f.sessions["server"][len(e.f.sessions["server"])-1].SessionID
}

// service is a Service over the database and the knowledge base in dir: a second one on the same is a restart.
func (e *visitorEnv) service(dir string) *Service {
	s := newServiceOnOpts(e.t, e.f, e.db, Options{KB: &knowledge.Options{Dir: dir}, Devices: e.devs})
	e.t.Cleanup(s.knowledge.End)
	s.SetExtensions(e.ext)
	platformtest.SeedVisitorKB(e.t, kbEng(e.t, s), time.Now())
	return s
}

// on is conversation session as the checks reach it: through mcp.call and mcp.tools, as its computer sends them.
func (e *visitorEnv) on(who, session string) platformtest.VisitorConversation {
	return platformtest.VisitorConversation{Who: who, Todo: "todo_visitor", Tools: func() []string { return sessionToolNames(e.t, e.s, "server", session) },
		MCP: func(name, args string) proto.ToolResult {
			return callAssistantMCP(e.t, e.t.Context(), e.s, "server", session, name, args)
		},
		PersonalMemory: func() bool { return e.s.canReadPersonalMemory(e.t.Context(), "server", session) }}
}

// A private-DM visitor's conversations read like outward ones and reach none of the owner's private surfaces, the owner,
// Lark /agent and the Inbox keep what they had, and so does a restart (platformtest.VisitorBoundary).
func TestVisitorConversationsReadLikeOutwardOnes(t *testing.T) {
	e := newVisitorEnv(t)
	check := func(t *testing.T) {
		platformtest.VisitorBoundary{Ext: e.ext, Visitors: []platformtest.VisitorConversation{e.on("full session", e.full), e.on("its child", e.child)},
			Guest: e.on("read-only guest", e.readOnly), Owner: e.on("owner", "owner-main"), Lark: e.on("Lark /agent", e.lark),
			Inbox: e.on("Inbox", e.inbox), Chat: e.on("owner's Lark chat", e.chat)}.Check(t)
	}
	t.Run("before restart", check)
	t.Run("visitor keeps", func(t *testing.T) {
		platformtest.CheckVisitorKeeps(t, e.on("full session", e.full), larkxdm.ReplyTool, func() int { return len(e.f.appParams(AppChannels, ChannelsSend)) })
	})
	e.s.knowledge.End() // a restart reads the origins and larkx's book back from the database
	e.s = e.service(e.s.knowledge.Dir())
	t.Run("after restart", check)
}
