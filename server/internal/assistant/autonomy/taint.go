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

// A message that carries third-party content gets a mark, and the mark taints the turn that runs the message. While
// the message waits for that turn, its mark is pending, in line behind the earlier messages' marks; when a turn takes
// it, it is the active mark until that turn ends. HasExternalDataTurn counts both, so a turn that starts before its
// start was seen is tainted too (fail closed). Each event moves a message's mark as follows.
//
//   - Sent (TrackTurnSource, NoteSendTurn): a pending mark, behind the others. The same message noted again refreshes
//     its mark where it stands; an id-less message always gets a mark of its own.
//   - Answered queued (TrackSendAnswer): the node, or the manager's own queue, keeps the message until the running
//     turn ends. Its mark is held (holdBehind when a turn was seen running, holdUnseen when none was), taken back from
//     a turn that took it meanwhile. In doubt or refused: no change, so a message that never lands holds nothing.
//     Answered at once: a hold from an earlier try ends.
//   - Turn started (NoteExternalDataTurnStarted): the oldest pending mark not held takes the turn.
//   - Turn ended (ClearExternalDataTurnOnTurnEnded): the active mark ends; one not confirmed in the transcript is kept
//     aside as lastUnconfirmedClear (it does not taint) in case its message turns out not to have run. Held marks are
//     released (holdReleased): the turn they waited behind is over, so the next turn is theirs.
//   - Landed (NoteExternalDataLanded, a relay found in the transcript; NoteExternalDataEchoSeen, a session.echo line):
//     the mark is confirmed and leaves with the end of the turn it is in. A held mark that was not seen behind a turn
//     takes the running turn; one whose turn has already ended (released, or restored, with no turn running) or that a
//     turn's end set aside is dropped. A queued message's line can show before its turn, so landing alone never
//     starts a turn.
//   - Owner spoke (ClearExternalDataTurnForHumanSend, ClearExternalDataTurnForUserSpoke): the other marks end, but
//     not a relay's: the owner's words do not run a message queued before them.
//   - Restart (RestoreRelayMark): the relay queue is the record. A relay row the node queued, or that went out in
//     doubt, gets its mark back as restored when the queue loads, unless this process marked that relay already.
//   - Relay retired (RelayRetired): a relay that leaves the queue without landing loses its mark.
//   - TTL: any mark older than ExternalDataTurnTTL goes.

// relayHold is where a pending mark stands while its message waits behind another turn.
type relayHold uint8

const (
	// holdNone: the next turn to start takes the mark.
	holdNone relayHold = iota
	// holdBehind: queued while a turn was seen running; that turn's end releases it.
	holdBehind
	// holdUnseen: queued while no turn was seen running, so the turn it waits behind was not seen to start. A turn's
	// end releases it, and its landing while a turn runs gives it that turn.
	holdUnseen
	// holdReleased: was held; the turn it waited behind ended, so the next turn to start is its own.
	holdReleased
)

// externalDataMark is one message's or turn's mark. clientMsgID names the message: its client_msg_id, or the once_id
// of a relay (internal/assistant relay_once.go; relay), which has none. awaitingEcho holds a pending mark back until
// session.echo shows its line (an accepted session.echo with no line); hold holds it back while the message waits
// behind a running turn. confirmed: the message is in the transcript, so the end of the turn it is in ends it for good.
// restored: rebuilt from the relay queue when it loaded (RestoreRelayMark).
type externalDataMark struct {
	reason       string
	clientMsgID  string
	relay        bool
	restored     bool
	awaitingEcho bool
	hold         relayHold
	confirmed    bool
	at           time.Time
}

// message says the mark is a message's (it waited with the pending marks), not one a tool set in the running turn.
func (m externalDataMark) message() bool {
	return m.clientMsgID != "" || m.reason == reasonUntrustedQuote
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
			msgID, relay := turnMessageID(p)
			e.markExternalDataTurn(machine, id, msgID, reason, true, relay, now)
			return
		}
		e.MarkExternalDataTurn(machine, id, reason, now)
	}
}

