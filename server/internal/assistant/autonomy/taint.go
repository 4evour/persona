package autonomy

import (
	"context"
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

type externalDataMark struct {
	reason      string
	clientMsgID string
	started     bool
	at          time.Time
}

// MarkExternalDataTurn taints session on machine as currently processing untrusted external content
// until a verified owner turn starts, TurnEnded fires, or ExternalDataTurnTTL elapses.
func (e *Engine) MarkExternalDataTurn(machine, session, reason string, now time.Time) {
	e.markExternalDataTurn(machine, session, "", reason, true, now)
}

// MarkExternalDataTurnForMessage taints session on machine and associates the mark with clientMsgID
// (when non-empty) so a concurrent or delayed session.user_spoke event for the same indirect message
// does not clear the external-data mark. Marks set prior to turn start await NoteExternalDataTurnStarted
// before TurnEnded may clear them, preventing a previous turn's TurnEnded from dropping a fresh mark.
func (e *Engine) MarkExternalDataTurnForMessage(machine, session, clientMsgID, reason string, now time.Time) {
	e.markExternalDataTurn(machine, session, clientMsgID, reason, false, now)
}

func (e *Engine) markExternalDataTurn(machine, session, clientMsgID, reason string, started bool, now time.Time) {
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
		reason:      strings.TrimSpace(reason),
		clientMsgID: strings.TrimSpace(clientMsgID),
		started:     started,
		at:          now,
	}
}

// NoteExternalDataTurnStarted marks active external-data-turn marks on session as running so the
// turn's subsequent TurnEnded can clear them.
func (e *Engine) NoteExternalDataTurnStarted(machine, session string) {
	if e == nil {
		return
	}
	session = strings.TrimSpace(session)
	if session == "" {
		return
	}
	machine = strings.TrimSpace(machine)
	markStarted := func(k externalDataKey) {
		if m, ok := e.extDataTurns[k]; ok && !m.started {
			m.started = true
			e.extDataTurns[k] = m
		}
	}
	e.mu.Lock()
	if machine == "" {
		for k := range e.extDataTurns {
			if k.session == session {
				markStarted(k)
			}
		}
	} else {
		markStarted(externalDataKey{machine: machine, session: session})
		markStarted(externalDataKey{machine: "", session: session})
	}
	e.mu.Unlock()
}

// ClearExternalDataTurnOnTurnEnded clears external-data-turn marks on session whose turn has started,
// preserving fresh pre-delivery marks whose own turn has not started yet.
func (e *Engine) ClearExternalDataTurnOnTurnEnded(machine, session string) {
	if e == nil {
		return
	}
	session = strings.TrimSpace(session)
	if session == "" {
		return
	}
	machine = strings.TrimSpace(machine)
	clearIfStarted := func(k externalDataKey) {
		if m, ok := e.extDataTurns[k]; ok && m.started {
			delete(e.extDataTurns, k)
		}
	}
	e.mu.Lock()
	if machine == "" {
		for k := range e.extDataTurns {
			if k.session == session {
				clearIfStarted(k)
			}
		}
	} else {
		clearIfStarted(externalDataKey{machine: machine, session: session})
		clearIfStarted(externalDataKey{machine: "", session: session})
	}
	e.mu.Unlock()
}

// ClearExternalDataTurn clears any active external-data-turn taint mark on session.
func (e *Engine) ClearExternalDataTurn(machine, session string) {
	e.ClearExternalDataTurnForMessage(context.Background(), machine, session, "")
}

// ClearExternalDataTurnForHumanSend clears any active external-data-turn taint mark on session when
// a verified owner message is accepted by SendParams, and records clientMsgID so a delayed
// session.user_spoke for that same message cannot clear a tool-result mark set later in the turn.
func (e *Engine) ClearExternalDataTurnForHumanSend(machine, session, clientMsgID string, now time.Time) {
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
	clientMsgID = strings.TrimSpace(clientMsgID)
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
	if clientMsgID != "" {
		if e.handledHumanMsgs == nil {
			e.handledHumanMsgs = map[handledHumanMsgKey]time.Time{}
		}
		hk := handledHumanMsgKey{machine: machine, session: session, clientMsgID: clientMsgID}
		if _, exists := e.handledHumanMsgs[hk]; !exists && len(e.handledHumanMsgs) >= maxExternalDataMarks {
			e.pruneHandledHumanMsgsLocked(now)
		}
		e.handledHumanMsgs[hk] = now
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
	if e == nil || IsExternalDataTurnContext(ctx) {
		return
	}
	session = strings.TrimSpace(session)
	if session == "" {
		return
	}
	machine = strings.TrimSpace(machine)
	clientMsgID = strings.TrimSpace(clientMsgID)
	now := e.nowUTC()
	e.mu.Lock()
	defer e.mu.Unlock()
	if clientMsgID != "" && e.isHandledHumanMsgLocked(machine, session, clientMsgID, now) {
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

func (e *Engine) isHandledHumanMsgLocked(machine, session, clientMsgID string, now time.Time) bool {
	if len(e.handledHumanMsgs) == 0 {
		return false
	}
	check := func(k handledHumanMsgKey) bool {
		at, ok := e.handledHumanMsgs[k]
		if !ok {
			return false
		}
		if now.Sub(at) > ExternalDataTurnTTL {
			delete(e.handledHumanMsgs, k)
			return false
		}
		return true
	}
	if machine != "" {
		if check(handledHumanMsgKey{machine: machine, session: session, clientMsgID: clientMsgID}) {
			return true
		}
		return check(handledHumanMsgKey{machine: "", session: session, clientMsgID: clientMsgID})
	}
	for k, at := range e.handledHumanMsgs {
		if k.session != session || k.clientMsgID != clientMsgID {
			continue
		}
		if now.Sub(at) > ExternalDataTurnTTL {
			delete(e.handledHumanMsgs, k)
			continue
		}
		return true
	}
	return false
}

func (e *Engine) pruneHandledHumanMsgsLocked(now time.Time) {
	for k, at := range e.handledHumanMsgs {
		if now.Sub(at) > ExternalDataTurnTTL {
			delete(e.handledHumanMsgs, k)
		}
	}
	for len(e.handledHumanMsgs) >= maxExternalDataMarks {
		var oldestKey handledHumanMsgKey
		var oldestAt time.Time
		hasOldest := false
		for k, at := range e.handledHumanMsgs {
			if !hasOldest || at.Before(oldestAt) ||
				(at.Equal(oldestAt) && (k.session < oldestKey.session || (k.session == oldestKey.session && (k.machine < oldestKey.machine || (k.machine == oldestKey.machine && k.clientMsgID < oldestKey.clientMsgID))))) {
				oldestKey, oldestAt, hasOldest = k, at, true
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
