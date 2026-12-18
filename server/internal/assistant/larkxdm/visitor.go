package larkxdm

import (
	"slices"
	"strings"

	"github.com/nwverse/persona/server/internal/proto"
)

// A visitor's conversation is the full Persona session a private-DM visitor holds, and every conversation or scheduled
// run it opens (the assistant notes each of them not the owner's, and keeps that across restarts). It works with the
// owner's projects, to-dos, conversations and Agents, reading them as an outward conversation does, but the owner's
// private surfaces are neither listed to it nor run for it: mail and the owner's other chats (the mail and Lark
// connector tools and message_send; ReplyTool stays, as its own way back to the visitor), the owner's phone, Persona's
// settings, saved places, the Inbox, file transfers between the owner's computers, A2A peers, remote knowledge folders
// and the extensions' own tools, which the manager runs only for the owner's main space.
var (
	visitorWithheldPrefixes = []string{"mail_", "lark", "phone_", "inbox_", "a2a_", "kb_folder_"}
	visitorWithheld         = []string{"persona_settings", "list_places", "save_place", "message_send", "file_transfer"}
)

// VisitorWithholds says whether a visitor's conversation is denied tool name; extension says it is an extension's own
// tool.
func VisitorWithholds(name string, extension bool) bool {
	return name != ReplyTool && (extension || slices.Contains(visitorWithheld, name) ||
		slices.ContainsFunc(visitorWithheldPrefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) }))
}

// VisitorTools is a copy of tools without those VisitorWithholds; extension says whether a name is an extension's own.
func VisitorTools(tools []proto.Tool, extension func(string) bool) []proto.Tool {
	return slices.DeleteFunc(slices.Clone(tools), func(t proto.Tool) bool { return VisitorWithholds(t.Name, extension(t.Name)) })
}

// VisitorRefusal is the answer to a visitor's conversation calling one of them.
func VisitorRefusal(name string) proto.ToolResult {
	return proto.TextResult(name+" is not available in a visitor's conversation: it reaches the owner's private data", true)
}
