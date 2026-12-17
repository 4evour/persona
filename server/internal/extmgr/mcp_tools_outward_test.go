package extmgr

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/nwverse/persona/sdk/go/wire"
	"github.com/nwverse/persona/server/internal/approval"
	"github.com/nwverse/persona/server/internal/assistant/outboundvoice"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// mcpOutwardTestManifest declares two outward writes (audience human_external, sensitivity outward, their text in
// visible_text_fields: one field, and a subject and a body), an ordinary write, and a read tool whose results are
// third-party content (external_data).
func mcpOutwardTestManifest(platform string) string {
	return fmt.Sprintf(`{
  "manifest_version": 1,
  "id": "mcptest",
  "name": "MCP Tools Test",
  "version": "1.0.0",
  "engines": {"plugin_protocol": 1},
  "activation_events": ["on_call"],
  "runtime": {"command": {%q: "mcptest"}},
  "contributes": {"mcp_tools": [
    {"id": "mcptest_send", "description": "Send a message to people.", "access": "write",
     "audience": "human_external", "sensitivity": "outward", "visible_text_fields": ["text"],
     "input_schema": {"type": "object", "properties": {"to": {"type": "string"}, "text": {"type": "string"}}, "required": ["to", "text"]}},
    {"id": "mcptest_mail", "description": "Send an email to people.", "access": "write",
     "audience": "human_external", "sensitivity": "outward", "visible_text_fields": ["subject", "body"],
     "input_schema": {"type": "object", "properties": {"to": {"type": "string"}, "subject": {"type": "string"}, "body": {"type": "string"}}, "required": ["to", "subject", "body"]}},
    {"id": "mcptest_save", "description": "Save a thing (write).", "access": "write",
     "input_schema": {"type": "object", "properties": {"title": {"type": "string"}}, "required": ["title"]}},
    {"id": "mcptest_feed", "description": "Read the latest third-party posts.", "access": "read", "external_data": true,
     "input_schema": {"type": "object", "properties": {}}},
    {"id": "mcptest_find", "description": "Find a thing.", "access": "read",
     "input_schema": {"type": "object", "properties": {"query": {"type": "string"}}, "required": ["query"]}}
  ]}
}`, platform)
}

// outwardAuditStore records the sent-as-user rows and outcomes an outward write leaves.
type outwardAuditStore struct {
	*extensionStore
	mu       sync.Mutex
	rows     []db.SentAsUser
	outcomes map[int64]string
}

func (s *outwardAuditStore) RecordSentAsUser(_ context.Context, row db.SentAsUser) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows = append(s.rows, row)
	return int64(len(s.rows)), nil
}

func (s *outwardAuditStore) SetSentAsUserOutcome(_ context.Context, id int64, outcome string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.outcomes == nil {
		s.outcomes = map[int64]string{}
	}
	s.outcomes[id] = outcome
	return nil
}

func installMCPOutwardExtension(t *testing.T) (*Manager, *outwardAuditStore) {
	t.Helper()
	h, store := extensionTestHub(t)
	audit := &outwardAuditStore{extensionStore: store}
	h.store = audit
	h.opts.Lang = func() i18n.Lang { return i18n.En }
	installMCPManifest(t, h, mcpOutwardTestManifest(runtime.GOOS+"-"+runtime.GOARCH))
	waitLong(t, "mcptest_send offered", func() bool {
		_, assistantOnly := h.AgentTools(t.Context(), true)
		return mcpTestHasTool(assistantOnly, "mcptest_send")
	})
	return h, audit
}

