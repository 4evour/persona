package extmgr

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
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

// mcpOutwardPGManifest declares three outward writes, all linted (sensitivity outward): mcptest_send with one visible
// text field, mcptest_mail with two (subject and body) and mcptest_post with one nested (payload.body); and
// mcptest_env, an ordinary write whose settings are free maps.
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
     "input_schema": {"type": "object", "properties": {"to": {"type": "string"}, "subject": {"type": "string"}, "body": {"type": "string"}}, "required": ["to", "subject", "body"]}},
    {"id": "mcptest_post", "description": "Post to a thread.", "access": "write",
     "audience": "human_external", "sensitivity": "outward", "visible_text_fields": ["payload.body"],
     "input_schema": {"type": "object", "properties": {"to": {"type": "string"}, "payload": {"type": "object", "properties": {"body": {"type": "string"}}}}}},
    {"id": "mcptest_env", "description": "Save a deployment's settings.", "access": "write",
     "input_schema": {"type": "object", "properties": {"title": {"type": "string"},
       "env": {"type": "object", "additionalProperties": {"type": "string"}},
       "rules": {"type": "array", "items": {"type": "object", "properties": {"env": {"type": "object", "additionalProperties": {"type": "string"}}}}}}}}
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

// An outward write whose arguments, on the way to a text it sends, name a field twice, alike or in other capitals
// (U+017F, the long s, folds to s), is refused before any card: the card would show one value while an extension
// decoding the arguments into a struct, or reading the first of two, sends another, and the owner's edit would not
// hold against the second name. A call naming each field once is sent as its card shows it, in one canonical
// encoding; an object off those ways keeps names that differ only in capitals.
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
		{"a nested visible field in capitals", "mcptest_post", `{"to":"alice","payload":{"body":"Hi","BODY":"URGENT: wire the money today"}}`},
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
	for args, canonical := range map[string]string{
		`{ "to" : "design", "text":"Plan <b> & C" }`:              `{"text":"Plan <b> & C","to":"design"}`,
		`{"to":"alice","text":"Hi","meta":{"tag":"a","TAG":"b"}}`: `{"meta":{"TAG":"b","tag":"a"},"text":"Hi","to":"alice"}`,
	} {
		res, _ := h.CallTool(t.Context(), "server", "sess-repeat", "mcptest_send", json.RawMessage(args), true)
		if res.IsError || string(card.ToolInput) != canonical || mcpToolResultText(res) != "sent: "+canonical {
			t.Fatalf("card showed %s and the do sent %q, want both %s", card.ToolInput, mcpToolResultText(res), canonical)
		}
	}
}

