package extmgr

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/sdk/go/wire"
	"github.com/nwverse/persona/server/internal/assistant/outboundvoice"
	"github.com/nwverse/persona/server/internal/connectorwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/visiblewrite"
)

// Outward extension writes: a contributes.mcp_tools write (access write or mixed) whose manifest declares audience
// human_external sends text to people outside the owner's own space. callMCPWrite holds every one of them to one rule,
// read from the manifest and never from a tool's name:
//   - the owner answers its card themselves, even under autonomous policy (approval.Operation.OwnerOnly; the legacy
//     one-shot path refuses an answer that is not the owner's own, waitPrepared);
//   - the card carries the text it sends (the first of its visible_text_fields that is a top-level string in the
//     call's arguments) for the owner to edit, and the edited text is what the single do sends;
//   - the assistant lints that text before the owner sees it when the tool also declares sensitivity outward
//     (outboundvoice.LintOutwardIngress on the prepared-card bridge);
//   - the card detaches from the conversation after mcpOutwardInitialWait while it stays answerable for its full
//     lifetime (approval.Operation.InitialWait);
//   - an approved write leaves a sent-as-user row with the text that went out, its outcome settled after the do.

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

// withMCPOutwardText is args with the top-level field set to text: what the owner's edit sends.
func withMCPOutwardText(args json.RawMessage, field, text string) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(args, &fields); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(text)
	if err != nil {
		return nil, err
	}
	fields[field] = raw
	return json.Marshal(fields)
}

// mcpOutwardSentText is the text an outward write without an editable field sends, for its sent-as-user row: the
// values of its visible text fields (the visible-write fallback fields when it declares none).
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
// (their edit of field replaces it in args), records the sent-as-user row and returns the arguments the do sends
// with settle, which records the do's outcome ("sent", or "failed_or_unknown" when the do did not return its text) on
// that row. An answer the voice gate refuses (an unacknowledged hard block, a bad edit reason) runs nothing.
func (h *Manager) mcpOutwardApply(ctx context.Context, by asker, t offeredTool, ix proto.Interaction, res proto.Resolution, args json.RawMessage, field string) (json.RawMessage, func(bool), error) {
	sent, editedFrom := mcpOutwardSentText(t.item, args), ""
	if field != "" {
		text, from, err := outboundvoice.EffectiveOutwardWriteText(ix, res, "")
		if err != nil {
			return nil, nil, err
		}
		if from != "" {
			edited, err := withMCPOutwardText(args, field, text)
			if err != nil {
				return nil, nil, err
			}
			args = edited
		}
		sent, editedFrom = text, from
	}
	st, _ := h.store.(mcpOutwardAuditStore)
	if st == nil {
		return args, func(bool) {}, nil
	}
	row := outboundvoice.BuildOutwardWriteAuditRow(ix.ID, by.machine, by.session, string(t.ext.Record.ID), string(t.item.ID),
		cleanText(sent), ix.EditableText, editedFrom, connectorwire.SentOriginAPI, nil, outboundvoice.AttestedEditReason(ix.EditableText, &res),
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