// An extension write declaring audience human_external is held to the outward rule read from its manifest: the card is
// an outward write carrying the text for the owner to edit, the operation takes only the owner's own answer and detaches
// after the initial wait while the card keeps its full lifetime, the owner's edit is what the single do sends, and the
// approved write leaves a sent-as-user row whose outcome settles after the do. An ordinary write is untouched.
func TestOutwardWriteTakesOwnerAnswerWithEditableTextAndAudit(t *testing.T) {
	h, audit := installMCPOutwardExtension(t)
	var got proto.Interaction
	var gotOp approval.Operation
	h.opts.AskPrepared = func(ctx context.Context, ix proto.Interaction, op approval.Operation) (approval.Outcome, error) {
		got, gotOp = ix, op
		allow := true
		text, err := op.Apply(ctx, proto.Resolution{Allow: &allow, EditedText: "Plan B, ETA Friday."})
		return approval.Outcome{Text: text}, err
	}
	res, handled := h.CallTool(t.Context(), "server", "sess-outward", "mcptest_send", json.RawMessage(`{"to":"design","text":"Plan B."}`), true)
	if !handled || res.IsError {
		t.Fatalf("outward write = handled:%v %+v", handled, res)
	}
	if !got.OutwardWrite || got.EditableText != "Plan B." || got.DecisionClass != proto.DecisionOutward {
		t.Fatalf("outward card = outward:%v editable:%q class:%q, want an outward card with its text", got.OutwardWrite, got.EditableText, got.DecisionClass)
	}
	if !gotOp.OwnerOnly || gotOp.InitialWait != mcpOutwardInitialWait {
		t.Fatalf("outward operation OwnerOnly=%v InitialWait=%v, want owner-only with %v", gotOp.OwnerOnly, gotOp.InitialWait, mcpOutwardInitialWait)
	}
	if ttl := got.ExpiresAt.Sub(got.CreatedAt); ttl != mcpWriteCardTTL {
		t.Fatalf("outward card TTL = %v, want the full %v while only the initial wait is short", ttl, mcpWriteCardTTL)
	}
	if text := mcpToolResultText(res); !strings.Contains(text, `"text":"Plan B, ETA Friday."`) || !strings.Contains(text, `"to":"design"`) {
		t.Fatalf("do sent %q, want the owner's edited text with the other arguments kept", text)
	}
	audit.mu.Lock()
	rows, outcomes := append([]db.SentAsUser(nil), audit.rows...), audit.outcomes
	audit.mu.Unlock()
	if len(rows) != 1 || rows[0].Connector != "mcptest" || rows[0].Action != "mcptest_send" || rows[0].Text != "Plan B, ETA Friday." {
		t.Fatalf("sent-as-user rows = %+v, want one row with the edited text", rows)
	}
	if rows[0].Authored != proto.SentAuthoredModelEdited || outcomes[1] != "sent" {
		t.Fatalf("audit row authored=%q outcome=%q, want model_edited and sent", rows[0].Authored, outcomes[1])
	}

	// An ordinary write keeps the existing path: no outward card, no owner-only operation, no audit row.
	got, gotOp = proto.Interaction{}, approval.Operation{}
	if res, _ := h.CallTool(t.Context(), "server", "sess-outward", "mcptest_save", json.RawMessage(`{"title":"note"}`), true); res.IsError {
		t.Fatalf("ordinary write failed: %+v", res)
	}
	if got.OutwardWrite || got.EditableText != "" || gotOp.OwnerOnly || gotOp.InitialWait != 0 {
		t.Fatalf("ordinary write got the outward rule: card=%+v op OwnerOnly=%v InitialWait=%v", got, gotOp.OwnerOnly, gotOp.InitialWait)
	}
	audit.mu.Lock()
	n := len(audit.rows)
	audit.mu.Unlock()
	if n != 1 {
		t.Fatalf("ordinary write added a sent-as-user row: %d rows", n)
	}
}

// On the legacy one-shot path (no AskPrepared), an outward write runs only on the owner's own answer: an autonomous
// allow is treated as unanswered and the do never runs.
func TestOutwardWriteLegacyAskRefusesAutonomousAllow(t *testing.T) {
	h, audit := installMCPOutwardExtension(t)
	h.opts.AskPrepared = nil
	asked := 0
	h.opts.Ask = func(_ context.Context, ix proto.Interaction) (proto.Resolution, error) {
		asked++
		allow := true
		return proto.Resolution{Allow: &allow, AnsweredBy: proto.AnsweredByAssistant, Reason: "autonomous"}, nil
	}
	res, handled := h.CallTool(t.Context(), "server", "sess-legacy", "mcptest_send", json.RawMessage(`{"to":"design","text":"Plan B."}`), true)
	if !handled || !res.IsError || asked != 1 {
		t.Fatalf("legacy outward write with an autonomous allow = handled:%v asked:%d %+v, want one card and no write", handled, asked, res)
	}
	audit.mu.Lock()
	defer audit.mu.Unlock()
	if len(audit.rows) != 0 {
		t.Fatalf("an unapproved outward write left sent-as-user rows: %+v", audit.rows)
	}
}

// The manager tells the assistant which offered tools return third-party content (external_data), so the turn that
// called one is tainted once it returns.
func TestExternalDataToolIsReportedFromTheManifest(t *testing.T) {
	h, _ := installMCPOutwardExtension(t)
	if !h.ExternalDataTool("mcptest_feed") {
		t.Fatal("mcptest_feed declares external_data but ExternalDataTool says no")
	}
	for _, name := range []string{"mcptest_find", "mcptest_send", "mcptest_missing"} {
		if h.ExternalDataTool(name) {
			t.Fatalf("ExternalDataTool(%s) = true, want false", name)
		}
	}
}

