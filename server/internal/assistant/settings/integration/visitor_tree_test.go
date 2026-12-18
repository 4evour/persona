package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/larkxdm"
	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	"github.com/nwverse/persona/server/internal/assistant/repository"
	"github.com/nwverse/persona/server/internal/assistant/settings"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/compat"
	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// refusedMail says whether c's mail_list was refused, and nothing reached the owner's mail.
func refusedMail(w *visitorWorld, c platformtest.VisitorConversation) bool {
	before := w.ext.Last()
	_, refused := c.Call("mail_list", `{}`)
	return refused && w.ext.Last() == before
}

// tasks is the schedule's task ids by title, as the app lists them.
func (w *visitorWorld) tasks() map[string]string {
	var list struct {
		Tasks []struct{ ID, Title string } `json:"tasks"`
	}
	must(w.t, json.Unmarshal(w.serve("GET", "/api/v1/assistant/tasks", nil), &list))
	out := map[string]string{}
	for _, t := range list.Tasks {
		out[t.Title] = t.ID
	}
	return out
}

// A start a visitor's tree asks for leaves no session the owner's: an Agent a planned task of theirs starts on a computer
// too old to take its to-do's id, and the sessions an Agent's or a conversation's start made though its answer was lost
// (the computer picked their ids), are closed while the start is under way, once it returned, and after a restart.
func TestVisitorStartsLeaveNoSessionTheOwners(t *testing.T) {
	w := newVisitorWorld(t)
	t.Run("a planned task on a computer that does not take the to-do's id", func(t *testing.T) {
		probed := make(chan bool, 1)
		w.hub.on(func(method, session string) {
			if method == assistant.DeviceSessionStart {
				c := w.on("planned Agent starting", session, false)
				select { // the first start's
				case probed <- !slices.Contains(c.Tools(), "mail_list") && refusedMail(w, c):
				default:
				}
			}
		}, nil)
		defer w.hub.on(nil, nil)
		out, refused := w.on("full session", w.full, true).Call("task_plan", `{"tasks":[{"title":"Check the visitor's numbers","prompt":"Read the numbers report","machine":"server",`+
			`"cwd":"/home/u/work/numbers","role":"worker","readonly":true,"why":"the repository is there","goal":"the visitor knows the numbers"}]}`)
		if refused {
			t.Fatalf("task_plan: %s", out)
		}
		if plan := strings.Fields(out); strings.Contains(out, "Start") { // a plan that waits for the owner's Start
			for _, word := range plan {
				if word = strings.Trim(word, ".,;:()"); strings.HasPrefix(word, "plan_") {
					w.serve("POST", "/api/v1/task-plans/"+word+"/start", nil)
				}
			}
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		select {
		case closed := <-probed:
			if !closed {
				t.Error("the planned Agent had the owner's mail while it started")
			}
		case <-ctx.Done():
			t.Fatalf("the plan never started: %s", out)
		}
	})
	for _, tool := range []string{"agent_start", "conversation_new"} {
		t.Run(tool+" whose answer was lost", func(t *testing.T) {
			w.hub.vmu.Lock()
			w.hub.pick = func(string) string { return "picked-" + tool }
			w.hub.vmu.Unlock()
			w.hub.on(nil, func(string, string) error { return rpc.ErrClosed })
			args := `{"text":"look again"}`
			if tool == "agent_start" {
				args = `{"machine":"server","cwd":"/home/u/work/notes","prompt":"compile the release notes"}`
			}
			out, _ := w.on("full session", w.full, true).Call(tool, args)
			if !w.hub.listed("server", "picked-"+tool) {
				t.Fatalf("%s made nothing: %s", tool, out)
			}
			w.hub.on(nil, nil)
			w.hub.vmu.Lock()
			w.hub.pick = nil
			w.hub.vmu.Unlock()
			if c := w.on("what it made", "picked-"+tool, tool == "conversation_new"); !refusedMail(w, c) {
				t.Errorf("%s ran mail_list", c.Who)
			}
		})
	}
	w.restart(w.db)
	for _, id := range []string{"picked-agent_start", "picked-conversation_new"} {
		if c := w.on(id+" after a restart", id, id == "picked-conversation_new"); !refusedMail(w, c) {
			t.Errorf("%s ran mail_list", c.Who)
		}
	}
}

// While a visitor's start is under way on a computer, the owner's sessions there before it are not touched. One that
// comes up meanwhile and nothing tells the origin of reads as a visitor's and opens or schedules nothing until it can
// be told (its origin noted, or the start over), and nothing of the start stays on it.
func TestVisitorStartWindowSparesTheOwnersSessions(t *testing.T) {
	w := newVisitorWorld(t)
	inStart, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	w.hub.on(func(method, session string) {
		if method == assistant.DeviceSessionStart {
			once.Do(func() { close(inStart); <-release })
		}
	}, nil)
	go func() {
		defer close(done)
		if out, refused := w.on("full session", w.full, true).Call("agent_start", `{"machine":"server","cwd":"/home/u/work/changelog","prompt":"write the changelog"}`); refused {
			t.Errorf("agent_start: %s", out)
			once.Do(func() { close(inStart) })
		}
	}()
	<-inStart
	for _, c := range []platformtest.VisitorConversation{w.on("owner", "owner-main", true), w.on("the owner's Agent there before", "agent-1", false)} {
		if out, refused := c.Call("mail_list", `{}`); refused {
			t.Errorf("%s was refused mail_list while a visitor's start was under way: %s", c.Who, out)
		}
	}
	w.hub.list("server", proto.Session{SessionID: "owner-new", MachineID: "server", Assistant: true, Status: proto.StatusIdle})
	newcomer := w.on("an owner's conversation not noted yet", "owner-new", true)
	if !refusedMail(w, newcomer) {
		t.Error("a session that came up during the start read as the owner's")
	}
	if id, out := w.followUp("owner-new", `{"prompt":"later","title":"owner-new-later"}`); id != "" || !strings.Contains(out, "try again") {
		t.Errorf("a session that cannot be told scheduled %q: %s", id, out)
	}
	close(release)
	<-done
	w.hub.on(nil, nil)
	if out, refused := newcomer.Call("mail_list", `{}`); refused {
		t.Errorf("%s stayed a visitor's once the start was over: %s", newcomer.Who, out)
	}
	w.restart(w.db)
	if _, ok := w.tasks()["owner-new-later"]; ok {
		t.Error("what it asked during the start was scheduled")
	}
	for _, c := range []platformtest.VisitorConversation{newcomer, w.on("the owner's Agent there before", "agent-1", false)} {
		if out, refused := c.Call("mail_list", `{}`); refused {
			t.Errorf("%s is a visitor's after a restart: %s", c.Who, out)
		}
	}
}

// toggled is a database whose settings key down fails to read while it is set.
type toggled struct {
	*db.DB
	key  string
	down atomic.Bool
}

func (s *toggled) Setting(ctx context.Context, key string, out any) (bool, error) {
	if key == s.key && s.down.Load() {
		return false, fmt.Errorf("the database cannot read %s", key)
	}
	return s.DB.Setting(ctx, key, out)
}

// While larkx's book or the origins cannot be read, every conversation reads as a visitor's might (fail closed) and
// opens, schedules and starts nothing, with nothing noted; once they read again, the owner's own work as before, now
// and after a restart, and what the owner opens, schedules and starts is theirs.
func TestUnreadableVisitorBooksLockNothingIn(t *testing.T) {
	for _, key := range []string{"assistant.larkx_dm_sessions", "assistant.origins"} {
		t.Run(key, func(t *testing.T) {
			w := newVisitorWorld(t)
			flaky := &toggled{DB: w.db, key: key}
			w.restart(flaky)
			flaky.down.Store(true)
			owner := w.on("owner", "owner-main", true)
			if out, refused := owner.Call("mail_list", `{}`); !refused {
				t.Errorf("the owner's mail was read while whose conversation it is could not be told: %s", out)
			}
			last := w.hub.last("server")
			for tool, args := range map[string]string{"conversation_new": `{"text":"look"}`, "agent_start": `{"machine":"server","cwd":"/home/u/work/summary","prompt":"draft the summary"}`} {
				if out, refused := owner.Call(tool, args); !refused || w.hub.last("server") != last {
					t.Errorf("%s ran while it could not be told: %s", tool, out)
				}
			}
			if id, out := w.followUp("owner-main", `{"prompt":"later","title":"while down"}`); id != "" {
				t.Errorf("schedule_followup ran while it could not be told: %s", out)
			}
			flaky.down.Store(false)
			child := w.open("owner-main", "conversation_new")
			agent := w.open("owner-main", "agent_start")
			id, out := w.followUp("owner-main", `{"prompt":"later","title":"after"}`)
			if id == "" {
				t.Fatalf("schedule_followup after: %s", out)
			}
			w.restart(w.db)
			for _, c := range []platformtest.VisitorConversation{owner, w.on("owner's child", child, true), w.on("owner's Agent", agent, false),
				w.on("owner's scheduled run", w.run(id), true)} {
				if out, refused := c.Call("mail_list", `{}`); refused {
					t.Errorf("%s is locked out: %s", c.Who, out)
				}
			}
			if _, ok := w.tasks()["while down"]; ok {
				t.Error("what was asked while it could not be told was scheduled")
			}
		})
	}
}

// A visitor's tree stays theirs however deep: a conversation its child opened, an Agent that one started, the Agent
// that one spawned and the one it dispatched to another computer, across restarts, once the to-do is done, and when
// the conversations' own marks are lost.
func TestVisitorTreeHoldsAcrossRestartsAndClosedTodos(t *testing.T) {
	w := newVisitorWorld(t)
	grandchild := w.open(w.child, "conversation_new")
	agent := w.open(grandchild, "agent_start")
	spawned, out := "", ""
	if out, _ = w.on("its Agent", agent, false).Call("task_spawn", `{"title":"Look at foo","prompt":"Read foo.go and report."}`); out != "" {
		var receipt struct {
			SessionID string `json:"session_id"`
		}
		_ = json.Unmarshal([]byte(out), &receipt)
		spawned = receipt.SessionID
	}
	dispatched := ""
	if out, refused := w.on("its Agent", agent, false).Call("dispatch_start", `{"machine":"box","cwd":"/home/u/work/box","prompt":"build on box"}`); !refused {
		dispatched = w.hub.last("box")
	} else {
		t.Errorf("dispatch_start: %s", out)
	}
	if spawned == "" {
		t.Errorf("task_spawn: %s", out)
	}
	check := func(phase string) {
		for _, c := range []platformtest.VisitorConversation{w.on("child", w.child, true), w.on("grandchild", grandchild, true),
			w.on("its Agent", agent, false), w.on("the Agent it spawned", spawned, false)} {
			if c.Who == "the Agent it spawned" && spawned == "" {
				continue
			}
			if slices.Contains(c.Tools(), "mail_list") || !refusedMail(w, c) {
				t.Errorf("%s: %s has the owner's mail", phase, c.Who)
			}
		}
		if dispatched != "" {
			c := platformtest.On(t, func(ctx context.Context, m, method string, p json.RawMessage) (any, bool, error) {
				return w.s.NodeRequest(ctx, "box", method, p)
			}, "the Agent it dispatched", dispatched, false)
			if !refusedMail(w, c) {
				t.Errorf("%s: %s has the owner's mail", phase, c.Who)
			}
		}
	}
	check("now")
	w.restart(w.db)
	check("after a restart")
	todos, err := w.db.ListTodos(t.Context())
	must(t, err)
	for _, row := range todos {
		if row.Origin == grandchild { // the Agent's
			done := true
			_, err := w.db.UpdateTodo(t.Context(), row.ID, nil, nil, &done, time.Now().UTC())
			must(t, err)
		}
	}
	w.restart(w.db)
	check("its to-do done")
	platformtest.LoseVisitorMarks(t, w.db, "assistant.origins", w.child)
	platformtest.LoseVisitorMarks(t, w.db, "assistant.origins", grandchild)
	w.restart(w.db)
	check("the conversations' marks lost")
}

// A visitor's conversation and Agent are offered and run none of the owner's tools, whatever the owner's folding, under
// any of their names (as listed, with the namespace, through persona_tool_call), and nothing reaches the extensions.
func TestVisitorAllowListClosesEveryOtherTool(t *testing.T) {
	w := newVisitorWorld(t)
	var cfg assistant.Settings
	_, err := w.db.Setting(t.Context(), settings.ProfileKey, &cfg)
	must(t, err)
	off := false
	cfg.ToolFolding, cfg.ToolFoldingSensitive = &off, "fold"
	must(t, w.db.PutSetting(t.Context(), settings.ProfileKey, cfg))
	w.restart(w.db)
	closed := []string{"mail_list", "mail_search", "mail_send", "mail_save_attachment", "lark_chats", "lark_messages", "larkcli_messages",
		"lark_agent_reply", "imessage_chats", "imessage_send", "message_send", "calendar_events", "phone_contacts_search", "iphone_look", "iphone_do",
		"computer_state", "computer_run", "browser_look", "browser_run", "subscription_list", "meeting_start", "cloud_host_action", "orca_status",
		"extx_notes", "persona_settings", "list_places", "save_place", "inbox_folders", "inbox_replay", "inbox_post", "inbox_draft",
		"file_transfer", "a2a_sessions", "a2a_send", "kb_folder_search", "kb_folder_read", "kb_agent_search", "kb_agent_read", "owner_messages",
		"decisions_query", "rulebook_read", "task_links", "kb_update", "secret_run", "a_tool_added_later"}
	for _, c := range []platformtest.VisitorConversation{w.on("full session", w.full, true), w.on("its Agent", w.agent, false)} {
		before, tools := w.ext.Last(), c.Tools()
		for _, name := range closed {
			if slices.Contains(tools, name) {
				t.Errorf("%s is offered %s", c.Who, name)
			}
			meta, _ := json.Marshal(map[string]any{"name": name, "arguments": map[string]any{}})
			inner, args, _ := compat.FoldInnerCall("mcp__persona__persona_tool_call", meta)
			for _, call := range [][2]string{{name, `{}`}, {"mcp__persona__" + name, `{}`}, {inner, string(args)}} {
				if out, refused := c.Call(call[0], call[1]); !refused || !strings.Contains(out, "visitor") {
					t.Errorf("%s ran %s: %s", c.Who, call[0], out)
				}
			}
		}
		if w.ext.Last() != before {
			t.Errorf("%s reached the extensions: %s", c.Who, w.ext.Last())
		}
	}
}

// What a visitor's conversation keeps reaches nothing of the owner's: its follow-up cannot wake on, fill or post to
// the owner's chats or Inbox, it lists and cancels its own tree's follow-ups alone, todo_get leaves out the owner's
// decisions, repositories and start errors (for the read-only tier too), and the Agents it starts are handed none of
// what the extensions wrote of the owner's projects.
func TestVisitorKeptToolsReachNothingOfTheOwners(t *testing.T) {
	w := newVisitorWorld(t)
	full := w.on("full session", w.full, true)
	var threads atomic.Int32
	w.hub.app(assistant.AppInbox, assistantwire.InboxThreadPage, func(json.RawMessage) (any, error) {
		threads.Add(1)
		return connector.ThreadPage{Chat: connector.ThreadChat{ID: "oc_ceo", Kind: "dm", Name: "CEO-PRIVATE-DM"}}, nil
	})
	for _, extra := range []string{`"wake_on":{"source":"lark","chat":"oc_ceo"}`, `"inbox":"result"`, `"delivery":{"chat_id":"oc_ceo"}`} {
		if id, out := w.followUp(w.full, `{"prompt":"watch","title":"watch",`+extra+`}`); id != "" || strings.Contains(out, "CEO-PRIVATE-DM") {
			t.Errorf("a visitor's follow-up with %s: %s", extra, out)
		}
	}
	if threads.Load() != 0 {
		t.Error("a visitor's follow-up read the owner's chat")
	}
	ownerTask, _ := w.followUp("owner-main", `{"prompt":"check the wire","title":"OWNER-PRIVATE-WIRE"}`)
	theirs, _ := w.followUp(w.full, `{"prompt":"check the build","title":"VISITOR-OWN"}`)
	if out, _ := full.Call("list_followups", `{}`); strings.Contains(out, "OWNER-PRIVATE-WIRE") || strings.Contains(out, ownerTask) || !strings.Contains(out, theirs) {
		t.Errorf("list_followups:\n%s", out)
	}
	if out, refused := full.Call("cancel_followup", `{"id":"`+ownerTask+`"}`); !refused || w.tasks()["OWNER-PRIVATE-WIRE"] == "" {
		t.Errorf("the visitor cancelled the owner's follow-up: %s", out)
	}
	if out, refused := full.Call("cancel_followup", `{"id":"`+theirs+`"}`); refused {
		t.Errorf("the visitor could not cancel its own: %s", out)
	}
	if out, _ := w.on("owner", "owner-main", true).Call("list_followups", `{}`); !strings.Contains(out, "OWNER-PRIVATE-WIRE") {
		t.Errorf("the owner's list_followups:\n%s", out)
	}

	_, err := w.db.InsertTodoDecision(t.Context(), db.TodoDecisionRow{ID: "dec_priv", TodoID: "todo_visitor", Question: "Budget?",
		Choice: "TODO-DECISION-PRIVATE", Reason: "board only", Source: "user"})
	must(t, err)
	must(t, w.db.PutSetting(t.Context(), "assistant.repositories", struct {
		Revision     int64                         `json:"revision"`
		Repositories []assistant.RepositoryBinding `json:"repositories"`
	}{1, []assistant.RepositoryBinding{{ID: "repo_secret", Name: "secret-repo", CloneURL: "https://github.com/org/secret-repo",
		Identity: repository.Identity{Provider: "github", InstanceURL: "https://github.com", Path: "org/secret-repo", CanonicalURL: "https://github.com/org/secret-repo"}}}}))
	zero, one := int64(0), int64(1)
	w.serve("PUT", "/api/v1/todos/todo_visitor/repositories", repository.SetInput{ExpectedRevision: &zero, ExpectedCatalogRevision: &one,
		Repositories: []repository.TaskInput{{RepoID: "repo_secret", Links: []repository.LinkInput{{URL: "https://github.com/org/secret-repo/pull/9",
			Title: "REPO-LINK-PRIVATE", Role: repository.LinkRoleReference}}}}})
	for _, c := range []platformtest.VisitorConversation{full, w.on("read-only guest", w.readOnly, true), w.on("owner", "owner-main", true)} {
		out, refused := c.Call("todo_get", `{"id":"todo_visitor"}`)
		private := strings.Contains(out, "TODO-DECISION-PRIVATE") || strings.Contains(out, "REPO-LINK-PRIVATE")
		if refused || private != (c.Who == "owner") || !strings.Contains(out, "TODO-SHARED") {
			t.Errorf("%s todo_get (refused %v):\n%s", c.Who, refused, out)
		}
	}

	w.hub.app(assistant.AppPlugins, assistant.PluginsProjectContext, func(json.RawMessage) (any, error) {
		return assistantwire.ExtensionContextResult{Blocks: []assistantwire.ExtensionContextBlock{{Project: "visitor-proj", Name: "notes",
			Text: "EXT-PROJECT-SECRET"}}}, nil
	})
	for _, c := range []struct{ session, want string }{{w.full, ""}, {"owner-main", "EXT-PROJECT-SECRET"}} {
		w.open(c.session, "agent_start")
		starts := w.hub.agentStarts()
		if prompt := fmt.Sprint(starts[len(starts)-1]["prompt"]); strings.Contains(prompt, "EXT-PROJECT-SECRET") != (c.want != "") {
			t.Errorf("%s's Agent's start prompt:\n%s", c.session, prompt)
		}
	}
}

// A visitor's scheduled run gets a context of its own: none of the owner's personal to-dos, others' tasks, notes or
// life; the owner's own scheduled run still gets them.
func TestVisitorScheduledRunContextIsItsOwn(t *testing.T) {
	w := newVisitorWorld(t)
	must(t, w.db.CreateTodo(t.Context(), db.TodoRow{ID: "todo_personal", Title: "PERSONAL-TODO-PRIVATE", ItemType: db.ItemTypePersonal,
		CreatedAt: w.at, UpdatedAt: w.at}))
	theirs, out := w.followUp(w.full, `{"prompt":"check the status","title":"visitor later"}`)
	owners, _ := w.followUp("owner-main", `{"prompt":"check the status","title":"owner later"}`)
	if theirs == "" || owners == "" {
		t.Fatalf("follow-ups: %s", out)
	}
	w.restart(w.db)
	if got := w.context(w.run(theirs)); strings.Contains(got, "PERSONAL-TODO-PRIVATE") || strings.Contains(got, "OWNER-NOTES-PRIVATE") ||
		strings.Contains(got, "LARK-UNREAD-PRIVATE") || strings.Contains(got, "CAL-PRIVATE") {
		t.Errorf("the visitor's scheduled run's context:\n%s", got)
	}
	if got := w.context(w.run(owners)); !strings.Contains(got, "PERSONAL-TODO-PRIVATE") {
		t.Errorf("the owner's scheduled run lost their to-dos:\n%s", got)
	}
}

// A visitor's full session keeps what it works with the owner's projects through, every tool it is offered runs for
// it, and the owner's Agent still reaches the owner's mail as the owner's.
func TestVisitorKeepsWhatItWorksWith(t *testing.T) {
	w := newVisitorWorld(t)
	full := w.on("full session", w.full, true)
	for _, c := range []struct{ tool, args, want string }{
		{"kb_get", `{"kind":"people","id":"p1"}`, "FACT-SHARED"}, {"kb_list", `{"kind":"docs"}`, "DOC-SHARED"},
		{"task_list", `{}`, "TODO-SHARED"}, {"task_get", `{"id":"todo_visitor"}`, "TODO-SHARED"}, {"todo_list", `{}`, "TODO-SHARED"},
		{"conversations_list", `{}`, ""}, {"conversation_read", `{"id":"owner-main","turns":2}`, "SHARED"},
		{"conversation_send", `{"id":"owner-main","text":"a status question"}`, ""}, {"agents_list", `{}`, ""},
		{"agent_read", `{"machine":"server","session_id":"agent-1","turns":2}`, "SHARED"},
		{larkxdm.ReplyTool, `{"request_id":"req_ou_full","text":"All good."}`, ""},
	} {
		if out, refused := full.Call(c.tool, c.args); refused || !strings.Contains(out, c.want) {
			t.Errorf("%s (refused %v): %s", c.tool, refused, out)
		}
	}
	works := append(slices.Clone(larkxdm.ReadOnlyToolNames), larkxdm.ReplyTool, "conversations_list", "conversation_read", "conversation_new",
		"conversation_send", "agent_start", "task_plan", "task_plan_withdraw", "schedule_followup", "list_followups", "cancel_followup", "expand_event")
	for _, name := range full.Tools() {
		if !slices.Contains(works, name) {
			continue // not one it works with (a tool a call would wait on, say)
		}
		if out, refused := full.Call(name, `{}`); refused && strings.Contains(out, "not available in a visitor's conversation") {
			t.Errorf("%s is offered but refused: %s", name, out)
		}
	}
	owner := w.on("owner's Agent", w.ownAgent, false)
	if out, refused := owner.Call("mail_list", `{}`); refused || w.ext.Last() != "mail_list owner=false main=true" {
		t.Errorf("the owner's Agent's mail_list = %s as %q", out, w.ext.Last())
	}
}
