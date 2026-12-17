package autonomy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

type externalDataTurnContextKey struct{}

// WithExternalDataTurnContext marks ctx as executing inside an untrusted external-data turn.
func WithExternalDataTurnContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, externalDataTurnContextKey{}, true)
}

// IsExternalDataTurnContext reports whether ctx was tagged as an untrusted external-data turn.
func IsExternalDataTurnContext(ctx context.Context) bool {
	v, _ := ctx.Value(externalDataTurnContextKey{}).(bool)
	return v
}

type externalDataKey struct {
	machine string
	session string
}

type handledHumanMsgKey struct {
	machine     string
	session     string
	clientMsgID string
}

type handledHumanMsgEntry struct {
	at    time.Time
	count int
}

type externalDataMark struct {
	reason        string
	clientMsgID   string
	awaitingStart bool
	at            time.Time
}

// MarkExternalDataTurn taints session on machine as currently processing untrusted external content
// until a verified owner turn starts, TurnEnded fires, or ExternalDataTurnTTL elapses.
// Pre-delivery meeting_transcript dispatch marks wait for TurnStarted before TurnEnded can clear them.
func (e *Engine) MarkExternalDataTurn(machine, session, reason string, now time.Time) {
	awaitingStart := strings.TrimSpace(reason) == "meeting_transcript"
	e.markExternalDataTurn(machine, session, "", reason, awaitingStart, now)
}

// MarkExternalDataTurnForMessage taints session on machine and associates the mark with clientMsgID
// (when non-empty) so a concurrent or delayed session.user_spoke event for the same indirect message
// does not clear the external-data mark. Marks associated with a clientMsgID (such as Siri, share
// sheet, or voice via handovers) or meeting_transcript content wait for their own TurnStarted before
// TurnEnded clears them, protecting against a previous turn's late TurnEnded while still clearing
// when the marked turn itself finishes.
func (e *Engine) MarkExternalDataTurnForMessage(machine, session, clientMsgID, reason string, now time.Time) {
	awaitingStart := strings.TrimSpace(clientMsgID) != "" || strings.TrimSpace(reason) == "meeting_transcript"
	e.markExternalDataTurn(machine, session, clientMsgID, reason, awaitingStart, now)
}

func (e *Engine) markExternalDataTurn(machine, session, clientMsgID, reason string, awaitingStart bool, now time.Time) {
	if e == nil {
		return
	}
	session = strings.TrimSpace(session)
	if session == "" {
		return
	}
	if now.IsZero() {
		now = e.nowUTC()
	} else {
		now = now.UTC()
	}
	key := externalDataKey{machine: strings.TrimSpace(machine), session: session}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.extDataTurns == nil {
		e.extDataTurns = map[externalDataKey]externalDataMark{}
	}
	if _, exists := e.extDataTurns[key]; !exists && len(e.extDataTurns) >= maxExternalDataMarks {
		e.pruneExternalDataTurnsLocked(now)
	}
	e.extDataTurns[key] = externalDataMark{
		reason:        strings.TrimSpace(reason),
		clientMsgID:   strings.TrimSpace(clientMsgID),
		awaitingStart: awaitingStart,
		at:            now,
	}
}

// NoteExternalDataTurnStarted records that a turn has started on (machine, session) so a pre-delivery
// external-data mark recorded before delivery can clear when this turn ends.
func (e *Engine) NoteExternalDataTurnStarted(machine, session string) {
	if e == nil {
		return
	}
	session = strings.TrimSpace(session)
	if session == "" {
		return
	}
	machine = strings.TrimSpace(machine)
	arm := func(k externalDataKey) {
		if m, ok := e.extDataTurns[k]; ok && m.awaitingStart {
			m.awaitingStart = false
			e.extDataTurns[k] = m
		}
	}
	e.mu.Lock()
	if machine == "" {
		for k := range e.extDataTurns {
			if k.session == session {
				arm(k)
			}
		}
	} else {
		arm(externalDataKey{machine: machine, session: session})
		arm(externalDataKey{machine: "", session: session})
	}
	e.mu.Unlock()
}