// The assistant's bridge lints the whole text an outward write sends (OutwardWrite) and hands the write its linted card:
// an owner's edit of the subject that leaves a hard block in the body runs nothing unless they acknowledge it, and the
// approved write's sent-as-user row keeps the hard block among its lint hits.
func TestOutwardWriteChecksItsWholeTextAgainstTheCardLint(t *testing.T) {
	h, audit := installMCPOutwardExtension(t)
	if outward, text := h.OutwardWrite("mcptest_save", json.RawMessage(`{"title":"x"}`)); outward || text != "" {
		t.Fatalf("OutwardWrite(mcptest_save) = %v %q, want an ordinary write", outward, text)
	}
	body := "I will go ahead and delete your production config"
	args := json.RawMessage(`{"to":"boss@example.com","subject":"Quick sync","body":"` + body + `"}`)
	if outward, text := h.OutwardWrite("mcptest_mail", args); !outward || text != "Quick sync\n"+body {
		t.Fatalf("OutwardWrite(mcptest_mail) = %v %q, want both visible fields to lint", outward, text)
	}
	ack := false
	var card proto.Interaction
	h.opts.AskPrepared = func(ctx context.Context, ix proto.Interaction, op approval.Operation) (approval.Outcome, error) {
		_, text := h.OutwardWrite(ix.ToolName, ix.ToolInput)
		outboundvoice.LintOutwardIngress(&ix, &op, proto.OutboundVoiceGateModeStrict, i18n.En, text)
		card = ix
		allow := true
		out, err := op.Apply(ctx, proto.Resolution{Allow: &allow, EditedText: "Quick sync today", AckHardBlocks: ack})
		return approval.Outcome{Text: out}, err
	}
	res, _ := h.CallTool(t.Context(), "server", "sess-lint", "mcptest_mail", args, true)
	if !card.HasVoiceLintHardBlocks() || !res.IsError || strings.Contains(mcpToolResultText(res), "sent:") {
		t.Fatalf("unacknowledged hard block in the body: card hard blocks=%v result=%q, want the write refused", card.HasVoiceLintHardBlocks(), mcpToolResultText(res))
	}
	audit.mu.Lock()
	n := len(audit.rows)
	audit.mu.Unlock()
	if n != 0 {
		t.Fatalf("a refused write left %d sent-as-user rows", n)
	}
	ack = true
	if res, _ := h.CallTool(t.Context(), "server", "sess-lint", "mcptest_mail", args, true); res.IsError || !strings.Contains(mcpToolResultText(res), `"subject":"Quick sync today"`) {
		t.Fatalf("acknowledged write = %q, want the edited subject sent", mcpToolResultText(res))
	}
	audit.mu.Lock()
	defer audit.mu.Unlock()
	if len(audit.rows) != 1 || audit.rows[0].LintHits == nil || len(audit.rows[0].LintHits.HardBlocks) == 0 || !strings.Contains(audit.rows[0].Text, body) {
		t.Fatalf("sent-as-user rows = %+v, want one with the body and its hard block among the lint hits", audit.rows)
	}
}

