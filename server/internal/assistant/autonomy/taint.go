package autonomy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

// untrustedQuoteTag opens quoted or forwarded third-party content a channel wrapped with
// prompts.RenderUntrustedQuotedContent; a turn carrying it is tainted as reasonUntrustedQuote, and its mark waits in
// the pending slot until that turn starts.
const (
	untrustedQuoteTag    = "<untrusted_quoted_content>"
	reasonUntrustedQuote = "untrusted_quote"
)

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
	reason       string
	clientMsgID  string
	awaitingEcho bool
	armedByEcho  bool
	at           time.Time
}

type externalDataTurnState struct {
	active               *externalDataMark
	pending              *externalDataMark
	lastUnconfirmedClear *externalDataMark
}

func (st externalDataTurnState) empty() bool {
	return st.active == nil && st.pending == nil && st.lastUnconfirmedClear == nil
}

func (st externalDataTurnState) latestAt() time.Time {
	var latest time.Time
	for _, m := range []*externalDataMark{st.active, st.pending, st.lastUnconfirmedClear} {
		if m != nil && m.at.After(latest) {
			latest = m.at
		}
	}
	return latest
}

// TrackTurnSource inspects a dispatched turn payload and records any external-data mark,
// preserving client_msg_id on untrusted quoted-content dispatches so session.echo can arm it precisely.
func (e *Engine) TrackTurnSource(machine string, p map[string]any, source *proto.MessageSource, isMeeting bool, now time.Time) {
	if e == nil || p == nil {
		return
	}
	id, _ := p["session_id"].(string)
	if id == "" {
		return
	}
	text, _ := p["text"].(string)
	if reason := DetectExternalDataTurn(text, source, isMeeting); reason != "" {
		if reason == reasonUntrustedQuote {
			clientMsgID, _ := p["client_msg_id"].(string)
			e.MarkExternalDataTurnForMessage(machine, id, clientMsgID, reason, now)
			return
		}
		e.MarkExternalDataTurn(machine, id, reason, now)
	}
}

// MarkExternalDataTurn taints session on machine as currently processing untrusted external content
// until a verified owner turn starts, TurnEnded fires, or ExternalDataTurnTTL elapses.
// Pre-delivery untrusted quoted-content dispatch marks wait in the pending slot until their turn starts
// so neither a running turn's TurnEnded nor an in-turn tool mark can erase them.
func (e *Engine) MarkExternalDataTurn(machine, session, reason string, now time.Time) {
	isPending := strings.TrimSpace(reason) == reasonUntrustedQuote
	e.markExternalDataTurn(machine, session, "", reason, isPending, now)
}

// MarkExternalDataTurnForMessage taints session on machine and associates the mark with clientMsgID
// (when non-empty) so a concurrent or delayed session.user_spoke event for the same indirect message
// does not clear the external-data mark. Marks associated with a clientMsgID (such as Siri, share
// sheet, or voice via handovers) or untrusted quoted content are stored in the pending slot so an
// in-flight previous turn's tool mark or TurnEnded cannot overwrite or clear them before their own
// turn starts and ends.
func (e *Engine) MarkExternalDataTurnForMessage(machine, session, clientMsgID, reason string, now time.Time) {
	isPending := strings.TrimSpace(clientMsgID) != "" || strings.TrimSpace(reason) == reasonUntrustedQuote
	e.markExternalDataTurn(machine, session, clientMsgID, reason, isPending, now)
}

func (e *Engine) markExternalDataTurn(machine, session, clientMsgID, reason string, isPending bool, now time.Time) {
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
	clientMsgID = strings.TrimSpace(clientMsgID)
	reason = strings.TrimSpace(reason)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.extDataTurns == nil {
		e.extDataTurns = map[externalDataKey]externalDataTurnState{}
	}
	st, exists := e.extDataTurns[key]
	if !exists && len(e.extDataTurns) >= maxExternalDataMarks {
		e.pruneExternalDataTurnsLocked(now)
	}
	if isPending {
		awaitingEcho := false
		if clientMsgID == "" && st.pending != nil && st.pending.clientMsgID != "" && now.Sub(st.pending.at) <= ExternalDataTurnTTL {
			clientMsgID = st.pending.clientMsgID
			awaitingEcho = st.pending.awaitingEcho
		} else if clientMsgID != "" && st.pending != nil && st.pending.clientMsgID == clientMsgID && now.Sub(st.pending.at) <= ExternalDataTurnTTL {
			awaitingEcho = st.pending.awaitingEcho
		}
		st.pending = &externalDataMark{
			reason:       reason,
			clientMsgID:  clientMsgID,
			awaitingEcho: awaitingEcho,
			at:           now,
		}
	} else {
		// Merge into the active slot without clobbering any queued pending mark.
		activeClientMsgID := clientMsgID
		armedByEcho := false
		if activeClientMsgID == "" && st.active != nil && st.active.clientMsgID != "" && now.Sub(st.active.at) <= ExternalDataTurnTTL {
			activeClientMsgID = st.active.clientMsgID
			armedByEcho = st.active.armedByEcho
		}
		st.active = &externalDataMark{
			reason:      reason,
			clientMsgID: activeClientMsgID,
			armedByEcho: armedByEcho,
			at:          now,
		}
	}
	e.extDataTurns[key] = st
}

