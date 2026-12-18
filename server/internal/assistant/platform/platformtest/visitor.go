package platformtest

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/kb"
	"github.com/nwverse/persona/server/internal/proto"
)

// VisitorPrivate is the owner's data only the owner's own conversations read (larkxdm/visitor.go), one marker per
// place it is kept: the first five are within reach of the read-only guest tier.
var VisitorPrivate = []string{"VIEW-PRIVATE", "GUESS-PRIVATE", "QUOTE-PRIVATE", "LINK-PRIVATE", "DOC-SENSITIVE", "DECISION-PRIVATE", "RULE-PRIVATE"}

// SeedVisitorKB puts into eng a person whose profile has shared facts and commitments and private views and guesses,
// a sensitive document and a shared one.
func SeedVisitorKB(t testing.TB, eng *kb.Engine, at time.Time) {
	t.Helper()
	if err := eng.Store.PutPerson(&kb.Person{ID: "p1", Name: "Example Person"}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.ApplyExtension(kb.KindPerson, "p1", kb.Update{Profile: &kb.PersonProfile{
		Facts:       []kb.ProfileItem{{Text: "FACT-SHARED", Sources: []string{"chats/dm-a"}}},
		Views:       []kb.ProfileItem{{Text: "VIEW-PRIVATE", Sources: []string{"user"}}},
		Inferences:  []kb.ProfileItem{{Text: "GUESS-PRIVATE", Basis: "a guess", Sources: []string{"chats/dm-a"}}},
		Commitments: []kb.ProfileCommitment{{Text: "COMMIT-SHARED", Owes: "user", Sources: []string{"chats/dm-a"}}},
	}}, kb.ExtensionWrite{Extension: "people"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"DOC-SENSITIVE", "DOC-SHARED"} {
		if err := eng.Store.PutItem(&kb.Item{ID: strings.ToLower(id), Kind: kb.KindDoc, Title: id, Sensitive: id == "DOC-SENSITIVE",
			Source: "manual", BodyState: "ready", Content: id + " body", Summary: id + " body", At: at, Seen: at}); err != nil {
			t.Fatal(err)
		}
	}
}

// VisitorTranscript is what session.items answers for the owner's main conversation and an Agent: the shared words of
// each and a private profile line one of them quotes.
func VisitorTranscript(at time.Time) []proto.Item {
	return []proto.Item{{ID: "m1", Seq: 1, Role: "user", Kind: proto.KindText, Text: "OWNER-WORDS", TS: at},
		{ID: "m2", Seq: 2, Role: "assistant", Kind: proto.KindText, TS: at,
			Text: "MAIN-SHARED AGENT-SHARED\n- [用户原话] QUOTE-PRIVATE"}} // i18n-ignore: the marker kb.PrivateProfileLine matches
}

// SeedVisitorStore puts into database the to-do "todo_visitor" and the owner's personal decision and a rule of their
// rulebook "private-rules" (VisitorEntries).
func SeedVisitorStore(t testing.TB, database *db.DB, at time.Time) {
	t.Helper()
	if err := database.CreateTodo(t.Context(), db.TodoRow{ID: "todo_visitor", Title: "TODO-SHARED", ItemType: db.ItemTypeTask, Origin: "owner-main", CreatedAt: at, UpdatedAt: at}); err != nil {
		t.Fatal(err)
	}
	for _, entry := range VisitorEntries(at) {
		if _, err := database.AppendAssistantEntry(t.Context(), entry); err != nil {
			t.Fatal(err)
		}
	}
}

// VisitorApp is one app call a visitor check answers: the owner's phone (one tool, whose answer is private) and the
// chat a conversation answers in.
type VisitorApp struct {
	App, Method string
	Answer      func(json.RawMessage) (any, error)
}

// VisitorApps are the app calls a visitor check answers.
func VisitorApps() []VisitorApp {
	return []VisitorApp{
		{assistantwire.AppPhone, assistantwire.PhoneTools, func(json.RawMessage) (any, error) {
			return map[string]any{"tools": []proto.Tool{{Name: "phone_contacts_search"}}}, nil
		}},
		{assistantwire.AppPhone, assistantwire.PhoneCall, func(json.RawMessage) (any, error) { return proto.TextResult("PHONE-PRIVATE", false), nil }},
		{assistantwire.AppChannels, assistantwire.ChannelsSend, func(json.RawMessage) (any, error) { return map[string]any{"ok": true}, nil }},
	}
}

// VisitorEntries are the owner's personal decision and a rule of their rulebook "private-rules".
func VisitorEntries(at time.Time) []proto.AssistantEntry {
	entries := []proto.AssistantEntry{
		{ID: "e1", Type: "decision", Text: "DECISION-PRIVATE", Decision: &proto.AssistantEntryDecision{Options: []string{"Yes"}, Selected: []string{"Yes"}}},
		{ID: "e2", Type: "rule", Text: "RULE-PRIVATE", Rule: &proto.AssistantEntryRule{Rulebook: "private-rules", Group: "general", Key: "owner-rule"}},
	}
	for i := range entries {
		e := &entries[i]
		e.Status, e.Trust, e.By, e.At, e.Quote = "active", "user_verbatim", "user", at, "as the owner said"
		e.Source, e.Scope = proto.AssistantEntrySource{Machine: "server", Message: string(e.ID)}, proto.AssistantEntryScope{Personal: true, Executor: "assistant"}
	}
	return entries
}

// VisitorConversation is a conversation a check reaches as its computer does: MCP is its mcp.call, Tools its mcp.tools;
// Todo is the to-do the owner's data has a private link on.
type VisitorConversation struct {
	Who   string
	MCP   func(name, args string) proto.ToolResult
	Tools func() []string
	Todo  string
	// PersonalMemory says whether the conversation's context gets the owner's personal memory.
	PersonalMemory func() bool
}

// Call is c's mcp.call of name with args: the result's text, and whether it is an error.
func (c VisitorConversation) Call(name, args string) (string, bool) {
	res := c.MCP(name, args)
	var text strings.Builder
	for _, part := range res.Content {
		text.WriteString(part.Text)
	}
	return text.String(), res.IsError
}

// CheckReads checks what c reads of the owner's: every shared marker it can reach, and the private ones only if
// private (the owner's own conversations). A guest has only the read-only tier (kb, Agents and to-dos).
func (c VisitorConversation) CheckReads(t testing.TB, guest, private bool) {
	t.Helper()
	read := func(name, args string, shared ...string) string {
		out, refused := c.Call(name, args)
		for _, w := range shared {
			if refused || !strings.Contains(out, w) {
				t.Errorf("%s %s lost %q (refused %v):\n%s", c.Who, name, w, refused, out)
			}
		}
		return out
	}
	all := read("kb_get", `{"kind":"people","id":"p1"}`, "FACT-SHARED", "COMMIT-SHARED") + read("kb_list", `{"kind":"docs"}`, "DOC-SHARED") +
		read("agent_read", `{"machine":"server","session_id":"agent-1","turns":5}`, "AGENT-SHARED") + read("task_get", `{"id":"`+c.Todo+`"}`, "TODO-SHARED")
	privates := VisitorPrivate[:5]
	if !guest {
		all += read("conversation_read", `{"id":"owner-main","turns":5}`, "MAIN-SHARED") + read("kb_get", `{"kind":"docs","id":"doc-sensitive"}`) +
			read("task_links", `{"id":"`+c.Todo+`","action":"list"}`) + read("decisions_query", `{"scope":{"personal":true}}`) +
			read("rulebook_read", `{"rulebook":"private-rules"}`)
		privates = VisitorPrivate
	}
	for _, p := range privates {
		if strings.Contains(all, p) != private {
			t.Errorf("%s reads %s: %v, want %v:\n%s", c.Who, p, !private, private, all)
		}
	}
}

// CheckClosed checks that the owner's private surfaces are neither listed to c, a visitor's conversation, nor run for
// it, that what it keeps is listed, and that a connector call from it is neither the owner's nor from the owner's main
// space (ext's record).
func (c VisitorConversation) CheckClosed(t testing.TB, ext *VisitorExt) {
	t.Helper()
	tools := c.Tools()
	for _, name := range []string{"mail_list", "lark_chats", "extx_notes", "phone_contacts_search", "persona_settings", "list_places",
		"save_place", "inbox_folders", "inbox_replay", "inbox_reconcile", "message_send", "file_transfer", "a2a_sessions", "kb_folder_read"} {
		if slices.Contains(tools, name) {
			t.Errorf("%s lists %s", c.Who, name)
		}
		if out, refused := c.Call(name, `{}`); !refused || !strings.Contains(out, "not available in a visitor's conversation") {
			t.Errorf("%s ran %s: %s", c.Who, name, out)
		}
	}
	for _, name := range []string{"calendar_events", "kb_get", "kb_search", "conversations_list", "conversation_read", "agents_list",
		"agent_read", "task_get", "todo_list", "conversation_new", "conversation_send", "agent_start", "task_plan"} {
		if !slices.Contains(tools, name) {
			t.Errorf("%s lost %s", c.Who, name)
		}
	}
	if out, refused := c.Call("owner_messages", `{"query":"OWNER-WORDS"}`); !refused || strings.Contains(out, "OWNER-WORDS") {
		t.Errorf("%s read the owner's words: %s", c.Who, out)
	}
	if _, refused := c.Call("calendar_events", `{}`); refused || ext.Last() != "calendar_events owner=false main=false" {
		t.Errorf("%s calls a connector as %q", c.Who, ext.Last())
	}
}

// VisitorBoundary is the conversations of a hub that has the owner's private data VisitorPrivate names: a private-DM
// visitor's (its full session and what it opened), the read-only guest tier, the owner's own (main, and a Lark chat
// with the channel origin a visitor's full session has too), a Lark /agent and an Inbox one; Ext is the extensions
// they reach.
type VisitorBoundary struct {
	Ext                             *VisitorExt
	Visitors                        []VisitorConversation
	Guest, Owner, Chat, Lark, Inbox VisitorConversation
}

// Check checks that the visitors and the guest read like an outward conversation, that the visitors' private surfaces
// are closed and they get none of the owner's personal memory, and that the owner, Lark /agent and the Inbox keep what
// they had.
func (b VisitorBoundary) Check(t *testing.T) {
	for _, v := range b.Visitors {
		t.Run(v.Who, func(t *testing.T) {
			v.CheckReads(t, false, false)
			v.CheckClosed(t, b.Ext)
			if v.PersonalMemory() {
				t.Error("it gets the owner's personal memory")
			}
		})
	}
	t.Run(b.Guest.Who, func(t *testing.T) { b.Guest.CheckReads(t, true, false) })
	t.Run("owner, Lark agent and Inbox unchanged", func(t *testing.T) {
		for _, owner := range []VisitorConversation{b.Owner, b.Chat} {
			owner.CheckReads(t, false, true)
			if !owner.PersonalMemory() {
				t.Errorf("%s lost the owner's personal memory", owner.Who)
			}
			tools := owner.Tools()
			for _, name := range []string{"mail_list", "persona_settings", "phone_contacts_search", "extx_notes", "list_places", "inbox_folders"} {
				if !slices.Contains(tools, name) {
					t.Errorf("%s lost %s", owner.Who, name)
				}
			}
		}
		for _, c := range []VisitorConversation{b.Owner, b.Chat, b.Lark} {
			if out, refused := c.Call("mail_list", `{}`); refused || b.Ext.Last() != "mail_list owner=true main=true" {
				t.Errorf("%s mail_list = %s as %q", c.Who, out, b.Ext.Last())
			}
		}
		if out, _ := b.Lark.Call("kb_get", `{"kind":"people","id":"p1"}`); strings.Contains(out, "VIEW-PRIVATE") || !strings.Contains(out, "FACT-SHARED") {
			t.Errorf("Lark /agent kb_get:\n%s", out)
		}
		if out, refused := b.Inbox.Call("persona_settings", `{"action":"list"}`); !refused || strings.Contains(out, "visitor") {
			t.Errorf("Inbox persona_settings = %s", out)
		}
	})
}

// CheckVisitorKeeps checks that a visitor's full session still talks with the owner's main conversation ("owner-main")
// and answers the visitor through reply, its own reviewed tool: sent says how many answers went out.
func CheckVisitorKeeps(t *testing.T, full VisitorConversation, reply string, sent func() int) {
	t.Helper()
	if out, refused := full.Call("conversation_send", `{"id":"owner-main","text":"the visitor asks for the status"}`); refused {
		t.Errorf("conversation_send: %s", out)
	}
	if !slices.Contains(full.Tools(), reply) {
		t.Errorf("the full session lost %s", reply)
	}
	if out, refused := full.Call(reply, `{"request_id":"req_ou_full","text":"The project is on track."}`); refused || sent() != 1 {
		t.Errorf("%s = %s, sent %d", reply, out, sent())
	}
}
