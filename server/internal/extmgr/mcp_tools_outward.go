package extmgr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/nwverse/persona/sdk/go/wire"
	"github.com/nwverse/persona/server/internal/assistant/outboundvoice"
	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/connectorwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/visiblewrite"
)

// Outward extension writes: a contributes.mcp_tools write (access write or mixed) whose manifest declares audience
// human_external sends text to people outside the owner's own space. callMCPWrite holds every one of them to one rule,
// read from the manifest and never from a tool's name:
//   - the owner answers its card themselves, even under autonomous policy (approval.Operation.OwnerOnly; the legacy
//     one-shot path asks the owner, autonomy.ExecuteHubCard, and refuses an answer that is not theirs, waitPrepared);
//   - the card carries the call's canonical arguments (mcpOutwardArgs: on the way to each text the call sends, no name
//     written twice, even in other capitals, and each field spelled as the tool defines it) and the text the owner may
//     edit (the first of its visible_text_fields that is a top-level string), and the edited arguments are what the
//     single do sends;
//   - when the tool also declares sensitivity outward, the assistant lints everything it sends (every visible text
//     field) before the owner sees the card (outboundvoice.LintOutwardIngress, OutwardWrite), and the write refuses a
//     final text that still carries a hard block the owner did not acknowledge (outboundvoice.OutwardSentLint);
//   - the card detaches from the conversation after mcpOutwardInitialWait while it stays answerable for its full
//     lifetime (approval.Operation.InitialWait);
//   - an approved write leaves a sent-as-user row with every visible text field it sent and that text's lint hits,
//     its outcome settled after the do.

// mcpOutwardInitialWait is how long an outward write's card holds the calling turn before it detaches: the turn ends
// and the owner's later answer is reported as its own message, so a write waiting on the owner never holds a
// conversation (an autonomous one included) for the default prepared-card window.
const mcpOutwardInitialWait = 2 * time.Second

// mcpOutward reports whether item is an outward write: a write-capable tool declaring audience human_external.
func mcpOutward(item wire.MCPToolItem) bool {
	return item.Access != wire.MCPToolAccessRead && item.Audience == wire.VisibleWriteAudienceHumanExternal
}

// mcpOutwardTextField is the argument the owner may edit on an outward write's card, with its text: the first of the
// tool's visible_text_fields that is a top-level property holding a non-blank string in args. A tool whose text sits
// deeper (a nested or array path) or is blank gets no editable text; its card still shows the arguments.
func mcpOutwardTextField(item wire.MCPToolItem, args json.RawMessage) (field, text string) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(args, &fields) != nil {
		return "", ""
	}
	for _, f := range item.VisibleTextFields {
		if strings.ContainsAny(f, ".[") {
			continue
		}
		var s string
		if raw, ok := fields[f]; ok && json.Unmarshal(raw, &s) == nil && strings.TrimSpace(s) != "" {
			return f, s
		}
	}
	return "", ""
}

// withMCPOutwardText is args with the top-level field set to text: what the owner's edit sends. Any other name equal
// to field under case folding goes (mcpOutwardArgs refused such a call already), so no second spelling outlasts the
// edit.
func withMCPOutwardText(args json.RawMessage, field, text string) (json.RawMessage, error) {
	var fields map[string]any
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.UseNumber()
	if err := dec.Decode(&fields); err != nil {
		return nil, err
	}
	for name := range fields {
		if name != field && strings.EqualFold(name, field) {
			delete(fields, name)
		}
	}
	fields[field] = text
	return mcpWriteEncode(fields)
}

// mcpOutwardSentText is the text a call of an outward write with args sends to people, for its card's lint and its
// sent-as-user row: the values of all its visible text fields (mcpOutwardFields).
func mcpOutwardSentText(item wire.MCPToolItem, args json.RawMessage) string {
	return strings.Join(visiblewrite.ExtractFieldValues(args, mcpOutwardFields(item)), "\n")
}

// mcpOutwardFields are the paths of an outward write's text to people: its visible_text_fields, else the visible-write
// fallback names, each as the tool's input_schema spells it when a top-level property differs from it only in
// capitals and none matches it exactly (a tool's "Text" is its text).
func mcpOutwardFields(item wire.MCPToolItem) []string {
	if len(item.VisibleTextFields) > 0 {
		return item.VisibleTextFields
	}
	fields := visiblewrite.FallbackVisibleTextFields()
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if json.Unmarshal(item.InputSchema, &schema) != nil {
		return fields
	}
	props := slices.Sorted(maps.Keys(schema.Properties))
	for i, f := range fields {
		if _, exact := schema.Properties[f]; !exact {
			if j := slices.IndexFunc(props, func(p string) bool { return strings.EqualFold(p, f) }); j >= 0 {
				fields[i] = props[j]
			}
		}
	}
	return fields
}

