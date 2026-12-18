package larkxdm

import (
	"slices"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

// A visitor's conversation and Agent keep what they work with the owner's projects through, and nothing else: the
// owner's own surfaces, a connector's or an extension's tool and a tool nobody listed are all off the allow-list.
func TestVisitorKeepsOnlyItsOwnTools(t *testing.T) {
	closed := []string{"mail_list", "mail_save_attachment", "lark_chats", "larkcli_messages", "lark_agent_reply", "imessage_chats",
		"imessage_send", "message_send", "phone_contacts_search", "iphone_look", "iphone_do", "computer_state", "computer_run",
		"browser_look", "browser_run", "persona_settings", "list_places", "save_place", "inbox_folders", "inbox_replay",
		"inbox_reconcile", "file_transfer", "a2a_sessions", "a2a_send", "kb_folder_read", "kb_agent_search", "kb_agent_read",
		"subscription_list", "meeting_start", "cloud_host_action", "orca_status", "calendar_events", "extx_notes",
		"owner_messages", "decisions_query", "rulebook_read", "task_links", "kb_update", "personal_todo_list", "secret_run", "a_new_tool"}
	for _, name := range closed {
		if VisitorAllows(name, true) || VisitorAllows(name, false) {
			t.Errorf("%s is open to a visitor", name)
		}
	}
	for _, name := range []string{ReplyTool, "kb_get", "kb_search", "kb_list", "conversations_list", "conversation_read",
		"conversation_send", "conversation_new", "agents_list", "agent_read", "agent_start", "task_plan", "task_get", "todo_list",
		"schedule_followup", "workspace_code_read"} {
		if !VisitorAllows(name, true) {
			t.Errorf("%s is closed to a visitor's conversation", name)
		}
	}
	for _, name := range []string{"report_to_supervisor", "todo_decisions", "wait_until", "resource_acquire", "task_spawn", "dispatch_start"} {
		if !VisitorAllows(name, false) || name != "task_spawn" && name != "dispatch_start" && VisitorAllows(name, true) {
			t.Errorf("%s is not an Agent's alone", name)
		}
	}
	tools := []proto.Tool{{Name: "kb_get"}, {Name: "mail_search"}, {Name: ReplyTool}, {Name: "extx_notes"}}
	if got := VisitorTools(tools, true, false); len(got) != len(tools) {
		t.Fatalf("VisitorTools changed another's tools: %v", got)
	}
	kept := VisitorTools(tools, true, true)
	if len(kept) != 2 || !slices.Equal([]string{kept[0].Name, kept[1].Name}, []string{"kb_get", ReplyTool}) || tools[1].Name != "mail_search" {
		t.Fatalf("VisitorTools = %v (input now %v)", kept, tools)
	}
	if res := VisitorRefusal("mail_search"); !res.IsError || res.Content[0].Text == "" {
		t.Fatalf("VisitorRefusal = %+v", res)
	}
}

// VisitorOf walks back from a session through what it came from, once per session, and fails closed past its depth; a
// session nothing tells the origin of is a visitor's only while starting says one of theirs is under way.
func TestVisitorOfWalksBack(t *testing.T) {
	from := map[string][]string{"agent": {"child"}, "child": {"full"}, "loop": {"loop2"}, "loop2": {"loop"}, "owners": {"main"}}
	step := func(_, id string) (visitor bool, came [][2]string, untold bool) {
		for _, f := range from[id] {
			came = append(came, [2]string{"m", f})
		}
		return id == "full", came, id == "untold"
	}
	none := func(string, string, bool) bool { return false }
	if !VisitorOf("m", "agent", step, none) || VisitorOf("m", "owners", step, none) || VisitorOf("m", "loop", step, none) {
		t.Error("the walk back is wrong")
	}
	starting := func(_, _ string, untold bool) bool { return untold }
	if VisitorOf("m", "untold", step, none) || !VisitorOf("m", "untold", step, starting) || VisitorOf("m", "owners", step, starting) {
		t.Error("a start under way is not limited to untold sessions")
	}
	deep := func(_, id string) (bool, [][2]string, bool) { return false, [][2]string{{"m", id + "+"}}, false }
	if !VisitorOf("m", "x", deep, none) {
		t.Error("a chain too long to walk does not fail closed")
	}
}