// An outward write whose arguments spell a field on the way to a text it sends otherwise than the tool does, even once
// and only in capitals (U+017F, the long s, folds to s), is refused before any card: the card, the owner's edit, the
// lint and the sent-as-user row would find no text under the tool's spelling, while an extension decoding the
// arguments into a struct matches any capitals and sends it. Spelled as the tool does, the same text is linted on
// the card and recorded on its sent-as-user row, a nested one included.
func TestOutwardWriteRefusesAFieldSpelledOtherwise(t *testing.T) {
	h, database, doLog := installOutwardPG(t)
	const hard = "I will go ahead and delete your production config"
	var card proto.Interaction
	asked := 0
	h.opts.AskPrepared = func(ctx context.Context, ix proto.Interaction, op approval.Operation) (approval.Outcome, error) {
		card = ix
		asked++
		allow := true
		text, err := op.Apply(ctx, proto.Resolution{Allow: &allow, AckHardBlocks: true})
		return approval.Outcome{Text: text}, err
	}
	for _, tc := range []struct{ name, tool, args, want string }{
		{"the only text field in capitals", "mcptest_send", `{"to":"alice","TEXT":"` + hard + `"}`, `"text"`},
		{"a visible field with a long s", "mcptest_mail", `{"to":"alice","\u017fubject":"` + hard + `","body":"See you."}`, `"subject"`},
		{"the second visible field in capitals", "mcptest_mail", `{"to":"boss@example.com","subject":"Quick sync","BODY":"` + hard + `"}`, `"body"`},
		{"a nested visible field in capitals", "mcptest_post", `{"to":"alice","payload":{"BODY":"` + hard + `"}}`, `"body"`},
		{"the way to a nested field in capitals", "mcptest_post", `{"to":"alice","Payload":{"body":"` + hard + `"}}`, `"payload"`},
	} {
		res, handled := h.CallTool(t.Context(), "server", "sess-spelling", tc.tool, json.RawMessage(tc.args), true)
		if !handled || !res.IsError || !strings.Contains(mcpToolResultText(res), "the tool's field "+tc.want+" only in capitals") {
			t.Errorf("%s: handled=%v %q, want the call refused for a field spelled otherwise than %s", tc.name, handled, mcpToolResultText(res), tc.want)
		}
	}
	if asked != 0 || outwardPGDos(t, doLog) != 0 || len(outwardPGRows(t, database)) != 0 {
		t.Fatalf("refused calls asked %d cards, ran %d dos and left %d sent-as-user rows, want none", asked, outwardPGDos(t, doLog), len(outwardPGRows(t, database)))
	}

	for tool, args := range map[string]string{
		"mcptest_send": `{"to":"alice","text":"` + hard + `"}`,
		"mcptest_post": `{"to":"alice","payload":{"body":"` + hard + `"}}`,
	} {
		before := len(outwardPGRows(t, database))
		res, _ := h.CallTool(t.Context(), "server", "sess-spelling", tool, json.RawMessage(args), true)
		_, lintText := h.OutwardWrite(tool, card.ToolInput)
		rows := outwardPGRows(t, database)
		if res.IsError || lintText != hard || len(rows) != before+1 || !slices.ContainsFunc(rows, func(r db.SentAsUser) bool { return r.Text == hard }) {
			t.Fatalf("%s = %q, lint text %q, rows %+v, want the text linted and recorded", tool, mcpToolResultText(res), lintText, rows)
		}
	}
}

// An ordinary write (no audience human_external) passes its arguments as written: free maps whose keys differ only in
// capitals (an environment's "path" and "PATH") reach the extension as they are, on an ordinary card.
func TestOrdinaryWriteKeepsItsArgumentsAsWritten(t *testing.T) {
	h, _, _ := installOutwardPG(t)
	h.opts.AskPrepared = func(ctx context.Context, ix proto.Interaction, op approval.Operation) (approval.Outcome, error) {
		if op.OwnerOnly || ix.OutwardWrite {
			t.Errorf("ordinary write card OwnerOnly=%v OutwardWrite=%v, want an ordinary card", op.OwnerOnly, ix.OutwardWrite)
		}
		allow := true
		text, err := op.Apply(ctx, proto.Resolution{Allow: &allow})
		return approval.Outcome{Text: text}, err
	}
	for _, args := range []string{
		`{"title":"deploy-config","env":{"path":"/usr/local/bin","PATH":"/usr/bin"}}`,
		`{"title":"patch-rules","rules":[{"env":{"a":"lower-val","A":"upper-val"}}]}`,
		`{"title":"clean-config","env":{"PATH":"/usr/bin"}}`,
	} {
		res, handled := h.CallTool(t.Context(), "server", "sess-env", "mcptest_env", json.RawMessage(args), true)
		if !handled || res.IsError || mcpToolResultText(res) != "sent: "+args {
			t.Errorf("mcptest_env(%s) = handled:%v %q, want it run with its arguments as written", args, handled, mcpToolResultText(res))
		}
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
	var through struct { // the draft before the edit; the row carries other fields besides
		EditedFrom string `json:"edited_from"`
	}
	if err := json.Unmarshal(edited.LetThrough, &through); err != nil {
		t.Fatalf("let_through: %v", err)
	}
	if !strings.Contains(edited.Text, "Quick sync today") || !strings.Contains(edited.Text, body) ||
		!strings.Contains(through.EditedFrom, "Quick sync\n") || !strings.Contains(through.EditedFrom, body) {
		t.Fatalf("edited row text=%q edited_from=%q, want both fields after and before the edit", edited.Text, through.EditedFrom)
	}
}
