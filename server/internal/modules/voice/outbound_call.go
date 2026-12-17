package voice

import (
	"context"
	"encoding/json"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/cardredline"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// modeCall is start.mode for an answered outbound proactive call (docs/assistant/urgent-call.md).
const (
	modeCall        = "call"
	codeCallInvalid = "call_invalid"
)

const (
	// maxVoiceShellCommandRunes caps shell commands eligible for medium-risk spoken confirmation (M4).
	maxVoiceShellCommandRunes = 200
	// maxOutboundCallAnswerAge limits how old an answered call may be when opening mode "call" (S5).
	maxOutboundCallAnswerAge = 5 * time.Minute
)

// outboundCallPacket is the reusable context packet passed in start.context_packet or fetched
// from GET /api/v1/assistant/calls/{id} when an outbound call enters a realtime duplex session.
type outboundCallPacket struct {
	Call            string `json:"call_id,omitempty"`
	Purpose         string `json:"purpose,omitempty"`
	Rule            string `json:"rule_id,omitempty"`
	RuleText        string `json:"rule_text,omitempty"`
	Title           string `json:"title,omitempty"`
	OpeningLine     string `json:"opening_line,omitempty"`
	Reason          string `json:"reason,omitempty"`
	Body            string `json:"body,omitempty"`
	Severity        string `json:"severity,omitempty"`
	FallbackAfterMS int    `json:"fallback_after_ms,omitempty"`
}

// outboundCallState tracks an outbound call's context packet inside a realtime voice conversation.
type outboundCallState struct {
	callRef string
	packet  *outboundCallPacket
	opened  bool
}

func (o *outboundCallState) promptData(lang i18n.Lang) *prompts.VoiceOutboundCall {
	if o == nil {
		return nil
	}
	p := o.packet
	if p == nil {
		return &prompts.VoiceOutboundCall{Lang: string(lang), Ref: o.callRef}
	}
	return &prompts.VoiceOutboundCall{
		Lang:        string(lang),
		Ref:         firstNonEmpty(p.Call, o.callRef),
		Purpose:     p.Purpose,
		Title:       clipRunes(oneLine(p.Title), 80),
		OpeningLine: clipRunes(oneLine(p.OpeningLine), 240),
		Reason:      clipRunes(oneLine(p.Reason), 240),
		Body:        clipRunes(oneLine(p.Body), 400),
		Severity:    p.Severity,
	}
}

func (o *outboundCallState) openingLine() string {
	if o == nil || o.packet == nil {
		return ""
	}
	return strings.TrimSpace(o.packet.OpeningLine)
}

func outboundOpeningPrompt(l i18n.Lang, p *outboundCallPacket) words {
	line := ""
	if p != nil {
		line = strings.TrimSpace(p.OpeningLine)
		if line == "" {
			line = strings.TrimSpace(firstNonEmpty(p.Reason, p.Title))
		}
	}
	line = clipRunes(oneLine(line), 240)
	return plainWords(prompts.RenderVoiceCallOpening(prompts.VoiceCallOpening{
		Lang:        string(l),
		OpeningLine: line,
	}))
}

type urgentCallLookup struct {
	packet       *outboundCallPacket
	callState    string
	conversation string
	answeredAt   time.Time
}

// urgentCall fetches and verifies an outbound call's live record and context packet from the hub.
func (h *hubClient) urgentCall(ctx context.Context, callRef string) (urgentCallLookup, error) {
	var res struct {
		Title         string              `json:"title"`
		Happening     string              `json:"happening"`
		Body          string              `json:"body"`
		Why           string              `json:"why"`
		State         string              `json:"state"`
		Conversation  string              `json:"conversation_id"`
		AnsweredAt    string              `json:"answered_at"`
		ContextPacket *outboundCallPacket `json:"context_packet"`
	}
	if err := h.call(ctx, "GET", "/api/v1/assistant/calls/"+url.PathEscape(callRef), nil, &res); err != nil {
		return urgentCallLookup{}, err
	}
	var answeredAt time.Time
	if res.AnsweredAt != "" {
		answeredAt, _ = time.Parse(time.RFC3339, res.AnsweredAt)
	}
	var pkt *outboundCallPacket
	if res.ContextPacket != nil {
		cp := *res.ContextPacket
		if cp.Call == "" {
			cp.Call = callRef
		}
		pkt = &cp
	} else if res.Title != "" || res.Happening != "" || res.Body != "" {
		reason := firstNonEmpty(res.Happening, res.Body)
		pkt = &outboundCallPacket{
			Call:        callRef,
			Title:       res.Title,
			OpeningLine: firstNonEmpty(reason, res.Title),
			Reason:      reason,
			Body:        res.Body,
		}
	}
	return urgentCallLookup{
		packet:       pkt,
		callState:    strings.TrimSpace(res.State),
		conversation: strings.TrimSpace(res.Conversation),
		answeredAt:   answeredAt,
	}, nil
}

// ---- Three-tier spoken approval classification (mode: "call", strict whitelist) ----

const (
	// tierHigh: delete, outward send, deploy, all file writes (hub cannot verify node symlink realpaths), all plans,
	// forms/secrets, hub-classified owner decisions, or anything outside the narrow whitelists -> strictly on-screen only.
	tierHigh = iota
	// tierMedium: strictly whitelisted local test commands -> verbatim target read-back + explicit "confirm" after reply-end.
	tierMedium
	// tierLow: ordinary questions and manager-verified read-only actions -> direct once the owner has engaged in the call.
	tierLow
)

// classifyCallApproval enforces the shared fail-closed whitelist for spoken approvals during an outbound call:
//   - tierHigh: any hub DecisionClass, Private, OwnerProposal, ApprovalBatchID, OutwardWrite, MessagePreview,
//     Secret, form fields, OwnerOnly, Delegate, Reversible=false, requiresScreenConfirm, all plans (IxPlan),
//     screens/elicitations, all file-write tools, or any permission outside cardredline.ClassifyVoicePermission;
//   - tierLow: voiceAnswerable questions, manager-verified ReadOnlyCommand, or workspace-scoped Read/Grep/Glob/LS whose
//     every input key is known and checked;
//   - tierMedium: strictly parsed local test commands (`go test` with safe flags + "./" workspace package paths,
//     or zero-argument `npm test` / `make test` / `cargo test`), the input's only command, run in the session's
//     directory without an environment of its own.
func classifyCallApproval(ix proto.Interaction) int {
	if requiresScreenConfirm(ix) || ix.OutwardWrite || ix.MessagePreview != nil || ix.Secret || len(ix.Fields) > 0 ||
		ix.DecisionClass.Valid() || ix.Private || ix.OwnerProposal || ix.ApprovalBatchID != "" ||
		ix.OwnerOnly || ix.Delegate != nil || (ix.Reversible != nil && !*ix.Reversible) {
		return tierHigh
	}
	switch ix.Kind {
	case proto.IxQuestion:
		if voiceAnswerable(ix) {
			return tierLow
		}
		return tierHigh
	case proto.IxPermission:
		switch cardredline.ClassifyVoicePermission(ix) {
		case cardredline.VoicePermissionReadOnly:
			return tierLow
		case cardredline.VoicePermissionLocalTest:
			return tierMedium
		default:
			return tierHigh
		}
	default:
		return tierHigh
	}
}

func extractToolPath(raw json.RawMessage) string    { return cardredline.ExtractToolPath(raw) }
func extractToolCommand(raw json.RawMessage) string { return cardredline.ExtractToolCommand(raw) }
func globNamesHidden(pattern string) bool           { return cardredline.GlobNamesHidden(pattern) }
func pathWithinWorkspace(cwd, target string) bool {
	return cardredline.PathWithinWorkspace(cwd, target)
}

// isSafeWorkspaceWritePath rejects workspace escapes, any dot-prefixed path segment
// (.git, .claude, .codex, .cursor, .vscode, .idea, .husky, .github, .envrc, .npmrc, .pypirc, etc.),
// and build/task control files (Makefile, package.json, build.rs, *.gradle, Package.swift).
func isSafeWorkspaceWritePath(cwd, target string) bool {
	if !pathWithinWorkspace(cwd, target) {
		return false
	}
	cleanTarget := filepath.Clean(strings.TrimSpace(target))
	rel := cleanTarget
	if cwd != "" {
		cleanCwd := filepath.Clean(cwd)
		resolved := cleanTarget
		if !filepath.IsAbs(resolved) {
			resolved = filepath.Join(cleanCwd, resolved)
		}
		var err error
		rel, err = filepath.Rel(cleanCwd, resolved)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return false
		}
	}
	slash := filepath.ToSlash(rel)
	for _, seg := range strings.Split(slash, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.HasPrefix(seg, ".") {
			return false
		}
	}
	base := strings.ToLower(filepath.Base(slash))
	switch base {
	case "makefile", "gnumakefile", "package.json", "build.rs", "package.swift":
		return false
	}
	if strings.HasSuffix(base, ".gradle") || strings.HasSuffix(base, ".gradle.kts") {
		return false
	}
	return true
}

