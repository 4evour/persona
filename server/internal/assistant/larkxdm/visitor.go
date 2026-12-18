package larkxdm

import (
	"slices"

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

// A VisitorStep is what the assistant tells of one session on the way back from a session (VisitorOf): whether it is a
// visitor's own (a full session or guest, one noted a visitor's, or one that cannot be told), the sessions it came
// from (machine and id: the conversation that opened it, what started an Agent), and whether nothing tells where it
// came from.
type VisitorStep struct {
	Visitor bool
	From    [][2]string
	Untold  bool
}

// visitorDepth bounds how many sessions VisitorOf looks at; past it, a session is taken for a visitor's.
const visitorDepth = 64

// VisitorOf says whether session on machine is a visitor's: it or a session it came from, however far back (step tells
// of each), or one starting says is a visitor's start under way (untold: nothing tells where it came from). A cycle is
// walked once; a chain too long to walk fails closed.
func VisitorOf(machine, session string, step func(machine, session string) VisitorStep, starting func(machine, session string, untold bool) bool) bool {
	next, seen := [][2]string{{machine, session}}, map[string]bool{}
	for ; len(next) > 0 && len(seen) < visitorDepth; next = next[1:] {
		m, id := next[0][0], next[0][1]
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		st := step(m, id)
		if st.Visitor || starting(m, id, st.Untold && len(st.From) == 0) {
			return true
		}
		next = append(next, st.From...)
	}
	return len(next) > 0
}

// VisitorRefusal is the answer to a visitor's conversation or Agent calling a tool it may not have.
func VisitorRefusal(name string) proto.ToolResult {
	return proto.TextResult(name+" is not available in a visitor's conversation: it is the owner's own, reaching their data or acting for them", true)
}
