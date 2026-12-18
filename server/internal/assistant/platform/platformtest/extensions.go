package platformtest

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"

	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/proto"
)

// GuestExt is the extensions' tools for the assistant's guest tests: a connector's two (lark_agent_reply, lark_chats)
// and Cua's (computer_run). The tools it ran are kept in Called, the node's sent-as-user writes in Sent and the
// mail.attachment requests it is asked in Attachments. Its zero value is ready.
type GuestExt struct {
	Called, Sent []string
	Attachments  []proto.MailAttachmentRequest
}

func (e *GuestExt) AgentTools(context.Context, bool) (agents, assistantOnly []proto.Tool) {
	return nil, []proto.Tool{{Name: "computer_run"}, {Name: "lark_chats"}, {Name: "lark_agent_reply"}}
}

func (e *GuestExt) CallTool(_ context.Context, _, _, name string, _ json.RawMessage, _ bool) (proto.ToolResult, bool) {
	if name == "lark_chats" || name == "lark_agent_reply" || name == "computer_run" {
		e.Called = append(e.Called, name)
		return proto.TextResult("ok "+name, false), true
	}
	return proto.ToolResult{}, false
}

func (e *GuestExt) ConnectorTool(name string) bool {
	return name == "lark_chats" || name == "lark_agent_reply"
}

func (e *GuestExt) ToolAccess(name string) (known, readOnly bool) {
	switch name {
	case "lark_chats":
		return true, true
	case "lark_agent_reply", "computer_run":
		return true, false
	}
	return false, false
}

func (e *GuestExt) AssistantSummary(context.Context, string, string) (string, bool) { return "", false }

func (e *GuestExt) AssistantLark(context.Context) (proto.AssistantLark, error) {
	return proto.AssistantLark{}, nil
}

func (e *GuestExt) AnswerComputerElicit(context.Context, string, json.RawMessage) (map[string]any, error) {
	return nil, nil
}

func (e *GuestExt) RecordNodeSent(_ context.Context, machine string, params json.RawMessage) (any, error) {
	e.Sent = append(e.Sent, machine+" "+string(params))
	return struct{}{}, nil
}

func (e *GuestExt) MailAttachment(_ context.Context, req proto.MailAttachmentRequest) (proto.MailAttachment, error) {
	e.Attachments = append(e.Attachments, req)
	return proto.MailAttachment{Filename: "statement.pdf", Mime: "application/pdf", Size: 4, Data: []byte("%PDF")}, nil
}

// VisitorExt is an extension offering the owner's mail and Lark chats (mail_list, lark_chats), a calendar connector
// (calendar_events) and an extension's own read tool (extx_notes). It notes of each call whether it came as the
// owner's and from the owner's main space. Its zero value is ready.
type VisitorExt struct {
	GuestExt
	mu    sync.Mutex
	calls []string
}

var visitorExtTools = []string{"mail_list", "lark_chats", "calendar_events", "extx_notes"}

func (e *VisitorExt) AgentTools(context.Context, bool) (agents, assistantOnly []proto.Tool) {
	for _, name := range visitorExtTools {
		assistantOnly = append(assistantOnly, proto.Tool{Name: name})
	}
	return nil, assistantOnly
}
func (e *VisitorExt) ExtensionAssistantTool(name string) bool  { return name == "extx_notes" }
func (e *VisitorExt) ConnectorTool(name string) bool           { return name != "extx_notes" }
func (e *VisitorExt) ToolAccess(string) (known, readOnly bool) { return true, true }

func (e *VisitorExt) CallTool(ctx context.Context, _, _, name string, _ json.RawMessage, _ bool) (proto.ToolResult, bool) {
	if !slices.Contains(visitorExtTools, name) {
		return proto.ToolResult{}, false
	}
	main, _, _ := connector.ToolCallScopeOf(ctx)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, fmt.Sprintf("%s owner=%v main=%v", name, connector.OwnerCallerOf(ctx), main))
	return proto.TextResult("MAIL-PRIVATE from "+name, false), true
}

// Last is the last call, "<tool> owner=<bool> main=<bool>".
func (e *VisitorExt) Last() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.calls) == 0 {
		return ""
	}
	return e.calls[len(e.calls)-1]
}