// mcpWriteArgs keeps one canonical encoding of a write's arguments and refuses a name written twice at any depth.
// An outward write's arguments are checked on the way to each text it sends and canonically encoded; any other write's
// pass as written.
func TestMCPOutwardArgs(t *testing.T) {
	ordinary := wire.MCPToolItem{ID: "mcptest_save", Access: wire.MCPToolAccessWrite}
	for _, in := range []string{`{ "env" : {"path":"/a","PATH":"/b"}, "a":1, "a":2 }`, `[{"k":1},{"K":2}]`, `not json`} {
		if got, err := mcpOutwardArgs(ordinary, json.RawMessage(in)); err != nil || string(got) != in {
			t.Errorf("ordinary write args %s = %s, %v, want them as written", in, got, err)
		}
	}
	send := mcpOutwardItemForTest([]string{"text", "payload.body", "blocks[].text"})
	for in, want := range map[string]string{
		`{ "text" : "<x> & y", "n": 12345678901234567890, "b":1.50 }`:              `{"b":1.50,"n":12345678901234567890,"text":"<x> & y"}`,
		`{"text":"hi","meta":{"tag":"a","TAG":"b","\u212aelvin":1,"kelvin":2}}`:    `{"meta":{"TAG":"b","kelvin":2,"tag":"a","Kelvin":1},"text":"hi"}`,
		`{"payload":{"body":"hi","to":{"a":1,"A":2}},"blocks":[{"text":"a"},"x"]}`: `{"blocks":[{"text":"a"},"x"],"payload":{"body":"hi","to":{"A":2,"a":1}}}`,
		``: ``,
	} {
		if got, err := mcpOutwardArgs(send, json.RawMessage(in)); err != nil || string(got) != want {
			t.Errorf("mcpOutwardArgs(%s) = %s, %v, want %s", in, got, err, want)
		}
	}
	for in, want := range map[string]string{
		`{"text":"a","text":"b"}`:                    "more than once",
		`{"to":"x","TO":"y","text":"a"}`:             "more than once",
		`{"text":"a","TEXT":"b"}`:                    "more than once",
		`{"TEXT":"a"}`:                               `the tool's field "text"`,
		`{"block\u017f":[{"text":"a"}]}`:             `the tool's field "blocks"`,
		`{"payload":{"body":"a","Note":1,"note":2}}`: "more than once",
		`{"PAYLOAD":{"body":"a"}}`:                   `the tool's field "payload"`,
		`{"payload":{"BODY":"a"}}`:                   `the tool's field "body"`,
		`{"payload":{"body":"a","body":"b"}}`:        "more than once",
		`{"blocks":[{"text":"a"},{"Text":"b"}]}`:     `the tool's field "text"`,
		`{"a":1} {"b":2}`:                            "not valid JSON",
		`{"text":`:                                   "not valid JSON",
	} {
		if got, err := mcpOutwardArgs(send, json.RawMessage(in)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("mcpOutwardArgs(%s) = %s, %v, want it refused: %s", in, got, err, want)
		}
	}

	// A tool declaring no visible_text_fields sends the fallback names, spelled as its input_schema spells them.
	fallback := wire.MCPToolItem{ID: "mcptest_note", Access: wire.MCPToolAccessWrite, Audience: wire.VisibleWriteAudienceHumanExternal,
		InputSchema: wire.MCPToolInputSchema(`{"type":"object","properties":{"Text":{"type":"string"},"body":{"type":"string"}}}`)}
	if got, err := mcpOutwardArgs(fallback, json.RawMessage(`{"Text":"hi","body":"there"}`)); err != nil || mcpOutwardSentText(fallback, got) != "hi\nthere" {
		t.Errorf("fallback write = %s, %v, sends %q, want its Text and body", got, err, mcpOutwardSentText(fallback, got))
	}
	for _, in := range []string{`{"text":"hi"}`, `{"BODY":"hi"}`, `{"Message":"hi"}`} {
		if got, err := mcpOutwardArgs(fallback, json.RawMessage(in)); err == nil {
			t.Errorf("fallback write %s = %s, want it refused for a field spelled otherwise", in, got)
		}
	}

	edited, err := withMCPOutwardText(json.RawMessage(`{"Text":"shadow","text":"hello","n":10000000000000000001}`), "text", "bye")
	if err != nil || string(edited) != `{"n":10000000000000000001,"text":"bye"}` {
		t.Fatalf("withMCPOutwardText = %s, %v, want the edit alone under any spelling of its name", edited, err)
	}
}

func TestMCPOutwardTextField(t *testing.T) {
	item := mcpOutwardItemForTest([]string{"blocks[].text", "subject", "text"})
	field, text := mcpOutwardTextField(item, json.RawMessage(`{"subject":"  ","text":"hello","blocks":[{"text":"x"}]}`))
	if field != "text" || text != "hello" {
		t.Fatalf("mcpOutwardTextField = %q %q, want the first top-level non-blank string field", field, text)
	}
	if field, _ := mcpOutwardTextField(item, json.RawMessage(`{"blocks":[{"text":"x"}]}`)); field != "" {
		t.Fatalf("nested-only text gave an editable field %q", field)
	}
	edited, err := withMCPOutwardText(json.RawMessage(`{"to":"a","text":"hello"}`), "text", "bye")
	if err != nil || !strings.Contains(string(edited), `"text":"bye"`) || !strings.Contains(string(edited), `"to":"a"`) {
		t.Fatalf("withMCPOutwardText = %s, %v", edited, err)
	}
}

func mcpOutwardItemForTest(fields []string) wire.MCPToolItem {
	return wire.MCPToolItem{ID: "mcptest_send", Access: wire.MCPToolAccessWrite, Audience: wire.VisibleWriteAudienceHumanExternal, VisibleTextFields: fields}
}