// ClearExternalDataTurnOnTurnEnded clears external-data-turn marks on session once the marked turn
// has started (or immediately for marks recorded mid-turn / without awaitingStart), skipping marks
// still awaiting their own TurnStarted so a previous turn's late TurnEnded cannot clear them.
func (e *Engine) ClearExternalDataTurnOnTurnEnded(machine, session string) {
	if e == nil {
		return
	}
	session = strings.TrimSpace(session)
	if session == "" {
		return
	}
	machine = strings.TrimSpace(machine)
	clearIfAllowed := func(k externalDataKey) {
		if m, ok := e.extDataTurns[k]; ok && !m.awaitingStart {
			delete(e.extDataTurns, k)
		}
	}
	e.mu.Lock()
	if machine == "" {
		for k := range e.extDataTurns {
			if k.session == session {
				clearIfAllowed(k)
			}
		}
	} else {
		clearIfAllowed(externalDataKey{machine: machine, session: session})
		clearIfAllowed(externalDataKey{machine: "", session: session})
	}
	e.mu.Unlock()
}

// ClearExternalDataTurn clears any active external-data-turn taint mark on session.
func (e *Engine) ClearExternalDataTurn(machine, session string) {
	e.ClearExternalDataTurnForMessage(context.Background(), machine, session, "")
}

func handledHumanToken(clientMsgID, text string) string {
	if id := strings.TrimSpace(clientMsgID); id != "" {
		return "id:" + id
	}
	if clean := strings.TrimSpace(text); clean != "" {
		sum := sha256.Sum256([]byte(clean))
		return "text:" + hex.EncodeToString(sum[:16])
	}
	return ""
}

// ClearExternalDataTurnForHumanSend clears any active external-data-turn taint mark on session when
// a verified owner message is accepted by SendParams, and records clientMsgID (or a text digest when
// no client_msg_id was provided) so a delayed session.user_spoke for that same message cannot clear
// an in-turn tool mark set later in the turn.
func (e *Engine) ClearExternalDataTurnForHumanSend(machine, session, clientMsgID, text string, now time.Time) {
	if e == nil {
		return
	}
	session = strings.TrimSpace(session)
	if session == "" {
		return
	}
	if now.IsZero() {
		now = e.nowUTC()
	} else {
		now = now.UTC()
	}
	machine = strings.TrimSpace(machine)
	token := handledHumanToken(clientMsgID, text)
	e.mu.Lock()
	if machine == "" {
		for k := range e.extDataTurns {
			if k.session == session {
				delete(e.extDataTurns, k)
			}
		}
	} else {
		delete(e.extDataTurns, externalDataKey{machine: machine, session: session})
		delete(e.extDataTurns, externalDataKey{machine: "", session: session})
	}
	if token != "" {
		if e.handledHumanMsgs == nil {
			e.handledHumanMsgs = map[handledHumanMsgKey]handledHumanMsgEntry{}
		}
		hk := handledHumanMsgKey{machine: machine, session: session, clientMsgID: token}
		if _, exists := e.handledHumanMsgs[hk]; !exists && len(e.handledHumanMsgs) >= maxExternalDataMarks {
			e.pruneHandledHumanMsgsLocked(now)
		}
		if strings.TrimSpace(clientMsgID) == "" {
			if prev, ok := e.handledHumanMsgs[hk]; ok && now.Sub(prev.at) <= ExternalDataTurnTTL {
				e.handledHumanMsgs[hk] = handledHumanMsgEntry{at: now, count: prev.count + 1}
			} else {
				e.handledHumanMsgs[hk] = handledHumanMsgEntry{at: now, count: 1}
			}
		} else {
			e.handledHumanMsgs[hk] = handledHumanMsgEntry{at: now, count: 1}
		}
	}
	e.mu.Unlock()
}

// MarkIndirectCtx returns ctx tagged as an indirect external-data turn when indirect is true.
func MarkIndirectCtx(ctx context.Context, indirect bool) context.Context {
	if !indirect {
		return ctx
	}
	return WithExternalDataTurnContext(ctx)
}