// NoteExternalDataEchoJSON inspects a node event and, when it is a non-withdrawn session.echo,
// distinguishes accepted-but-unseen queued messages (Line == "") from messages that have entered
// the session transcript (Line != "") so a previous turn's working/done edges cannot clear a
// pending external-data mark prematurely.
func (e *Engine) NoteExternalDataEchoJSON(machine, event string, raw json.RawMessage) {
	if e == nil || event != "session.echo" || len(raw) == 0 {
		return
	}
	var receipt struct {
		SessionID   string    `json:"session_id"`
		ClientMsgID string    `json:"client_msg_id"`
		Line        string    `json:"line"`
		Accepted    bool      `json:"accepted"`
		Withdrawn   time.Time `json:"withdrawn"`
	}
	if json.Unmarshal(raw, &receipt) != nil || !receipt.Withdrawn.IsZero() {
		return
	}
	if strings.TrimSpace(receipt.SessionID) == "" || strings.TrimSpace(receipt.ClientMsgID) == "" {
		return
	}
	if strings.TrimSpace(receipt.Line) != "" {
		e.NoteExternalDataEchoSeen(machine, receipt.SessionID, receipt.ClientMsgID)
		return
	}
	if receipt.Accepted {
		e.NoteExternalDataEchoPending(machine, receipt.SessionID, receipt.ClientMsgID, e.nowUTC())
	}
}

// NoteExternalDataEchoPending records that the node accepted clientMsgID but has not yet matched it
// to a transcript line (Line == ""). Any working/done edge seen before this point belonged to an
// earlier turn, so a prematurely armed or cleared mark for clientMsgID returns to pending until
// NoteExternalDataEchoSeen confirms the message entered the transcript.
func (e *Engine) NoteExternalDataEchoPending(machine, session, clientMsgID string, now time.Time) {
	if e == nil {
		return
	}
	session = strings.TrimSpace(session)
	clientMsgID = strings.TrimSpace(clientMsgID)
	if session == "" || clientMsgID == "" {
		return
	}
	if now.IsZero() {
		now = e.nowUTC()
	} else {
		now = now.UTC()
	}
	machine = strings.TrimSpace(machine)
	hold := func(k externalDataKey) {
		st, ok := e.extDataTurns[k]
		if !ok {
			return
		}
		changed := false
		if st.pending != nil && st.pending.clientMsgID == clientMsgID {
			if !st.pending.awaitingEcho {
				m := *st.pending
				m.awaitingEcho = true
				st.pending = &m
				changed = true
			}
		} else if st.active != nil && st.active.clientMsgID == clientMsgID && !st.active.armedByEcho {
			m := *st.active
			m.awaitingEcho = true
			st.pending = &m
			st.active = nil
			changed = true
		} else if st.pending == nil && st.lastUnconfirmedClear != nil && st.lastUnconfirmedClear.clientMsgID == clientMsgID && now.Sub(st.lastUnconfirmedClear.at) <= ExternalDataTurnTTL {
			m := *st.lastUnconfirmedClear
			m.awaitingEcho = true
			st.pending = &m
			st.lastUnconfirmedClear = nil
			changed = true
		}
		if changed {
			e.extDataTurns[k] = st
		}
	}
	e.mu.Lock()
	if machine == "" {
		for k := range e.extDataTurns {
			if k.session == session {
				hold(k)
			}
		}
	} else {
		hold(externalDataKey{machine: machine, session: session})
		hold(externalDataKey{machine: "", session: session})
	}
	e.mu.Unlock()
}

