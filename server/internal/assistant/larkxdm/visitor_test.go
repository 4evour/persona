package larkxdm

import (
	"slices"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

// A visitor's conversation keeps what it works with the owner's projects through and its own reply, and none of the
// owner's private surfaces; an extension's own tool is withheld whatever its name.
func TestVisitorWithholdsTheOwnersPrivateSurfaces(t *testing.T) {
	for _, name := range []string{"mail_search", "mail_send", "mail_save_attachment", "lark_chats", "lark_messages", "larkcli_messages",
		"lark_agent_reply", "phone_contacts_search", "phone_clipboard_get", "phone_notify", "persona_settings", "list_places", "save_place",
		"inbox_folders", "inbox_replay", "inbox_reconcile", "inbox_post", "message_send", "file_transfer", "a2a_sessions", "a2a_send",
		"kb_folder_search", "kb_folder_read"} {
		if !VisitorWithholds(name, false) {
			t.Errorf("%s is open to a visitor", name)
		}
	}
	for _, name := range []string{ReplyTool, "kb_get", "kb_search", "conversations_list", "conversation_read", "conversation_send",
		"conversation_new", "agents_list", "agent_read", "agent_start", "task_plan", "task_get", "todo_list", "calendar_events"} {
		if VisitorWithholds(name, false) {
			t.Errorf("%s is closed to a visitor", name)
		}
	}
	if !VisitorWithholds("calendar_events", true) || VisitorWithholds(ReplyTool, true) {
		t.Error("an extension's own tool must be withheld, the reply tool never")
	}
	tools := []proto.Tool{{Name: "kb_get"}, {Name: "mail_search"}, {Name: ReplyTool}, {Name: "extx_notes"}}
	kept := VisitorTools(tools, func(name string) bool { return name == "extx_notes" })
	if len(kept) != 2 || !slices.Equal([]string{kept[0].Name, kept[1].Name}, []string{"kb_get", ReplyTool}) || tools[1].Name != "mail_search" {
		t.Fatalf("VisitorTools = %v (input now %v)", kept, tools)
	}
	if res := VisitorRefusal("mail_search"); !res.IsError || res.Content[0].Text == "" {
		t.Fatalf("VisitorRefusal = %+v", res)
	}
}