// ClearExternalDataTurnForMessage clears active external-data-turn taint marks on session unless ctx
// marks an indirect event, clientMsgID was already handled by SendParams, or the active mark was
// recorded for the same non-empty clientMsgID.
func (e *Engine) ClearExternalDataTurnForMessage(ctx context.Context, machine, session, clientMsgID string) {
	e.ClearExternalDataTurnForUserSpoke(ctx, machine, session, clientMsgID, "")
}

// ClearExternalDataTurnForUserSpoke clears active external-data-turn taint marks on session unless ctx
// marks an indirect/non-person event, the message (by clientMsgID or id-less text digest) was already
// handled by SendParams, or the active mark was recorded for the same non-empty clientMsgID.
func (e *Engine) ClearExternalDataTurnForUserSpoke(ctx context.Context, machine, session, clientMsgID, text string) {
	if e == nil || IsExternalDataTurnContext(ctx) {
		return
	}
	session = strings.TrimSpace(session)
	if session == "" {
		return
	}
	machine = strings.TrimSpace(machine)
	clientMsgID = strings.TrimSpace(clientMsgID)
	token := handledHumanToken(clientMsgID, text)
	consume := clientMsgID == "" && token != ""
	now := e.nowUTC()
	e.mu.Lock()
	defer e.mu.Unlock()
	if token != "" && e.isHandledHumanMsgLocked(machine, session, token, consume, now) {
		return
	}
	clearIfAllowed := func(k externalDataKey) {
		if clientMsgID != "" {
			if m, ok := e.extDataTurns[k]; ok && m.clientMsgID != "" && m.clientMsgID == clientMsgID {
				return
			}
		}
		delete(e.extDataTurns, k)
	}
	if machine == "" {
		for k := range e.extDataTurns {
			if k.session == session {
				clearIfAllowed(k)
			}
		}
	} else {
		clearIfAllowed(externalDataKey{machine: machine, session: session})
		clearIfAllowed(externalDataKey{machine: "", session: session})
	}
}

func (e *Engine) isHandledHumanMsgLocked(machine, session, token string, consume bool, now time.Time) bool {
	if len(e.handledHumanMsgs) == 0 {
		return false
	}
	check := func(k handledHumanMsgKey) bool {
		entry, ok := e.handledHumanMsgs[k]
		if !ok {
			return false
		}
		if now.Sub(entry.at) > ExternalDataTurnTTL {
			delete(e.handledHumanMsgs, k)
			return false
		}
		if consume {
			if entry.count > 1 {
				entry.count--
				e.handledHumanMsgs[k] = entry
			} else {
				delete(e.handledHumanMsgs, k)
			}
		}
		return true
	}
	if machine != "" {
		if check(handledHumanMsgKey{machine: machine, session: session, clientMsgID: token}) {
			return true
		}
		return check(handledHumanMsgKey{machine: "", session: session, clientMsgID: token})
	}
	for k, entry := range e.handledHumanMsgs {
		if k.session != session || k.clientMsgID != token {
			continue
		}
		if now.Sub(entry.at) > ExternalDataTurnTTL {
			delete(e.handledHumanMsgs, k)
			continue
		}
		if consume {
			if entry.count > 1 {
				entry.count--
				e.handledHumanMsgs[k] = entry
			} else {
				delete(e.handledHumanMsgs, k)
			}
		}
		return true
	}
	return false
}

func (e *Engine) pruneHandledHumanMsgsLocked(now time.Time) {
	for k, entry := range e.handledHumanMsgs {
		if now.Sub(entry.at) > ExternalDataTurnTTL {
			delete(e.handledHumanMsgs, k)
		}
	}
	for len(e.handledHumanMsgs) >= maxExternalDataMarks {
		var oldestKey handledHumanMsgKey
		var oldestAt time.Time
		hasOldest := false
		for k, entry := range e.handledHumanMsgs {
			if !hasOldest || entry.at.Before(oldestAt) ||
				(entry.at.Equal(oldestAt) && (k.session < oldestKey.session || (k.session == oldestKey.session && (k.machine < oldestKey.machine || (k.machine == oldestKey.machine && k.clientMsgID < oldestKey.clientMsgID))))) {
				oldestKey, oldestAt, hasOldest = k, entry.at, true
			}
		}
		if !hasOldest {
			break
		}
		delete(e.handledHumanMsgs, oldestKey)
	}
}