// NoteExternalDataEchoSeen records that clientMsgID entered the session transcript (session.echo with
// non-empty Line), promoting its pending mark into the active turn so that turn's TurnEnded clears it.
func (e *Engine) NoteExternalDataEchoSeen(machine, session, clientMsgID string) {
	if e == nil {
		return
	}
	session = strings.TrimSpace(session)
	clientMsgID = strings.TrimSpace(clientMsgID)
	if session == "" || clientMsgID == "" {
		return
	}
	machine = strings.TrimSpace(machine)
	arm := func(k externalDataKey) {
		st, ok := e.extDataTurns[k]
		if !ok {
			return
		}
		changed := false
		if st.pending != nil && st.pending.clientMsgID == clientMsgID {
			m := *st.pending
			m.awaitingEcho = false
			m.armedByEcho = true
			st.active = &m
			st.pending = nil
			changed = true
		} else if st.active != nil && st.active.clientMsgID == clientMsgID && !st.active.armedByEcho {
			m := *st.active
			m.armedByEcho = true
			st.active = &m
			changed = true
		}
		if st.lastUnconfirmedClear != nil && st.lastUnconfirmedClear.clientMsgID == clientMsgID {
			st.lastUnconfirmedClear = nil
			changed = true
		}
		if changed {
			if st.empty() {
				delete(e.extDataTurns, k)
			} else {
				e.extDataTurns[k] = st
			}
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

// NoteExternalDataTurnStarted records that a turn has started on (machine, session) so a pre-delivery
// pending mark not waiting on an accepted-but-unseen session.echo promotes into the active turn and
// clears when that turn ends.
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
		st, ok := e.extDataTurns[k]
		if !ok || st.pending == nil || st.pending.awaitingEcho {
			return
		}
		m := *st.pending
		st.active = &m
		st.pending = nil
		e.extDataTurns[k] = st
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

// ClearExternalDataTurnOnTurnEnded clears the active turn's external-data mark while leaving any
// queued pending mark intact so a previous turn's TurnEnded cannot erase an upcoming turn's mark.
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
		st, ok := e.extDataTurns[k]
		if !ok || st.active == nil {
			return
		}
		if st.active.clientMsgID != "" && !st.active.armedByEcho {
			m := *st.active
			st.lastUnconfirmedClear = &m
		}
		st.active = nil
		if st.empty() {
			delete(e.extDataTurns, k)
		} else {
			e.extDataTurns[k] = st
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
		st, ok := e.extDataTurns[k]
		if !ok {
			return
		}
		if st.active != nil && !(clientMsgID != "" && st.active.clientMsgID == clientMsgID) {
			st.active = nil
		}
		if st.pending != nil && !(clientMsgID != "" && st.pending.clientMsgID == clientMsgID) {
			st.pending = nil
		}
		if st.lastUnconfirmedClear != nil && !(clientMsgID != "" && st.lastUnconfirmedClear.clientMsgID == clientMsgID) {
			st.lastUnconfirmedClear = nil
		}
		if st.empty() {
			delete(e.extDataTurns, k)
		} else {
			e.extDataTurns[k] = st
		}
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
	st, ok := e.extDataTurns[key]
	if !ok {
		return false
	}
	changed := false
	if st.active != nil && now.Sub(st.active.at) > ExternalDataTurnTTL {
		st.active = nil
		changed = true
	}
	if st.pending != nil && now.Sub(st.pending.at) > ExternalDataTurnTTL {
		st.pending = nil
		changed = true
	}
	if st.lastUnconfirmedClear != nil && now.Sub(st.lastUnconfirmedClear.at) > ExternalDataTurnTTL {
		st.lastUnconfirmedClear = nil
		changed = true
	}
	if st.empty() {
		delete(e.extDataTurns, key)
		return false
	}
	if changed {
		e.extDataTurns[key] = st
	}
	return st.active != nil || st.pending != nil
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
	for k := range e.extDataTurns {
		if k.session != session {
			continue
		}
		if e.hasActiveExternalDataMarkLocked(k, now) {
			return true
		}
	}
	return false
}

func (e *Engine) pruneExternalDataTurnsLocked(now time.Time) {
	for k := range e.extDataTurns {
		e.hasActiveExternalDataMarkLocked(k, now)
	}
	for len(e.extDataTurns) >= maxExternalDataMarks {
		var oldestKey externalDataKey
		var oldestAt time.Time
		hasOldest := false
		for k, st := range e.extDataTurns {
			at := st.latestAt()
			if !hasOldest || at.Before(oldestAt) ||
				(at.Equal(oldestAt) && (k.session < oldestKey.session || (k.session == oldestKey.session && k.machine < oldestKey.machine))) {
				oldestKey, oldestAt, hasOldest = k, at, true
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
	if strings.Contains(text, untrustedQuoteTag) {
		return reasonUntrustedQuote
	}
	return ""
}

// NoteSendTurn taints session when a sent message's text or via marker says it carries untrusted content
// (DetectExternalDataSend), keyed to clientMsgID so the message's own late session.user_spoke keeps the mark.
func (e *Engine) NoteSendTurn(machine, session, clientMsgID, text string, viaMarked bool, now time.Time) {
	if reason := DetectExternalDataSend(text, viaMarked); reason != "" {
		e.MarkExternalDataTurnForMessage(machine, session, clientMsgID, reason, now)
	}
}

// DetectExternalDataSend inspects a SendParams message for untrusted external-share or inbox-event payloads.
func DetectExternalDataSend(text string, viaMarked bool) string {
	if viaMarked {
		return "external_share_via"
	}
	return DetectExternalDataTurn(text, nil, false)
}