// turnMessageID names the message a dispatch p carries: its client_msg_id, else the once_id under which every try of a
// relay goes (relay).
func turnMessageID(p map[string]any) (id string, relay bool) {
	if id, _ := p["client_msg_id"].(string); strings.TrimSpace(id) != "" {
		return strings.TrimSpace(id), false
	}
	id, _ = p["once_id"].(string)
	id = strings.TrimSpace(id)
	return id, id != ""
}

// TrackSendAnswer records how the node answered the assistant.send p (answered: it did, with res). Queued: the
// message runs after the running turn, so when it carries third-party content its mark is held until that turn ends;
// a mark the running turn took meanwhile, or whose end set it aside, is taken back, and a message with no mark gets
// one. Answered at once (not a duplicate): a hold from an earlier try ends. Not answered (in doubt, refused): nothing
// changes, so a send that never lands holds no conversation.
func (e *Engine) TrackSendAnswer(machine string, p map[string]any, res json.RawMessage, answered bool, now time.Time) {
	if e == nil || p == nil || !answered {
		return
	}
	var answer struct {
		Queued    bool `json:"queued"`
		Duplicate bool `json:"duplicate"`
	}
	session, _ := p["session_id"].(string)
	session = strings.TrimSpace(session)
	if json.Unmarshal(res, &answer) != nil || session == "" {
		return
	}
	id, relay := turnMessageID(p)
	if !answer.Queued {
		if !answer.Duplicate && id != "" {
			e.forSession(machine, session, func(st *externalDataTurnState) bool {
				i := st.pendingOf(id)
				if i < 0 || st.pending[i].hold == holdNone && !st.pending[i].restored {
					return false
				}
				st.pending[i].hold, st.pending[i].restored = holdNone, false
				return true
			})
		}
		return
	}
	text, _ := p["text"].(string)
	source, _ := p["message_source"].(*proto.MessageSource)
	reason := DetectExternalDataTurn(text, source, false)
	if reason == "" {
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
	hold := holdUnseen
	if _, running := e.extDataRunning[session]; running {
		hold = holdBehind
	}
	if e.queueMarkLocked(key, id, hold, now) || e.queueMarkLocked(externalDataKey{session: session}, id, hold, now) {
		return
	}
	st := e.turnStateLocked(key, now)
	st.pending = append(st.pending, externalDataMark{reason: reason, clientMsgID: id, relay: relay, hold: hold, at: now})
	e.extDataTurns[key] = st
	if relay {
		e.noteRelayLocked(id, now)
	}
}

// queueMarkLocked holds the mark of the queued message id on k: its pending mark (an id-less message's is the newest
// id-less one not held, its dispatch's), or the mark the running turn took or whose end set it aside, which goes back
// in line ahead of the later messages' marks. False: k has no mark of it.
func (e *Engine) queueMarkLocked(k externalDataKey, id string, hold relayHold, now time.Time) bool {
	st, ok := e.extDataTurns[k]
	if !ok {
		return false
	}
	if i := st.pendingOf(id); i >= 0 {
		st.pending[i].hold, st.pending[i].restored = hold, false
	} else if id == "" {
		j := len(st.pending) - 1
		for j >= 0 && (st.pending[j].clientMsgID != "" || st.pending[j].hold != holdNone || st.pending[j].awaitingEcho) {
			j--
		}
		if j < 0 {
			return false
		}
		st.pending[j].hold = hold
	} else if st.active != nil && st.active.clientMsgID == id && !st.active.confirmed {
		m := *st.active
		m.hold = hold
		st.pending = slices.Insert(st.pending, 0, m)
		st.active = nil
	} else if c := st.lastUnconfirmedClear; c != nil && c.clientMsgID == id && now.Sub(c.at) <= ExternalDataTurnTTL {
		m := *c
		m.hold = hold
		st.pending = slices.Insert(st.pending, 0, m)
		st.lastUnconfirmedClear = nil
	} else {
		return false
	}
	e.extDataTurns[k] = st
	return true
}

// NoteExternalDataLanded records that the message clientMsgID, a relay, is in the session transcript (its line can
// show while it still waits in a queue). Its mark is confirmed, so the end of the turn it is in ends it. A held mark not
// seen behind a turn takes the running turn; a mark whose turn has already ended (released or restored, with no turn
// running, or set aside by a turn's end) is dropped rather than given to the next turn.
func (e *Engine) NoteExternalDataLanded(machine, session, clientMsgID string) {
	if e == nil {
		return
	}
	session, clientMsgID = strings.TrimSpace(session), strings.TrimSpace(clientMsgID)
	if session == "" || clientMsgID == "" {
		return
	}
	e.forSession(machine, session, func(st *externalDataTurnState) bool {
		_, running := e.extDataRunning[session]
		changed := false
		if st.active != nil && st.active.clientMsgID == clientMsgID && !st.active.confirmed {
			m := *st.active
			m.confirmed = true
			st.active = &m
			changed = true
		}
		if c := st.lastUnconfirmedClear; c != nil && c.clientMsgID == clientMsgID {
			st.lastUnconfirmedClear = nil
			changed = true
		}
		i := st.pendingOf(clientMsgID)
		if i < 0 {
			return changed
		}
		m := st.pending[i]
		switch {
		case running && (m.hold == holdUnseen || m.restored):
			st.pending = slices.Delete(st.pending, i, i+1)
			m.hold, m.restored, m.confirmed = holdNone, false, true
			st.takeTurn(m)
		case !running && (m.hold == holdReleased || m.restored):
			st.pending = slices.Delete(st.pending, i, i+1)
		default:
			st.pending[i].confirmed = true
		}
		return true
	})
}

// takeTurn makes m the running turn's mark. A message's mark the turn took first, not yet confirmed, goes back to the
// head of the line: m's message was ahead of it.
func (st *externalDataTurnState) takeTurn(m externalDataMark) {
	if a := st.active; a != nil && a.message() && !a.confirmed {
		st.pending = slices.Insert(st.pending, 0, *a)
	}
	st.active = &m
}

// RestoreRelayMark rebuilds, when the relay queue loads, the mark of relay id to session from its queued row: queued,
// the node keeps it behind a turn (held as holdUnseen); tried, a try went out in doubt (pending). A relay this process
// already marked keeps the marks it has, and a row with no third-party content (DetectExternalDataTurn) has none.
func (e *Engine) RestoreRelayMark(session, id, text string, source *proto.MessageSource, queued, tried bool) {
	session, id = strings.TrimSpace(session), strings.TrimSpace(id)
	if e == nil || session == "" || id == "" || !queued && !tried {
		return
	}
	reason := DetectExternalDataTurn(text, source, false)
	if reason == "" {
		return
	}
	now := e.nowUTC()
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, known := e.extDataRelays[id]; known {
		return
	}
	e.noteRelayLocked(id, now)
	key := externalDataKey{session: session}
	st := e.turnStateLocked(key, now)
	m := externalDataMark{reason: reason, clientMsgID: id, relay: true, restored: true, at: now}
	if queued {
		m.hold = holdUnseen
	}
	st.pending = append(st.pending, m)
	e.extDataTurns[key] = st
}

// RelayRetired records that relay id left session's queue: one not confirmed in the transcript loses its pending mark
// (it is not going to run), and a mark a turn's end set aside is forgotten.
func (e *Engine) RelayRetired(session, id string) {
	session, id = strings.TrimSpace(session), strings.TrimSpace(id)
	if e == nil || session == "" || id == "" {
		return
	}
	e.forSession("", session, func(st *externalDataTurnState) bool {
		changed := false
		if i := st.pendingOf(id); i >= 0 && !st.pending[i].confirmed {
			st.pending = slices.Delete(st.pending, i, i+1)
			changed = true
		}
		if c := st.lastUnconfirmedClear; c != nil && c.clientMsgID == id {
			st.lastUnconfirmedClear = nil
			changed = true
		}
		return changed
	})
	e.mu.Lock()
	delete(e.extDataRelays, id)
	e.mu.Unlock()
}

// turnStateLocked is key's marks, making room among the conversations first when key has none.
func (e *Engine) turnStateLocked(key externalDataKey, now time.Time) externalDataTurnState {
	if e.extDataTurns == nil {
		e.extDataTurns = map[externalDataKey]externalDataTurnState{}
	}
	st, exists := e.extDataTurns[key]
	if !exists && len(e.extDataTurns) >= maxExternalDataMarks {
		e.pruneExternalDataTurnsLocked(now)
	}
	return st
}

// noteRelayLocked remembers that this process marked relay id, so a reload of the relay queue does not mark it again.
func (e *Engine) noteRelayLocked(id string, now time.Time) {
	if e.extDataRelays == nil {
		e.extDataRelays = map[string]time.Time{}
	}
	if _, ok := e.extDataRelays[id]; !ok && len(e.extDataRelays) >= maxExternalDataMarks {
		pruneOldest(e.extDataRelays, now)
	}
	e.extDataRelays[id] = now
}

// pruneOldest drops the entries of m older than ExternalDataTurnTTL and, while m is still full, its oldest.
func pruneOldest(m map[string]time.Time, now time.Time) {
	for k, at := range m {
		if now.Sub(at) > ExternalDataTurnTTL {
			delete(m, k)
		}
	}
	for len(m) >= maxExternalDataMarks {
		oldest, first := "", true
		for k, at := range m {
			if first || at.Before(m[oldest]) || at.Equal(m[oldest]) && k < oldest {
				oldest, first = k, false
			}
		}
		delete(m, oldest)
	}
}

// forSession runs f, under e.mu, on the marks of session on machine and on the machine-less key (on every key of
// session when machine is ""), and stores what f changed.
func (e *Engine) forSession(machine, session string, f func(*externalDataTurnState) bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.forSessionLocked(machine, session, f)
}

// forSessionLocked is forSession with e.mu held.
func (e *Engine) forSessionLocked(machine, session string, f func(*externalDataTurnState) bool) {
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
	e.markExternalDataTurn(machine, session, "", reason, isPending, false, now)
}

// MarkExternalDataTurnForMessage taints session on machine and associates the mark with clientMsgID
// (when non-empty) so a concurrent or delayed session.user_spoke event for the same indirect message
// does not clear the external-data mark. Marks associated with a clientMsgID (such as Siri, share
// sheet, or voice via handovers) or untrusted quoted content wait with the pending marks so an
// in-flight previous turn's tool mark or TurnEnded cannot overwrite or clear them before their own
// turn starts and ends.
func (e *Engine) MarkExternalDataTurnForMessage(machine, session, clientMsgID, reason string, now time.Time) {
	isPending := strings.TrimSpace(clientMsgID) != "" || strings.TrimSpace(reason) == reasonUntrustedQuote
	e.markExternalDataTurn(machine, session, clientMsgID, reason, isPending, false, now)
}

// markExternalDataTurn marks session; relay: clientMsgID is a relay's once_id.
func (e *Engine) markExternalDataTurn(machine, session, clientMsgID, reason string, isPending, relay bool, now time.Time) {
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
	st := e.turnStateLocked(key, now)
	if isPending {
		// The same message noted again (a relay's retry, TrackTurnSource after NoteSendTurn) refreshes its mark where it
		// stands, holds and all. Every other message's mark, an id-less one's included, waits in line behind the earlier
		// ones, so it never takes their turn nor they its.
		if i := st.pendingOf(clientMsgID); i >= 0 {
			st.pending[i].reason, st.pending[i].at = reason, now
			st.pending[i].relay = st.pending[i].relay || relay
		} else {
			st.pending = append(st.pending, externalDataMark{reason: reason, clientMsgID: clientMsgID, relay: relay, at: now})
		}
		if relay {
			e.noteRelayLocked(clientMsgID, now)
		}
	} else {
		// Merge into the active slot without clobbering any queued pending mark.
		activeClientMsgID := clientMsgID
		confirmed := false
		if activeClientMsgID == "" && st.active != nil && st.active.clientMsgID != "" && now.Sub(st.active.at) <= ExternalDataTurnTTL {
			activeClientMsgID = st.active.clientMsgID
			confirmed = st.active.confirmed
		}
		st.active = &externalDataMark{
			reason:      reason,
			clientMsgID: activeClientMsgID,
			relay:       st.active != nil && activeClientMsgID != "" && st.active.relay,
			confirmed:   confirmed,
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
	} else if st.active != nil && st.active.clientMsgID == clientMsgID && !st.active.confirmed {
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
			m.awaitingEcho, m.hold, m.confirmed = false, holdNone, true
			st.pending = slices.Delete(st.pending, i, i+1)
			st.takeTurn(m)
			changed = true
		} else if st.active != nil && st.active.clientMsgID == clientMsgID && !st.active.confirmed {
			m := *st.active
			m.confirmed = true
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

// NoteExternalDataTurnStarted records that a turn has started on (machine, session): the oldest pending mark not held
// back (an accepted session.echo with no line yet, or a message queued behind another turn, TrackSendAnswer) becomes
// the turn's and ends with it; the later messages' marks wait for turns of their own.
func (e *Engine) NoteExternalDataTurnStarted(machine, session string) {
	if e == nil {
		return
	}
	session = strings.TrimSpace(session)
	if session == "" {
		return
	}
	now := e.nowUTC()
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.extDataRunning == nil {
		e.extDataRunning = map[string]time.Time{}
	}
	if _, ok := e.extDataRunning[session]; !ok && len(e.extDataRunning) >= maxExternalDataMarks {
		pruneOldest(e.extDataRunning, now)
	}
	e.extDataRunning[session] = now
	e.forSessionLocked(machine, session, func(st *externalDataTurnState) bool {
		i := slices.IndexFunc(st.pending, func(m externalDataMark) bool {
			return !m.awaitingEcho && (m.hold == holdNone || m.hold == holdReleased)
		})
		if i < 0 {
			return false
		}
		m := st.pending[i]
		m.hold = holdNone
		st.active = &m
		st.pending = slices.Delete(st.pending, i, i+1)
		return true
	})
}

// ClearExternalDataTurnOnTurnEnded records that the running turn on (machine, session) ended: its mark ends (one not
// confirmed in the transcript is set aside as lastUnconfirmedClear), and the marks held behind it are released for the
// turns that come next. The other pending marks stay, so a previous turn's end cannot erase an upcoming turn's mark.
func (e *Engine) ClearExternalDataTurnOnTurnEnded(machine, session string) {
	if e == nil {
		return
	}
	session = strings.TrimSpace(session)
	if session == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.extDataRunning, session)
	e.forSessionLocked(machine, session, func(st *externalDataTurnState) bool {
		changed := false
		if st.active != nil {
			if st.active.clientMsgID != "" && !st.active.confirmed {
				m := *st.active
				st.lastUnconfirmedClear = &m
			}
			st.active = nil
			changed = true
		}
		for i := range st.pending {
			if h := st.pending[i].hold; h == holdBehind || h == holdUnseen {
				st.pending[i].hold = holdReleased
				changed = true
			}
		}
		return changed
	})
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

// ownerSpokeLocked ends session's marks when its owner spoke, except a relay's (the owner's words do not run a relay
// queued before them, which still runs in a turn of its own) and the marks of the message keep (non-empty) names.
func (e *Engine) ownerSpokeLocked(machine, session, keep string) {
	kept := func(m *externalDataMark) bool { return m.relay || keep != "" && m.clientMsgID == keep }
	e.forSessionLocked(machine, session, func(st *externalDataTurnState) bool {
		if st.active != nil && !kept(st.active) {
			st.active = nil
		}
		st.pending = slices.DeleteFunc(st.pending, func(m externalDataMark) bool { return !kept(&m) })
		if st.lastUnconfirmedClear != nil && !kept(st.lastUnconfirmedClear) {
			st.lastUnconfirmedClear = nil
		}
		return true
	})
}

// ClearExternalDataTurnForHumanSend ends session's marks, but not a relay's (ownerSpokeLocked), when a verified owner
// message is accepted by SendParams, and records clientMsgID (or a text digest when no client_msg_id was provided) so
// a delayed session.user_spoke for that same message cannot clear an in-turn tool mark set later in the turn.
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
	e.ownerSpokeLocked(machine, session, "")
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

// ClearExternalDataTurnForUserSpoke ends session's marks, but not a relay's nor the spoken message clientMsgID's own
// (ownerSpokeLocked), unless ctx marks an indirect/non-person event or the message (by clientMsgID or id-less text
// digest) was already handled by SendParams.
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
	e.ownerSpokeLocked(machine, session, clientMsgID)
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
