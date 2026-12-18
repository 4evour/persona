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
// prompts.RenderUntrustedQuotedContent; a turn carrying it is tainted as reasonUntrustedQuote.
const (
	untrustedQuoteTag    = "<untrusted_quoted_content>"
	reasonUntrustedQuote = "untrusted_quote"
	reasonMeetingTurn    = "meeting_turn"
	reasonShareVia       = "external_share_via"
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

// A message that brings third-party text into a conversation gets a mark, and while a conversation holds a mark its
// outward writes ask the owner first. Each conversation keeps its messages' marks in one line, oldest first, whatever
// machine they were sent on, and the whole line taints it: a turn that runs a message is tainted however late its
// start is seen (fail closed). A turn start takes the mark at the head of the line, and the end of that turn ends it.
// Nothing else gives a message's mark to a turn: not its line found in the transcript, a session.echo, the owner's
// words or a relay leaving the queue, since none of them says which turn runs the message. Each event does this:
//
//   - Sent (TrackTurnSource, NoteSendTurn, MarkExternalDataTurnForMessage): the message's mark joins the end of the
//     line under its id (its client_msg_id, or a relay's once_id); the same id sent again keeps its place, and a
//     quote with no id always gets a mark of its own. Sent while no turn is seen running and with no mark ahead of
//     it, the mark waits out one turn start: a turn whose start was not seen yet may be running ahead of the message.
//     A new conversation's first message (NoteFirstTurn) has no turn ahead of it and waits out none. A meeting's
//     batch, and a shared message with no id (nothing names it), taint the running turn instead, as tools do.
//   - Answered (TrackSendAnswer): queued, the message waits behind a running turn, so its mark (taken back from a turn
//     that took it meanwhile, or made again if that turn already ended) waits out one start when no turn is seen
//     running and no mark is ahead of it. Taken at once, a wait ends: no turn runs ahead of it. Refused before the
//     node took it, the mark goes, unless an earlier try may have delivered the message. In doubt: no change.
//   - Turn started (NoteExternalDataTurnListed): marks older than ExternalDataTurnTTL leave the head of the line; the
//     head mark then waits out this start or becomes the turn's mark. A turn seen running that may have begun
//     earlier (the session's first list, its node back from offline) takes no mark, and a start seen while a turn is
//     already marked running (the same turn listed again, or one whose end was not seen) moves none.
//   - Turn ended (ClearExternalDataTurnOnTurnEnded, an interrupted turn too): the turn's marks end.
//   - Owner spoke (ClearExternalDataTurnForHumanSend, ClearExternalDataTurnForUserSpoke): the marks tools set in the
//     running turn end, and so do those of messages the owner's own devices shared (via: the share sheet, Siri), as
//     before; the spoken message's own mark and every other message's stay, the line's and the running turn's alike.
//   - Restart (RestoreRelayMark): a relay row the node queued, or that went out in doubt, gets its mark back at the
//     end of the line when the queue loads, dated by its last try. A turn then running ahead of it shows in the
//     session's first list, which takes no mark, so it waits out none.
//   - Any mark older than ExternalDataTurnTTL ends.
//
// What failing closed costs: the turn running when a message is sent is tainted (input queued during a turn can join
// it), and at most one turn after the message's own when its mark could not be taken by that turn's start: it waited
// out a start with no turn in fact ahead of it; that turn's start was not shown (queued turns that run back to back
// while the session stays working), or showed as a turn that may have begun before; or the message ran before a
// restart that found its row still queued. A message that never runs (its send lost in doubt) taints the next two
// turns at most.
type externalDataMark struct {
	reason string
	// id names the message: its client_msg_id, or the once_id of a relay (internal/assistant relay_once.go).
	id string
	// machine is where the message was sent; "" (a mark restored from the relay queue): any.
	machine string
	// message: a message's mark (it waited in the line); false: one a tool set in the running turn.
	message bool
	// wait is how many turn starts the mark lets pass before one takes it (0 or 1).
	wait int
	// tried: a send of the message was answered or went out in doubt, so a later try's refusal leaves the mark.
	tried bool
	at    time.Time
}

func (m externalDataMark) on(machine string) bool {
	return machine == "" || m.machine == "" || m.machine == machine
}

func (m externalDataMark) expired(now time.Time) bool { return now.Sub(m.at) > ExternalDataTurnTTL }

// markWait is the wait of a mark about to stand at index i of a line while running says whether a turn is seen
// running: one start, when no running turn and no earlier mark can account for the turn its message may wait behind.
func markWait(i int, running bool) int {
	if i == 0 && !running {
		return 1
	}
	return 0
}

// lineIndex is the index in line of the mark of message id sent on machine, or -1. An id-less message's is the newest
// id-less mark (its dispatch's).
func lineIndex(line []externalDataMark, machine, id string) int {
	for i := len(line) - 1; i >= 0; i-- {
		if line[i].id == id && line[i].on(machine) {
			return i
		}
	}
	return -1
}

// TrackTurnSource inspects a dispatched turn payload and records its external-data mark: a meeting's batch taints the
// turn it is sent into, any other third-party message gets a message mark under its client_msg_id or once_id.
func (e *Engine) TrackTurnSource(machine string, p map[string]any, source *proto.MessageSource, isMeeting bool, now time.Time) {
	if e == nil || p == nil {
		return
	}
	id, _ := p["session_id"].(string)
	if id == "" {
		return
	}
	text, _ := p["text"].(string)
	switch reason := DetectExternalDataTurn(text, source, isMeeting); reason {
	case "":
	case reasonMeetingTurn:
		e.MarkExternalDataTurn(machine, id, reason, now)
	default:
		e.markMessage(machine, id, turnMessageID(p), reason, false, now)
	}
}

// turnMessageID names the message a dispatch p carries: its client_msg_id, else the once_id every try of a relay goes
// under.
func turnMessageID(p map[string]any) string {
	if id, _ := p["client_msg_id"].(string); strings.TrimSpace(id) != "" {
		return strings.TrimSpace(id)
	}
	id, _ := p["once_id"].(string)
	return strings.TrimSpace(id)
}

// TrackSendAnswer records how the node answered the assistant.send p: answered (with res), refused (not taken), or
// neither (in doubt). See the state machine above.
func (e *Engine) TrackSendAnswer(machine string, p map[string]any, res json.RawMessage, answered, refused bool, now time.Time) {
	if e == nil || p == nil {
		return
	}
	session, _ := p["session_id"].(string)
	session, machine = strings.TrimSpace(session), strings.TrimSpace(machine)
	text, _ := p["text"].(string)
	source, _ := p["message_source"].(*proto.MessageSource)
	reason := DetectExternalDataTurn(text, source, false)
	if session == "" || reason == "" {
		return
	}
	var answer struct {
		Queued    bool `json:"queued"`
		Duplicate bool `json:"duplicate"`
	}
	if answered && json.Unmarshal(res, &answer) != nil {
		return
	}
	id := turnMessageID(p)
	now = e.at(now)
	e.mu.Lock()
	defer e.mu.Unlock()
	line := e.extDataLines[session]
	i := lineIndex(line, machine, id)
	_, running := e.extDataRunning[session]
	switch {
	case !answered && refused: // a mark only this try could have delivered goes
		if i >= 0 && !line[i].tried {
			line = slices.Delete(line, i, i+1)
		} else if k, m, ok := e.turnMarkLocked(machine, session, id); i < 0 && ok && !m.tried {
			delete(e.extDataTurns, k)
		}
	case !answered || !answer.Queued: // in doubt, or taken (at once: no turn runs ahead of it)
		if i >= 0 {
			line[i].tried = true
			if answered && !answer.Duplicate {
				line[i].wait = 0
			}
		} else if k, m, ok := e.turnMarkLocked(machine, session, id); ok {
			m.tried = true
			e.extDataTurns[k] = m
		}
	case i >= 0:
		line[i].tried, line[i].wait = true, markWait(i, running)
	default:
		m := externalDataMark{reason: reason, id: id, machine: machine, message: true, at: now}
		if k, taken, ok := e.turnMarkLocked(machine, session, id); ok {
			m = taken
			delete(e.extDataTurns, k)
		}
		m.tried, m.wait = true, markWait(0, running)
		line = slices.Insert(line, 0, m)
	}
	e.setLineLocked(session, line, now)
}

// turnMarkLocked finds the message mark of id (its client_msg_id or once_id, non-empty) that a turn running on
// machine in session took.
func (e *Engine) turnMarkLocked(machine, session, id string) (externalDataKey, externalDataMark, bool) {
	if id == "" {
		return externalDataKey{}, externalDataMark{}, false
	}
	for k, m := range e.extDataTurns {
		if k.session == session && m.message && m.id == id && m.on(machine) {
			return k, m, true
		}
	}
	return externalDataKey{}, externalDataMark{}, false
}

// RestoreRelayMark rebuilds, when the relay queue loads, the mark of relay id to session from its row: queued (the
// node kept it behind a turn) or tried (when its tries went out; any non-zero one means it may have been delivered).
// A row with no third-party content (DetectExternalDataTurn) has none, and a relay already marked keeps its mark. It
// waits out no start: a turn running ahead of it then is one the session's first list shows, which takes no mark.
func (e *Engine) RestoreRelayMark(session, id, text string, source *proto.MessageSource, queued bool, tried ...time.Time) {
	session, id = strings.TrimSpace(session), strings.TrimSpace(id)
	if e == nil || session == "" || id == "" {
		return
	}
	var at time.Time
	for _, t := range tried {
		if t.After(at) {
			at = t
		}
	}
	reason := DetectExternalDataTurn(text, source, false)
	if reason == "" || at.IsZero() && !queued {
		return
	}
	now := e.nowUTC()
	if at.IsZero() {
		at = now
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	line := e.extDataLines[session]
	if lineIndex(line, "", id) >= 0 {
		return
	}
	if _, _, ok := e.turnMarkLocked("", session, id); ok {
		return
	}
	line = append(line, externalDataMark{reason: reason, id: id, message: true, tried: true, at: at.UTC()})
	e.setLineLocked(session, line, now)
}

// setLineLocked stores session's line, making room among the conversations first when session has none.
func (e *Engine) setLineLocked(session string, line []externalDataMark, now time.Time) {
	if len(line) == 0 {
		delete(e.extDataLines, session)
		return
	}
	if e.extDataLines == nil {
		e.extDataLines = map[string][]externalDataMark{}
	}
	if _, exists := e.extDataLines[session]; !exists && len(e.extDataLines) >= maxExternalDataMarks {
		e.pruneExternalDataLinesLocked(now)
	}
	e.extDataLines[session] = line
}

// at is now in UTC, or the engine's clock when now is zero.
func (e *Engine) at(now time.Time) time.Time {
	if now.IsZero() {
		return e.nowUTC()
	}
	return now.UTC()
}

// MarkExternalDataTurn taints session on machine: untrusted quoted content as a message's mark (see the state
// machine above), any other reason as the running turn's, until that turn ends, the owner speaks, or
// ExternalDataTurnTTL elapses.
func (e *Engine) MarkExternalDataTurn(machine, session, reason string, now time.Time) {
	if strings.TrimSpace(reason) == reasonUntrustedQuote {
		e.markMessage(machine, session, "", reason, false, now)
		return
	}
	e.markTurn(machine, session, reason, now)
}

// MarkExternalDataTurnForMessage taints session on machine with the mark of message clientMsgID (when non-empty, or
// for untrusted quoted content): it waits in the conversation's line for the turn that runs the message, so neither a
// previous turn's end nor the owner's words end it first. With no id and another reason it is the running turn's.
func (e *Engine) MarkExternalDataTurnForMessage(machine, session, clientMsgID, reason string, now time.Time) {
	if strings.TrimSpace(clientMsgID) == "" && strings.TrimSpace(reason) != reasonUntrustedQuote {
		e.markTurn(machine, session, reason, now)
		return
	}
	e.markMessage(machine, session, clientMsgID, reason, false, now)
}

// markTurn taints the turn running on (machine, session) as reason.
func (e *Engine) markTurn(machine, session, reason string, now time.Time) {
	session = strings.TrimSpace(session)
	if e == nil || session == "" {
		return
	}
	now = e.at(now)
	key := externalDataKey{machine: strings.TrimSpace(machine), session: session}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.extDataTurns == nil {
		e.extDataTurns = map[externalDataKey]externalDataMark{}
	}
	if _, exists := e.extDataTurns[key]; !exists && len(e.extDataTurns) >= maxExternalDataMarks {
		e.pruneExternalDataTurnsLocked(now)
	}
	m := externalDataMark{reason: strings.TrimSpace(reason), machine: key.machine, at: now}
	if prev, ok := e.extDataTurns[key]; ok && prev.message && !prev.expired(now) {
		m.id, m.message, m.tried = prev.id, true, prev.tried // the turn runs that message still
	}
	e.extDataTurns[key] = m
}

// markMessage puts message id's mark in session's line (first: a new conversation's first message, with no turn
// ahead of it).
func (e *Engine) markMessage(machine, session, id, reason string, first bool, now time.Time) {
	session = strings.TrimSpace(session)
	if e == nil || session == "" {
		return
	}
	now = e.at(now)
	machine, id, reason = strings.TrimSpace(machine), strings.TrimSpace(id), strings.TrimSpace(reason)
	e.mu.Lock()
	defer e.mu.Unlock()
	line := e.extDataLines[session]
	if id != "" {
		if i := lineIndex(line, machine, id); i >= 0 {
			line[i].reason, line[i].at = reason, now
			return
		}
		if k, m, ok := e.turnMarkLocked(machine, session, id); ok {
			m.reason, m.at = reason, now
			e.extDataTurns[k] = m
			return
		}
	}
	_, running := e.extDataRunning[session]
	m := externalDataMark{reason: reason, id: id, machine: machine, message: true, at: now}
	if !first {
		m.wait = markWait(len(line), running)
	}
	e.setLineLocked(session, append(line, m), now)
}

// NoteExternalDataEchoJSON takes a node's session.echo. It moves no mark: an accepted message may still wait behind
// the running turn, and a line found for it (Claude Code writes input typed during a turn as a queued_command line)
// does not say which turn runs it; only turn starts and ends do.
func (e *Engine) NoteExternalDataEchoJSON(string, string, json.RawMessage) {}

// NoteExternalDataTurnStarted records that a turn started on (machine, session) (NoteExternalDataTurnListed, newTurn).
func (e *Engine) NoteExternalDataTurnStarted(machine, session string) {
	e.NoteExternalDataTurnListed(machine, session, true)
}

// NoteExternalDataTurnListed records that a turn is running on (machine, session); newTurn: the session was seen
// stopped before, so the turn started now, else (its first list, its node back from offline) it may be one that ran
// already. Unless a turn is already marked running there, the head of the conversation's line waits out this start,
// or becomes the turn's mark if the turn is new.
func (e *Engine) NoteExternalDataTurnListed(machine, session string, newTurn bool) {
	session, machine = strings.TrimSpace(session), strings.TrimSpace(machine)
	if e == nil || session == "" {
		return
	}
	now := e.nowUTC()
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, running := e.extDataRunning[session]; running {
		return
	}
	if e.extDataRunning == nil {
		e.extDataRunning = map[string]time.Time{}
	}
	if len(e.extDataRunning) >= maxExternalDataMarks {
		pruneOldest(e.extDataRunning, now)
	}
	e.extDataRunning[session] = now
	line := slices.DeleteFunc(e.extDataLines[session], func(m externalDataMark) bool { return m.expired(now) })
	if i := slices.IndexFunc(line, func(m externalDataMark) bool { return m.on(machine) }); i >= 0 {
		if line[i].wait > 0 {
			line[i].wait--
		} else if newTurn {
			key := externalDataKey{machine: machine, session: session}
			if e.extDataTurns == nil {
				e.extDataTurns = map[externalDataKey]externalDataMark{}
			}
			e.extDataTurns[key] = line[i]
			line = slices.Delete(line, i, i+1)
		}
	}
	e.setLineLocked(session, line, now)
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

// ClearExternalDataTurnOnTurnEnded records that the turn running on (machine, session) ended (or was interrupted):
// its marks end. The line stays for the turns to come.
func (e *Engine) ClearExternalDataTurnOnTurnEnded(machine, session string) {
	session = strings.TrimSpace(session)
	if e == nil || session == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.extDataRunning, session)
	e.forTurnKeysLocked(machine, session, func(k externalDataKey, _ externalDataMark) { delete(e.extDataTurns, k) })
}

// forTurnKeysLocked runs f on the running-turn marks of session on machine and on the machine-less key (on every key
// of session when machine is "").
func (e *Engine) forTurnKeysLocked(machine, session string, f func(externalDataKey, externalDataMark)) {
	machine = strings.TrimSpace(machine)
	for k, m := range e.extDataTurns {
		if k.session == session && (machine == "" || k.machine == "" || k.machine == machine) {
			f(k, m)
		}
	}
}

// ClearExternalDataTurn ends session's tool and shared-message marks (the owner spoke).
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

// ownerSpokeLocked ends, when the owner spoke in session, the marks tools set in its running turn and those of the
// messages the owner's devices shared (reasonShareVia), but not the spoken message's own (keep, when non-empty). The
// other messages' marks stay: the owner's words do not run a message sent before them, nor take third-party text out
// of the turn running it.
func (e *Engine) ownerSpokeLocked(machine, session, keep string) {
	ends := func(m externalDataMark) bool {
		return (!m.message || m.reason == reasonShareVia) && (keep == "" || m.id != keep)
	}
	e.forTurnKeysLocked(machine, session, func(k externalDataKey, m externalDataMark) {
		if ends(m) {
			delete(e.extDataTurns, k)
		}
	})
	if line := e.extDataLines[session]; len(line) > 0 {
		e.setLineLocked(session, slices.DeleteFunc(line, func(m externalDataMark) bool { return m.on(machine) && ends(m) }), e.nowUTC())
	}
}

// ClearExternalDataTurnForHumanSend ends session's tool and shared-message marks (ownerSpokeLocked) when a verified owner message is
// accepted by SendParams, and records clientMsgID (or a text digest when no client_msg_id was provided) so a delayed
// session.user_spoke for that same message cannot clear a tool mark set later in the turn.
func (e *Engine) ClearExternalDataTurnForHumanSend(machine, session, clientMsgID, text string, now time.Time) {
	if e == nil {
		return
	}
	session = strings.TrimSpace(session)
	if session == "" {
		return
	}
	now = e.at(now)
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

// ClearExternalDataTurnForMessage ends session's tool and shared-message marks unless ctx marks an indirect event or clientMsgID was
// already handled by SendParams.
func (e *Engine) ClearExternalDataTurnForMessage(ctx context.Context, machine, session, clientMsgID string) {
	e.ClearExternalDataTurnForUserSpoke(ctx, machine, session, clientMsgID, "")
}

// ClearExternalDataTurnForUserSpoke ends session's tool and shared-message marks but clientMsgID's own
// (ownerSpokeLocked), unless ctx marks an
// indirect/non-person event or the message (by clientMsgID or id-less text digest) was already handled by SendParams.
func (e *Engine) ClearExternalDataTurnForUserSpoke(ctx context.Context, machine, session, clientMsgID, text string) {
	if e == nil || IsExternalDataTurnContext(ctx) {
		return
	}
	session = strings.TrimSpace(session)
	if session == "" {
		return
	}
	machine = strings.TrimSpace(machine)
	token := handledHumanToken(strings.TrimSpace(clientMsgID), text)
	consume := strings.TrimSpace(clientMsgID) == "" && token != ""
	now := e.nowUTC()
	e.mu.Lock()
	defer e.mu.Unlock()
	if token != "" && e.isHandledHumanMsgLocked(machine, session, token, consume, now) {
		return
	}
	e.ownerSpokeLocked(machine, session, strings.TrimSpace(clientMsgID))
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

// HasExternalDataTurn reports whether (machine, session) is tainted: a mark of the turn running there, or a message's
// mark waiting in the conversation's line (sent on machine, or restored for any).
func (e *Engine) HasExternalDataTurn(machine, session string, now time.Time) bool {
	if e == nil {
		return false
	}
	session = strings.TrimSpace(session)
	if session == "" {
		return false
	}
	now = e.at(now)
	machine = strings.TrimSpace(machine)
	e.mu.Lock()
	defer e.mu.Unlock()
	tainted := false
	e.forTurnKeysLocked(machine, session, func(k externalDataKey, m externalDataMark) {
		if m.expired(now) {
			delete(e.extDataTurns, k)
		} else {
			tainted = true
		}
	})
	line := e.extDataLines[session]
	if n := len(line); n > 0 {
		line = slices.DeleteFunc(line, func(m externalDataMark) bool { return m.expired(now) })
		if len(line) != n {
			e.setLineLocked(session, line, now)
		}
	}
	return tainted || slices.ContainsFunc(line, func(m externalDataMark) bool { return m.on(machine) })
}

func (e *Engine) pruneExternalDataTurnsLocked(now time.Time) {
	for k, m := range e.extDataTurns {
		if m.expired(now) {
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

// pruneExternalDataLinesLocked drops expired marks from every line and, while the lines are still full, the line
// whose newest mark is oldest.
func (e *Engine) pruneExternalDataLinesLocked(now time.Time) {
	for session, line := range e.extDataLines {
		if line = slices.DeleteFunc(line, func(m externalDataMark) bool { return m.expired(now) }); len(line) == 0 {
			delete(e.extDataLines, session)
		} else {
			e.extDataLines[session] = line
		}
	}
	for len(e.extDataLines) >= maxExternalDataMarks {
		oldest, oldestAt, first := "", time.Time{}, true
		for session, line := range e.extDataLines {
			at := line[len(line)-1].at
			if first || at.Before(oldestAt) || at.Equal(oldestAt) && session < oldest {
				oldest, oldestAt, first = session, at, false
			}
		}
		delete(e.extDataLines, oldest)
	}
}

// DetectExternalDataTurn inspects a dispatched turn's text, MessageSource, and meeting flag to detect
// untrusted external or stranger-originated content injected into a conversation or Agent session.
func DetectExternalDataTurn(text string, source *proto.MessageSource, isMeeting bool) string {
	if isMeeting {
		return reasonMeetingTurn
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
// (DetectExternalDataSend): MarkExternalDataTurnForMessage under clientMsgID, so the message's own late
// session.user_spoke keeps it.
func (e *Engine) NoteSendTurn(machine, session, clientMsgID, text string, viaMarked bool, now time.Time) {
	if reason := DetectExternalDataSend(text, viaMarked); reason != "" {
		e.MarkExternalDataTurnForMessage(machine, session, clientMsgID, reason, now)
	}
}

// NoteFirstTurn is NoteSendTurn for the first message of a conversation it starts: no turn can run ahead of it, so
// its message mark waits out no start.
func (e *Engine) NoteFirstTurn(machine, session, clientMsgID, text string, viaMarked bool, now time.Time) {
	switch reason := DetectExternalDataSend(text, viaMarked); {
	case reason == "":
	case strings.TrimSpace(clientMsgID) == "" && reason != reasonUntrustedQuote:
		e.markTurn(machine, session, reason, now)
	default:
		e.markMessage(machine, session, clientMsgID, reason, true, now)
	}
}

// DetectExternalDataSend inspects a SendParams message for untrusted external-share or inbox-event payloads.
func DetectExternalDataSend(text string, viaMarked bool) string {
	if viaMarked {
		return reasonShareVia
	}
	return DetectExternalDataTurn(text, nil, false)
}