// mcpOutwardArgs is an outward write's arguments as its describe, card, payload hash and do all carry them (any other
// write's pass as written): the one JSON value args holds, in one canonical encoding (keys sorted, numbers as written,
// no HTML escaping). On the way to each text the write sends (mcpOutwardFields), the top-level object and every object
// the way passes through must write each name once, alike or in other capitals (strings.EqualFold, the case folding
// encoding/json matches struct fields by), and spell the way's own field as the tool does. Otherwise the card, the
// owner's edit, the lint and the sent-as-user row would read one name while the extension decodes the text under
// another, so the call is refused before anything is described or shown. Objects off those ways keep their names as
// written (an environment's "path" beside its "PATH"). Blank args stay as they are.
func mcpOutwardArgs(item wire.MCPToolItem, args json.RawMessage) (json.RawMessage, error) {
	if !mcpOutward(item) || len(bytes.TrimSpace(args)) == 0 {
		return args, nil
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.UseNumber()
	v, err := mcpArgsValue(dec)
	if err == nil {
		if _, end := dec.Token(); end != io.EOF {
			err = errors.New("text after the JSON value")
		}
	}
	if err != nil {
		return nil, fmt.Errorf("the arguments are not valid JSON: %w", err)
	}
	for _, field := range mcpOutwardFields(item) {
		var way []mcpArgsStep
		for part := range strings.SplitSeq(strings.TrimSpace(field), ".") {
			key := strings.TrimSuffix(part, "[]")
			way = append(way, mcpArgsStep{key: key, each: key != part})
		}
		if err := mcpArgsWay(v, way); err != nil {
			return nil, err
		}
	}
	return mcpWriteEncode(mcpArgsPlain(v))
}

// mcpArgsObject is a JSON object of an outward write's arguments with its members in order, a name written twice
// included; mcpArgsValue reads one.
type mcpArgsObject []mcpArgsMember

type mcpArgsMember struct {
	name  string
	value any
}

// mcpArgsStep is one step of a visible text field's path: into the member key, and into each element of that member
// when it is a list (each, the path's "key[]").
type mcpArgsStep struct {
	key  string
	each bool
}

// mcpArgsValue reads the next JSON value from dec (UseNumber): an object as an mcpArgsObject, a list as []any, any
// other value as its token.
func mcpArgsValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch tok {
	case json.Delim('{'):
		obj := mcpArgsObject{}
		for dec.More() {
			tok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			name, _ := tok.(string)
			value, err := mcpArgsValue(dec)
			if err != nil {
				return nil, err
			}
			obj = append(obj, mcpArgsMember{name, value})
		}
		_, err := dec.Token()
		return obj, err
	case json.Delim('['):
		list := []any{}
		for dec.More() {
			v, err := mcpArgsValue(dec)
			if err != nil {
				return nil, err
			}
			list = append(list, v)
		}
		_, err := dec.Token()
		return list, err
	}
	return tok, nil
}

// mcpArgsWay checks the objects of v that way passes through (mcpOutwardArgs): each writes every name once under case
// folding and spells the way's next field as it is.
func mcpArgsWay(v any, way []mcpArgsStep) error {
	obj, ok := v.(mcpArgsObject)
	if !ok || len(way) == 0 {
		return nil
	}
	seen := map[string]bool{}
	for _, m := range obj {
		folded := strings.Map(mcpFoldRune, m.name)
		if seen[folded] {
			return mcpArgName{name: m.name}
		}
		seen[folded] = true
		if m.name != way[0].key && strings.EqualFold(m.name, way[0].key) {
			return mcpArgName{name: m.name, want: way[0].key}
		}
	}
	for _, m := range obj {
		if m.name != way[0].key {
			continue
		}
		list, _ := m.value.([]any)
		if !way[0].each {
			list = []any{m.value}
		}
		for _, next := range list {
			if err := mcpArgsWay(next, way[1:]); err != nil {
				return err
			}
		}
	}
	return nil
}

// mcpArgName is mcpOutwardArgs' refusal of a name, as the model is told it: written more than once (no want), or
// spelled otherwise than the tool's want.
type mcpArgName struct{ name, want string }

func (f mcpArgName) Error() string {
	name := f.name
	if r := []rune(name); len(r) > 60 {
		name = string(r[:60]) + "…"
	}
	if f.want == "" {
		return fmt.Sprintf("the field %q is written more than once in the arguments (names that differ only in capitals count as the same field); nothing was described or run. Write each field once, spelled as the tool defines it.", name)
	}
	return fmt.Sprintf("the field %q differs from the tool's field %q only in capitals; nothing was described or run. Write it %q, spelled as the tool defines it.", name, f.want, f.want)
}

// mcpFoldRune is the smallest rune of r's case-folding orbit, so that names equal under strings.EqualFold map to the
// same string (as connector's repeated-field check folds them).
func mcpFoldRune(r rune) rune {
	m := r
	for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
		m = min(m, f)
	}
	return m
}

