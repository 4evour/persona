package autonomy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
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
// prompts.RenderUntrustedQuotedContent; a turn carrying it is tainted as reasonUntrustedQuote, and its mark waits with
// the pending marks until that turn starts.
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

// externalDataMark is one message's or turn's mark. clientMsgID names the message: its client_msg_id, or the once_id
// of a relay (internal/assistant relay_once.go), which has none. awaitingEcho holds a pending mark back from the next
// turn to start: the node took the message but has not run it yet (an accepted session.echo with no line, or an
// assistant.send it queued behind a running turn).
type externalDataMark struct {
	reason       string
	clientMsgID  string
	awaitingEcho bool
	armedByEcho  bool
	at           time.Time
}

// externalDataTurnState is one conversation's marks: the running turn's, the marks of messages whose turns have not
// started yet, oldest first, each one waiting for a turn of its own, and the last mark a turn's end cleared before
// its message was confirmed.
type externalDataTurnState struct {
	active               *externalDataMark
	pending              []externalDataMark
	lastUnconfirmedClear *externalDataMark
}

func (st externalDataTurnState) empty() bool {
	return st.active == nil && len(st.pending) == 0 && st.lastUnconfirmedClear == nil
}

func (st externalDataTurnState) latestAt() time.Time {
	var latest time.Time
	for _, m := range []*externalDataMark{st.active, st.lastUnconfirmedClear} {
		if m != nil && m.at.After(latest) {
			latest = m.at
		}
	}
	for _, m := range st.pending {
		if m.at.After(latest) {
			latest = m.at
		}
	}
	return latest
}

// pendingOf is the index of the pending mark of the message clientMsgID, or -1.
func (st externalDataTurnState) pendingOf(clientMsgID string) int {
	if clientMsgID == "" {
		return -1
	}
	return slices.IndexFunc(st.pending, func(m externalDataMark) bool { return m.clientMsgID == clientMsgID })
}

// TrackTurnSource inspects a dispatched turn payload and records any external-data mark,
// preserving client_msg_id (or, for a relay, its once_id) on untrusted quoted-content dispatches so session.echo or the
// relay's landing can arm it precisely.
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
			e.MarkExternalDataTurnForMessage(machine, id, turnMessageID(p), reason, now)
			return
		}
		e.MarkExternalDataTurn(machine, id, reason, now)
	}
}

// turnMessageID names the message a dispatch p carries: its client_msg_id, else the once_id under which every try of a
// relay goes.
func turnMessageID(p map[string]any) string {
	if id, _ := p["client_msg_id"].(string); strings.TrimSpace(id) != "" {
		return id
	}
	id, _ := p["once_id"].(string)
	return id
}

// TrackTurnQueued records how the node answered the assistant.send p, res its answer: when the message carries
// third-party content (DetectExternalDataTurn) and the node queued it behind a running turn, or the send is in doubt
// (inDoubt) so it may have, the message's mark is held back from the turns that start before it runs, as a session.echo
// with no line holds one (NoteExternalDataEchoPending); a mark a turn already took is taken back, and a message with
// no mark left gets one. NoteExternalDataLanded releases it into the turn that runs it.
func (e *Engine) TrackTurnQueued(machine string, p map[string]any, res json.RawMessage, inDoubt bool, now time.Time) {
	if e == nil || p == nil {
		return
	}
	var answer struct {
		Queued bool `json:"queued"`
	}
	if !inDoubt && (json.Unmarshal(res, &answer) != nil || !answer.Queued) {
		return
	}
	session, _ := p["session_id"].(string)
	text, _ := p["text"].(string)
	source, _ := p["message_source"].(*proto.MessageSource)
	reason := DetectExternalDataTurn(text, source, false)
	if strings.TrimSpace(session) == "" || reason == "" {
		return
	}
	if now.IsZero() {
		now = e.nowUTC()
	} else {
		now = now.UTC()
	}
	key := externalDataKey{machine: strings.TrimSpace(machine), session: strings.TrimSpace(session)}
	id := strings.TrimSpace(turnMessageID(p))
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.holdExternalDataMarkLocked(key, id, now) || e.holdExternalDataMarkLocked(externalDataKey{session: key.session}, id, now) {
		return
	}
	if e.extDataTurns == nil {
		e.extDataTurns = map[externalDataKey]externalDataTurnState{}
	}
	st, exists := e.extDataTurns[key]
	if !exists && len(e.extDataTurns) >= maxExternalDataMarks {
		e.pruneExternalDataTurnsLocked(now)
	}
	st.pending = append(st.pending, externalDataMark{reason: reason, clientMsgID: id, awaitingEcho: true, at: now})
	e.extDataTurns[key] = st
}