func (e *Engine) hasActiveExternalDataMarkLocked(key externalDataKey, now time.Time) bool {
	m, ok := e.extDataTurns[key]
	if !ok {
		return false
	}
	if now.Sub(m.at) > ExternalDataTurnTTL {
		delete(e.extDataTurns, key)
		return false
	}
	return true
}

// HasExternalDataTurn reports whether (machine, session) has an active external-data-turn taint mark.
func (e *Engine) HasExternalDataTurn(machine, session string, now time.Time) bool {
	if e == nil {
		return false
	}
	session = strings.TrimSpace(session)
	if session == "" {
		return false
	}
	if now.IsZero() {
		now = e.nowUTC()
	} else {
		now = now.UTC()
	}
	machine = strings.TrimSpace(machine)
	e.mu.Lock()
	defer e.mu.Unlock()
	if machine != "" {
		if e.hasActiveExternalDataMarkLocked(externalDataKey{machine: machine, session: session}, now) {
			return true
		}
		return e.hasActiveExternalDataMarkLocked(externalDataKey{machine: "", session: session}, now)
	}
	if e.hasActiveExternalDataMarkLocked(externalDataKey{machine: "", session: session}, now) {
		return true
	}
	for k, m := range e.extDataTurns {
		if k.session != session {
			continue
		}
		if now.Sub(m.at) > ExternalDataTurnTTL {
			delete(e.extDataTurns, k)
			continue
		}
		return true
	}
	return false
}

func (e *Engine) pruneExternalDataTurnsLocked(now time.Time) {
	for k, m := range e.extDataTurns {
		if now.Sub(m.at) > ExternalDataTurnTTL {
			delete(e.extDataTurns, k)
		}
	}
	for len(e.extDataTurns) >= maxExternalDataMarks {
		var oldestKey externalDataKey
		var oldestAt time.Time
		hasOldest := false
		for k, m := range e.extDataTurns {
			if !hasOldest || m.at.Before(oldestAt) ||
				(m.at.Equal(oldestAt) && (k.session < oldestKey.session || (k.session == oldestKey.session && k.machine < oldestKey.machine))) {
				oldestKey, oldestAt, hasOldest = k, m.at, true
			}
		}
		if !hasOldest {
			break
		}
		delete(e.extDataTurns, oldestKey)
	}
}

// DetectExternalDataTurn inspects a dispatched turn's text, MessageSource, and meeting flag to detect
// untrusted external or stranger-originated content injected into a conversation or Agent session.
func DetectExternalDataTurn(text string, source *proto.MessageSource, isMeeting bool) string {
	if isMeeting {
		return "meeting_turn"
	}
	if source != nil {
		if source.Kind == proto.SourceExtension {
			return "extension_event"
		}
		if source.Kind == proto.SourceNotice && strings.EqualFold(strings.TrimSpace(source.Title), "Inbox") {
			return "inbox_notice"
		}
	}
	if strings.Contains(text, "<persona-untrusted-inbox-event>") {
		return "inbox_forward_event"
	}
	if strings.Contains(text, "<persona_inbox_event>") {
		return "external_inbox_event"
	}
	if strings.Contains(text, "<untrusted_meeting_transcript>") {
		return "meeting_transcript"
	}
	return ""
}

// DetectExternalDataSend inspects a SendParams message for untrusted external-share or inbox-event payloads.
func DetectExternalDataSend(text string, viaMarked bool) string {
	if viaMarked {
		return "external_share_via"
	}
	return DetectExternalDataTurn(text, nil, false)
}
