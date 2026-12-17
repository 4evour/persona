package extmgr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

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
//   - the card carries the call's canonical arguments (mcpWriteArgs: no name written twice, even in other capitals)
//     and the text the owner may edit (the first of its visible_text_fields that is a top-level string), and the
//     edited arguments are what the single do sends;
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
// to field under case folding goes (mcpWriteArgs refused such a call already), so no second spelling outlasts the edit.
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
// sent-as-user row: the values of all its visible text fields (the visible-write fallback fields when it declares
// none).
func mcpOutwardSentText(item wire.MCPToolItem, args json.RawMessage) string {
	fields := item.VisibleTextFields
	if len(fields) == 0 {
		fields = visiblewrite.FallbackVisibleTextFields()
	}
	return strings.Join(visiblewrite.ExtractFieldValues(args, fields), "\n")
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