// NoteExternalDataLanded records that the message clientMsgID, a relay the node queued (TrackTurnQueued), entered
// the session transcript: its held mark becomes the mark of the turn running it and clears when that turn ends. A mark
// not held back waits for the next turn to start as before.
func (e *Engine) NoteExternalDataLanded(machine, session, clientMsgID string) {
	if e == nil {
		return
	}
	session, clientMsgID = strings.TrimSpace(session), strings.TrimSpace(clientMsgID)
	if session == "" || clientMsgID == "" {
		return
	}
	e.forSession(machine, session, func(st *externalDataTurnState) bool {
		i := st.pendingOf(clientMsgID)
		if i < 0 || !st.pending[i].awaitingEcho {
			return false
		}
		m := st.pending[i]
		m.awaitingEcho, m.armedByEcho = false, true
		st.active = &m
		st.pending = slices.Delete(st.pending, i, i+1)
		return true
	})
}

// forSession runs f, under e.mu, on the marks of session on machine and on the machine-less key (on every key of
// session when machine is ""), and stores what f changed.
func (e *Engine) forSession(machine, session string, f func(*externalDataTurnState) bool) {
	machine = strings.TrimSpace(machine)
	apply := func(k externalDataKey) {
		st, ok := e.extDataTurns[k]
		if !ok || !f(&st) {
			return
		}
		if st.empty() {
			delete(e.extDataTurns, k)
		} else {
			e.extDataTurns[k] = st
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if machine == "" {
		for k := range e.extDataTurns {
			if k.session == session {
				apply(k)
			}
		}
		return
	}
	apply(externalDataKey{machine: machine, session: session})
	apply(externalDataKey{machine: "", session: session})
}

// MarkExternalDataTurn taints session on machine as currently processing untrusted external content
// until a verified owner turn starts, TurnEnded fires, or ExternalDataTurnTTL elapses.
// Pre-delivery untrusted quoted-content dispatch marks wait with the pending marks until their turn starts
// so neither a running turn's TurnEnded nor an in-turn tool mark can erase them.
func (e *Engine) MarkExternalDataTurn(machine, session, reason string, now time.Time) {
	isPending := strings.TrimSpace(reason) == reasonUntrustedQuote
	e.markExternalDataTurn(machine, session, "", reason, isPending, now)
}

// MarkExternalDataTurnForMessage taints session on machine and associates the mark with clientMsgID
// (when non-empty) so a concurrent or delayed session.user_spoke event for the same indirect message
// does not clear the external-data mark. Marks associated with a clientMsgID (such as Siri, share
// sheet, or voice via handovers) or untrusted quoted content wait with the pending marks so an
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
		// A mark for a message already pending refreshes it in place, keeping its hold and its place in line; an id-less
		// mark joins the newest pending message, the one being dispatched (TrackTurnSource after NoteSendTurn). Any other
		// message's mark waits in line behind the earlier ones, so it never takes their turn nor they its.
		i := st.pendingOf(clientMsgID)
		if n := len(st.pending); clientMsgID == "" && n > 0 && now.Sub(st.pending[n-1].at) <= ExternalDataTurnTTL {
			i = n - 1
		}
		m := externalDataMark{reason: reason, clientMsgID: clientMsgID, at: now}
		if i >= 0 {
			m.clientMsgID, m.awaitingEcho = st.pending[i].clientMsgID, st.pending[i].awaitingEcho
			st.pending[i] = m
		} else {
			st.pending = append(st.pending, m)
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
	e.mu.Lock()
	defer e.mu.Unlock()
	if machine == "" {
		for k := range e.extDataTurns {
			if k.session == session {
				e.holdExternalDataMarkLocked(k, clientMsgID, now)
			}
		}
		return
	}
	e.holdExternalDataMarkLocked(externalDataKey{machine: machine, session: session}, clientMsgID, now)
	e.holdExternalDataMarkLocked(externalDataKey{machine: "", session: session}, clientMsgID, now)
}

// holdExternalDataMarkLocked holds the mark of the message clientMsgID on k back from the turns that start before the
// message runs: its pending mark, or the mark a turn took (active) or cleared (lastUnconfirmedClear) before the
// message was confirmed, which goes back in line ahead of the later messages' marks. False: k has no mark of it.
func (e *Engine) holdExternalDataMarkLocked(k externalDataKey, clientMsgID string, now time.Time) bool {
	st, ok := e.extDataTurns[k]
	if !ok || clientMsgID == "" {
		return false
	}
	if i := st.pendingOf(clientMsgID); i >= 0 {
		st.pending[i].awaitingEcho = true
	} else if st.active != nil && st.active.clientMsgID == clientMsgID && !st.active.armedByEcho {
		m := *st.active
		m.awaitingEcho = true
		st.pending = slices.Insert(st.pending, 0, m)
		st.active = nil
	} else if st.lastUnconfirmedClear != nil && st.lastUnconfirmedClear.clientMsgID == clientMsgID && now.Sub(st.lastUnconfirmedClear.at) <= ExternalDataTurnTTL {
		m := *st.lastUnconfirmedClear
		m.awaitingEcho = true
		st.pending = slices.Insert(st.pending, 0, m)
		st.lastUnconfirmedClear = nil
	} else {
		return false
	}
	e.extDataTurns[k] = st
	return true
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
	e.forSession(machine, session, func(st *externalDataTurnState) bool {
		changed := false
		if i := st.pendingOf(clientMsgID); i >= 0 {
			m := st.pending[i]
			m.awaitingEcho = false
			m.armedByEcho = true
			st.active = &m
			st.pending = slices.Delete(st.pending, i, i+1)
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
		return changed
	})
}

// NoteExternalDataTurnStarted records that a turn has started on (machine, session) so the oldest pre-delivery
// pending mark not held back (an accepted-but-unseen session.echo, or a queued relay, TrackTurnQueued) promotes into
// the active turn and clears when that turn ends; the later messages' marks wait for turns of their own.
func (e *Engine) NoteExternalDataTurnStarted(machine, session string) {
	if e == nil {
		return
	}
	session = strings.TrimSpace(session)
	if session == "" {
		return
	}
	e.forSession(machine, session, func(st *externalDataTurnState) bool {
		i := slices.IndexFunc(st.pending, func(m externalDataMark) bool { return !m.awaitingEcho })
		if i < 0 {
			return false
		}
		m := st.pending[i]
		st.active = &m
		st.pending = slices.Delete(st.pending, i, i+1)
		return true
	})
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
		st.pending = slices.DeleteFunc(st.pending, func(m externalDataMark) bool { return !(clientMsgID != "" && m.clientMsgID == clientMsgID) })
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
	if n := len(st.pending); n > 0 {
		st.pending = slices.DeleteFunc(st.pending, func(m externalDataMark) bool { return now.Sub(m.at) > ExternalDataTurnTTL })
		changed = changed || len(st.pending) != n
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
	return st.active != nil || len(st.pending) > 0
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
