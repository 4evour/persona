package larkxdm

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/nwverse/persona/server/internal/assistant/requestrole"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/guestworkspace"
	"github.com/nwverse/persona/server/internal/proto"
)

// A visitor's conversation is the full Persona session a private-DM visitor holds, and every conversation it opens or
// schedules; a visitor's Agent is one such a conversation, or another visitor's Agent, started. The assistant tells
// them by where they came from, and keeps that across restarts (outward_reader.go). They work with the owner's
// projects, to-dos, conversations and Agents, reading them as an outward conversation does, and they have only the
// tools for that: an allow-list, so a tool not on it is neither listed to them nor run for them, whatever adds it.
// Off it are all of the owner's own surfaces: mail and the owner's chats (Lark, iMessage, message_send; ReplyTool is
// the conversation's way back to the visitor), the owner's phone and computers (phone_, iphone_, computer_, browser_),
// Persona's settings and saved places, the Inbox, the knowledge base's private folders and Agent notes, file
// transfers, A2A peers, and every tool the extensions and connectors serve, the calendar included.

// visitorConversationTools are what a visitor's conversation keeps: the reply to the visitor and the read-only tier
// (and a guest's granted workspace reads), the owner's main-space conversations, Agents started for the work and
// planned tasks, and follow-ups of its own.
var visitorConversationTools = []string{"conversations_list", "conversation_read", "conversation_new", "conversation_send",
	"agent_start", "task_plan", "task_plan_withdraw", "schedule_followup", "list_followups", "cancel_followup", "expand_event"}

// visitorAgentTools are what a visitor's Agent keeps besides those every Agent reports with (AgentToolNames):
// coordinating with the Agents on its machine and spawning or dispatching its own.
var visitorAgentTools = []string{"resource_status", "resource_acquire", "resource_get", "resource_renew", "resource_release",
	"resource_cancel", "expand_event", "task_spawn", "dispatch_start", "dispatch_read", "task_plan", "task_review"}

// VisitorAllows says whether a visitor's conversation (assistant) or Agent may have tool name.
func VisitorAllows(name string, assistant bool) bool {
	if !assistant {
		return slices.Contains(assistantwire.AgentToolNames, name) || slices.Contains(visitorAgentTools, name)
	}
	return name == ReplyTool || IsReadOnlyTool(name) || slices.Contains(guestworkspace.Names(), name) ||
		slices.Contains(visitorConversationTools, name)
}

// VisitorTools is tools as a session has them: for a visitor's conversation (assistant) or Agent, a copy with only
// those it may have.
func VisitorTools(tools []proto.Tool, assistant, visitor bool) []proto.Tool {
	if !visitor {
		return tools
	}
	return slices.DeleteFunc(slices.Clone(tools), func(t proto.Tool) bool { return !VisitorAllows(t.Name, assistant) })
}

// visitorDepth bounds how many sessions VisitorOf looks at; past it, a session is taken for a visitor's.
const visitorDepth = 64

// Unsure is VisitorOf's answer for a session nothing says is a visitor's when what would tell cannot be read, a chain
// is too long to walk, or a visitor's start may have made it (Service.VisitorKept). It reads as a visitor's does and
// notes no visitor's mark until it can be told (VisitorCall); it is no visitor's tree.
const Unsure = "?"

// VisitorOf is whose tree session on canonical machine is: the root (the visitor's full session or guest) that its own
// record, or that of a session it came from however far back, names; Unsure; "" when it is none of theirs. step tells
// of each session the root its record names (a guest: itself; one noted a visitor's: its root), whether what tells
// could not be read, the sessions it came from (canonical machine and id) and whether nothing tells where it came
// from; kept tells what larkx's books keep of it (Service.VisitorKept), whose suspicion counts only for a session
// nothing tells where it came from. A cycle is walked once.
func VisitorOf(ctx context.Context, machine, session string,
	step func(machine, session string) (root string, unknown bool, from [][2]string, untold bool),
	kept func(ctx context.Context, machine, session string) (root string, suspect bool, err error)) string {
	next, seen, unsure := [][2]string{{machine, session}}, map[string]bool{}, false
	for ; len(next) > 0 && len(seen) < visitorDepth; next = next[1:] {
		m, id := next[0][0], next[0][1]
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		root, unknown, from, untold := step(m, id)
		books, suspect, err := kept(ctx, m, id)
		if unknown = unknown || err != nil || suspect && untold && len(from) == 0; root == "" {
			root = books
		}
		if root != "" {
			return root
		}
		unsure, next = unsure || unknown, append(next, from...)
	}
	if unsure || len(next) > 0 {
		return Unsure
	}
	return ""
}

// visitorMarks are the tools whose call notes a visitor's mark on what it opens, schedules or starts: one from a
// session that is Unsure waits until it can be told.
var visitorMarks = []string{"conversation_new", "schedule_followup", "schedule_routine", "agent_start", "task_plan", "task_spawn", "dispatch_start"}

// VisitorCall is ctx of a call of tool name with args from a conversation (assistant) or Agent of root's tree (VisitorOf;
// "" none), marked so (requestrole.WithVisitor), root, and the answer when the call may not run: a tool not on its
// allow-list; one noting a visitor's mark while root is Unsure (a passing state: the call may be made again); a
// follow-up that would wake on, fill or post to the owner's chats and Inbox.
func VisitorCall(ctx context.Context, name string, args json.RawMessage, assistant bool, root string) (context.Context, string, proto.ToolResult, bool) {
	res, refused := visitorRefuses(name, args, assistant, root)
	return requestrole.WithVisitor(ctx, root), root, res, refused
}

func visitorRefuses(name string, args json.RawMessage, assistant bool, root string) (proto.ToolResult, bool) {
	var a map[string]json.RawMessage
	switch {
	case root == "":
		return proto.ToolResult{}, false
	case !VisitorAllows(name, assistant):
		return VisitorRefusal(name), true
	case root == Unsure && slices.Contains(visitorMarks, name):
		return proto.TextResult(name+" cannot run now: whose conversation this is cannot be told yet (what says so cannot be read, "+
			"or a start on its computer is under way); nothing was changed, try again shortly", true), true
	case name == "schedule_followup" && (json.Unmarshal(args, &a) != nil || slices.ContainsFunc([]string{"wake_on", "inbox", "inbox_source",
		"inbox_folder", "delivery"}, func(k string) bool { return len(a[k]) > 0 && string(a[k]) != "null" })):
		return proto.TextResult("a visitor's follow-up cannot wake on, fill or post to the owner's chats or Inbox (wake_on, inbox, delivery)", true), true
	}
	return proto.ToolResult{}, false
}

// VisitorRefusal is the answer to a visitor's conversation or Agent calling a tool it may not have.
func VisitorRefusal(name string) proto.ToolResult {
	return proto.TextResult(name+" is not available in a visitor's conversation: it is the owner's own, reaching their data or acting for them", true)
}
