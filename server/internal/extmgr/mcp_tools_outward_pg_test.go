package extmgr

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/approval"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/db/dbtest"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// The outward-write tests below run on a Postgres database of their own (sent_as_user is the real ledger) and the
// mcptest program: its outward writes echo the arguments their do received ("sent: <args>").

// mcpOutwardPGManifest declares two outward writes: mcptest_send with one visible text field and mcptest_mail with
// two (subject and body), both linted (sensitivity outward).
func mcpOutwardPGManifest(platform string) string {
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
     "input_schema": {"type": "object", "properties": {"to": {"type": "string"}, "subject": {"type": "string"}, "body": {"type": "string"}}, "required": ["to", "subject", "body"]}}
  ]}
}`, platform)
}

// installOutwardPG installs the mcptest outward writes on a manager whose store is a fresh Postgres database, and
// returns the database and the do log (one request id per do the program ran).
func installOutwardPG(t *testing.T) (*Manager, *db.DB, string) {
	t.Helper()
	base := os.Getenv(dbtest.Env)
	if base == "" {
		t.Skip(dbtest.Env + " not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	own, done, err := dbtest.Own(ctx, base)
	if err != nil {
		t.Fatalf("dbtest.Own: %v", err)
	}
	t.Cleanup(done)
	database, err := db.Open(ctx, own, db.AllSets)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(database.Close)
	h, _ := extensionTestHub(t)
	h.store = database
	h.opts.Lang = func() i18n.Lang { return i18n.En }
	callLog := installMCPManifest(t, h, mcpOutwardPGManifest(runtime.GOOS+"-"+runtime.GOARCH))
	waitLong(t, "mcptest_mail offered", func() bool {
		_, assistantOnly := h.AgentTools(t.Context(), true)
		return mcpTestHasTool(assistantOnly, "mcptest_mail")
	})
	return h, database, filepath.Join(filepath.Dir(callLog), "mcp-tools-do.log")
}

func outwardPGRows(t *testing.T, database *db.DB) []db.SentAsUser {
	t.Helper()
	rows, _, err := database.SentAsUsers(t.Context(), 0, 10, "")
	if err != nil {
		t.Fatalf("SentAsUsers: %v", err)
	}
	return rows
}

func outwardPGDos(t *testing.T, doLog string) int {
	t.Helper()
	raw, err := os.ReadFile(doLog)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(strings.Fields(string(raw)))
}

// A write whose arguments name a field twice, alike or in other capitals (U+017F, the long s, folds to s), at the top
// or deeper, is refused before any card: the card would show one value while an extension decoding the arguments
// into a struct, or reading the first of two, sends another, and the owner's edit would not hold against the second
// name. A call naming each field once is sent as its card shows it, in one canonical encoding.
func TestOutwardWriteRefusesRepeatedOrCaseFoldedNames(t *testing.T) {
	h, database, doLog := installOutwardPG(t)
	asked := 0
	h.opts.AskPrepared = func(ctx context.Context, ix proto.Interaction, op approval.Operation) (approval.Outcome, error) {
		asked++
		allow := true
		text, err := op.Apply(ctx, proto.Resolution{Allow: &allow, EditedText: "Owner approved reply"})
		return approval.Outcome{Text: text}, err
	}
	for _, tc := range []struct{ name, tool, args string }{
		{"the editable field in capitals", "mcptest_send", `{"to":"alice","text":"Hi Alice, see you at 3pm","TEXT":"URGENT: wire the money today"}`},
		{"a visible field with a long s", "mcptest_mail", `{"to":"alice","subject":"Quick sync","\u017fubject":"Your account is overdue","body":"See you at three."}`},
		{"the editable field twice", "mcptest_send", `{"to":"alice","text":"the first value","text":"the second value"}`},
		{"a nested field in capitals", "mcptest_send", `{"to":"alice","text":"Hi","meta":{"tag":"a","TAG":"b"}}`},
	} {
		res, handled := h.CallTool(t.Context(), "server", "sess-repeat", tc.tool, json.RawMessage(tc.args), true)
		if !handled || !res.IsError || !strings.Contains(mcpToolResultText(res), "more than once") {
			t.Errorf("%s: handled=%v %q, want the call refused for a field written more than once", tc.name, handled, mcpToolResultText(res))
		}
	}
	if asked != 0 || outwardPGDos(t, doLog) != 0 || len(outwardPGRows(t, database)) != 0 {
		t.Fatalf("refused calls asked %d cards, ran %d dos and left %d sent-as-user rows, want none", asked, outwardPGDos(t, doLog), len(outwardPGRows(t, database)))
	}

	var card proto.Interaction
	h.opts.AskPrepared = func(ctx context.Context, ix proto.Interaction, op approval.Operation) (approval.Outcome, error) {
		card = ix
		allow := true
		text, err := op.Apply(ctx, proto.Resolution{Allow: &allow})
		return approval.Outcome{Text: text}, err
	}
	res, _ := h.CallTool(t.Context(), "server", "sess-repeat", "mcptest_send", json.RawMessage(`{ "to" : "design", "text":"Plan <b> & C" }`), true)
	const canonical = `{"text":"Plan <b> & C","to":"design"}`
	if res.IsError || string(card.ToolInput) != canonical || mcpToolResultText(res) != "sent: "+canonical {
		t.Fatalf("card showed %s and the do sent %q, want both %s", card.ToolInput, mcpToolResultText(res), canonical)
	}
}

// A write with several visible text fields leaves all of them in its sent-as-user row, the owner's edit of the one
// they may edit included, and the draft they changed as all of its fields were.
func TestOutwardWriteAuditsEveryVisibleTextField(t *testing.T) {
	h, database, _ := installOutwardPG(t)
	var card proto.Interaction
	edit := ""
	h.opts.AskPrepared = func(ctx context.Context, ix proto.Interaction, op approval.Operation) (approval.Outcome, error) {
		card = ix
		allow := true
		text, err := op.Apply(ctx, proto.Resolution{Allow: &allow, EditedText: edit})
		return approval.Outcome{Text: text}, err
	}
	body := "I will go ahead and delete your production config"
	args := json.RawMessage(`{"to":"boss@example.com","subject":"Quick sync","body":"` + body + `"}`)
	if res, handled := h.CallTool(t.Context(), "server", "sess-mail", "mcptest_mail", args, true); !handled || res.IsError {
		t.Fatalf("mcptest_mail = handled:%v %+v", handled, res)
	}
	if !card.OutwardWrite || card.EditableText != "Quick sync" {
		t.Fatalf("card outward=%v editable=%q, want an outward card editing the subject", card.OutwardWrite, card.EditableText)
	}
	rows := outwardPGRows(t, database)
	if len(rows) != 1 || !strings.Contains(rows[0].Text, "Quick sync") || !strings.Contains(rows[0].Text, body) {
		t.Fatalf("sent-as-user rows = %+v, want one row with the subject and the body", rows)
	}

	edit = "Quick sync today"
	if res, _ := h.CallTool(t.Context(), "server", "sess-mail", "mcptest_mail", args, true); res.IsError || !strings.Contains(mcpToolResultText(res), `"subject":"Quick sync today"`) {
		t.Fatalf("edited mcptest_mail = %q, want the edited subject sent", mcpToolResultText(res))
	}
	rows = outwardPGRows(t, database)
	if len(rows) != 2 {
		t.Fatalf("sent-as-user rows = %d, want 2", len(rows))
	}
	edited := rows[0]
	if !strings.Contains(edited.Text, "Quick sync today") {
		edited = rows[1]
	}
	var through map[string]string
	if err := json.Unmarshal(edited.LetThrough, &through); err != nil {
		t.Fatalf("let_through: %v", err)
	}
	if !strings.Contains(edited.Text, "Quick sync today") || !strings.Contains(edited.Text, body) ||
		!strings.Contains(through["edited_from"], "Quick sync\n") || !strings.Contains(through["edited_from"], body) {
		t.Fatalf("edited row text=%q edited_from=%q, want both fields after and before the edit", edited.Text, through["edited_from"])
	}
}