// approvalTargetSummary builds a verbatim, server-generated target description from the actual tool input
// (never trusting the agent-written ix.Summary).
func approvalTargetSummary(ix proto.Interaction) string {
	if ix.Kind == proto.IxPlan {
		for _, line := range strings.Split(ix.Plan, "\n") {
			if t := strings.TrimSpace(strings.TrimLeft(line, "#*- ")); t != "" {
				return clipRunes(oneLine(t), maxVoiceShellCommandRunes)
			}
		}
		return "plan"
	}
	tool := firstNonEmpty(strings.TrimSpace(ix.ToolName), ix.Kind)
	if cmd := extractToolCommand(ix.ToolInput); cmd != "" {
		return clipRunes(oneLine(tool+": "+cmd), maxVoiceShellCommandRunes+20)
	}
	if p := extractToolPath(ix.ToolInput); p != "" {
		return clipRunes(oneLine(tool+": "+p), maxVoiceShellCommandRunes+20)
	}
	return clipRunes(oneLine(tool), 80)
}

const confirmTrimChars = ".,!?;:。，！？；：「」\"'" // i18n-ignore: spoken utterance punctuation

var (
	explicitConfirmWords = map[string]bool{
		"confirm":      true,
		"confirmed":    true,
		"i confirm":    true,
		"yes confirm":  true,
		"yes, confirm": true,
		"确认":           true, // i18n-ignore: spoken confirm match
		"我确认":          true, // i18n-ignore: spoken confirm match
		"确认执行":         true, // i18n-ignore: spoken confirm match
		"确认批准":         true, // i18n-ignore: spoken confirm match
		"確認":           true, // i18n-ignore: spoken confirm match
		"確認します":        true, // i18n-ignore: spoken confirm match
		"確認した":         true, // i18n-ignore: spoken confirm match
	}
	explicitDenyWords = map[string]bool{
		"cancel": true,
		"deny":   true,
		"reject": true,
		"no":     true,
		"stop":   true,
		"don't":  true,
		"do not": true,
		"取消":     true, // i18n-ignore: spoken deny match
		"拒绝":     true, // i18n-ignore: spoken deny match
		"不要":     true, // i18n-ignore: spoken deny match
		"不行":     true, // i18n-ignore: spoken deny match
		"别做":     true, // i18n-ignore: spoken deny match
		"キャンセル":  true, // i18n-ignore: spoken deny match
		"拒否":     true, // i18n-ignore: spoken deny match
		"やめて":    true, // i18n-ignore: spoken deny match
		"いいえ":    true, // i18n-ignore: spoken deny match
	}
)

// isExplicitConfirmWord reports whether text is an exact whole-utterance confirmation word (after trimming
// whitespace and punctuation). Questions, negations, and partial substring matches always return false.
func isExplicitConfirmWord(text string) bool {
	if strings.ContainsAny(text, "?？") { // i18n-ignore: question mark check
		return false
	}
	low := strings.ToLower(strings.TrimSpace(strings.Trim(strings.TrimSpace(text), confirmTrimChars)))
	low = strings.Join(strings.Fields(low), " ")
	if low == "" {
		return false
	}
	return explicitConfirmWords[low]
}

// isDenyWord reports whether text explicitly cancels or denies an approval card.
func isDenyWord(text string) bool {
	low := strings.ToLower(strings.TrimSpace(strings.Trim(strings.TrimSpace(text), confirmTrimChars)))
	low = strings.Join(strings.Fields(low), " ")
	if low == "" {
		return false
	}
	return explicitDenyWords[low]
}