// mcpArgsPlain is v as encoding/json's generic values; a name an object writes twice keeps its last value, as
// encoding/json decodes it.
func mcpArgsPlain(v any) any {
	switch v := v.(type) {
	case mcpArgsObject:
		obj := make(map[string]any, len(v))
		for _, m := range v {
			obj[m.name] = mcpArgsPlain(m.value)
		}
		return obj
	case []any:
		list := make([]any, len(v))
		for i, e := range v {
			list[i] = mcpArgsPlain(e)
		}
		return list
	}
	return v
}

// mcpWriteEncode is v in mcpOutwardArgs' canonical encoding.
func mcpWriteEncode(v any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// mcpOutwardAuditStore records an approved outward write's sent-as-user row and settles its outcome (db.DB).
type mcpOutwardAuditStore interface {
	RecordSentAsUser(ctx context.Context, s db.SentAsUser) (int64, error)
	SetSentAsUserOutcome(ctx context.Context, id int64, outcome string) error
}

// mcpOutwardApply is an approved outward write's step before its single do: it resolves the text the owner approved
// on the card as they saw it (outboundvoice.OutwardCardOf; their edit of field replaces it in args), checks the whole
// text the write now sends against the card's lint (outboundvoice.OutwardSentLint), records the sent-as-user row with
// that text and returns the arguments the do sends with settle, which records the do's outcome ("sent", or
// "failed_or_unknown" when the do did not return its text) on that row. An answer the voice gate refuses (an
// unacknowledged hard block, a bad edit reason) runs nothing.
func (h *Manager) mcpOutwardApply(ctx context.Context, by asker, t offeredTool, ix proto.Interaction, res proto.Resolution, args json.RawMessage, field string) (json.RawMessage, func(bool), error) {
	card, mode, linted := outboundvoice.OutwardCardOf(ctx, ix)
	draft := mcpOutwardSentText(t.item, args)
	if field != "" {
		text, from, err := outboundvoice.EffectiveOutwardWriteText(card, res, "")
		if err != nil {
			return nil, nil, err
		}
		if from != "" {
			if args, err = withMCPOutwardText(args, field, text); err != nil {
				return nil, nil, err
			}
		}
	}
	sent := mcpOutwardSentText(t.item, args)
	hits, err := outboundvoice.OutwardSentLint(card, mode, linted, res, sent)
	if err != nil {
		return nil, nil, err
	}
	editedFrom := ""
	if sent != draft {
		editedFrom = draft
	}
	st, _ := h.store.(mcpOutwardAuditStore)
	if st == nil {
		return args, func(bool) {}, nil
	}
	audit := func(s string) string { return cutRunes(cleanText(s), connector.SentTextMost) }
	row := outboundvoice.BuildOutwardWriteAuditRow(ix.ID, by.machine, by.session, string(t.ext.Record.ID), string(t.item.ID),
		audit(sent), audit(draft), audit(editedFrom), connectorwire.SentOriginAPI, hits, outboundvoice.AttestedEditReason(card.EditableText, &res),
		proto.ToneCardRef{}, time.Now())
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	id, err := st.RecordSentAsUser(rctx, row)
	if err != nil {
		h.logf("sent ledger: %s: %v", t.item.ID, err)
		return args, func(bool) {}, nil
	}
	return args, func(ok bool) {
		outcome := "failed_or_unknown"
		if ok {
			outcome = "sent"
		}
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := st.SetSentAsUserOutcome(sctx, id, outcome); err != nil && !errors.Is(err, context.Canceled) {
			h.logf("sent ledger: %s outcome: %v", t.item.ID, err)
		}
	}, nil
}

// mcpOutwardCard marks ix as an outward write's card when item is one, with the text its owner may edit, and returns
// that text's field ("" when the card has none).
func mcpOutwardCard(ix *proto.Interaction, item wire.MCPToolItem, args json.RawMessage) string {
	if !mcpOutward(item) {
		return ""
	}
	field, text := mcpOutwardTextField(item, slices.Clone(args))
	ix.OutwardWrite, ix.EditableText = true, text
	return field
}

// OutwardWrite reports whether name is an outward write offered to assistant conversations (mcpOutward) and, when it
// also declares sensitivity outward, lintText: the text a call of it with args sends to people (mcpOutwardSentText),
// which the assistant lints on its card (exttools.OutwardWriter).
func (h *Manager) OutwardWrite(name string, args json.RawMessage) (outward bool, lintText string) {
	t, ok := h.offered(context.Background(), name, true)
	if !ok || !mcpOutward(t.item) {
		return false, ""
	}
	if t.item.Sensitivity == "outward" && len(args) > 0 {
		lintText = mcpOutwardSentText(t.item, args)
	}
	return true, lintText
}
