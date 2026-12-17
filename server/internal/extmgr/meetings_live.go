package extmgr

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/nwverse/persona/server/internal/extwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/meetingwire"
)

const (
	eventMeetingLive         = "meeting.live"
	auditMeetingRelay        = "meeting_relay"
	auditMeetingRelayRefused = "meeting_relay_refused"

	liveContextDefaultMax    = 50
	liveContextMaxLimit      = 200
	liveRelayMaxTextRunes    = 500
	relayFinishedHistorySize = 4096
)

var (
	errLiveMeetingsUnavailable = errors.New("live meetings unavailable")
	errLiveRelayBadInput       = errors.New("invalid relay request")
)

type liveRelayOutcome struct {
	raw      any
	relayID  string
	delivery string
	reason   string
}

type meetingLiveRelayRequest struct {
	Delivery  string `json:"delivery"`
	Text      string `json:"text"`
	RequestID string `json:"request_id"`
}

func (ps *extensions) meetingLiveWanted() bool {
	if ps == nil {
		return false
	}
	return ps.reg == nil || len(ps.eventSubscribers(eventMeetingLive)) > 0
}

// liveMeetingReadCaller authorizes GET /api/v1/meetings/live and GET /api/v1/meetings/live/{id}/context
// for extensions granted kb.read and for the owner's own full devices.
func (h *Manager) liveMeetingReadCaller(w http.ResponseWriter, r *http.Request) bool {
	if h.isMember() {
		writeErrCode(w, http.StatusForbidden, codeMeetingsForbidden, i18n.Err("hub-meetings.forbidden"))
		return false
	}
	p := principalOf(r.Context())
	if p.Extension != "" {
		if slices.Contains(p.Scopes, extwire.ScopeKBRead) {
			return true
		}
		writeErrCode(w, http.StatusForbidden, codeMeetingsForbidden, i18n.Err("hub-meetings.forbidden"))
		return false
	}
	if !byOwnDevice(r.Context()) {
		writeErrCode(w, http.StatusForbidden, codeMeetingsForbidden, i18n.Err("hub-meetings.forbidden"))
		return false
	}
	return true
}

// getMeetingsLive serves GET /api/v1/meetings/live.
func (h *Manager) getMeetingsLive(w http.ResponseWriter, r *http.Request) {
	if !h.liveMeetingReadCaller(w, r) {
		return
	}
	out, err := h.liveMeetingsList(r.Context())
	if err != nil {
		h.logf("meetings: listing live meetings: %v", err)
		writeMeetingsErr(w, meetingwire.ErrNotReady)
		return
	}
	writeJSON(w, out)
}

// getMeetingLiveContext serves GET /api/v1/meetings/live/{id}/context?since=&max=.
func (h *Manager) getMeetingLiveContext(w http.ResponseWriter, r *http.Request) {
	if !h.liveMeetingReadCaller(w, r) {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeMeetingsErr(w, meetingwire.ErrBadInput)
		return
	}
	q := r.URL.Query()
	var since int64
	if raw := strings.TrimSpace(q.Get("since")); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 {
			writeMeetingsErr(w, meetingwire.ErrBadInput)
			return
		}
		since = n
	}
	maxLines := liveContextDefaultMax
	if raw := strings.TrimSpace(q.Get("max")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			writeMeetingsErr(w, meetingwire.ErrBadInput)
			return
		}
		if n > liveContextMaxLimit {
			n = liveContextMaxLimit
		}
		maxLines = n
	}
	out, found, err := h.liveMeetingContext(r.Context(), id, since, maxLines)
	if err != nil {
		h.logf("meetings: reading live context: %v", err)
		writeMeetingsErr(w, meetingwire.ErrNotReady)
		return
	}
	if !found {
		writeMeetingsErr(w, meetingwire.ErrNotFound)
		return
	}
	writeJSON(w, out)
}

// postMeetingLiveRelay serves POST /api/v1/meetings/live/{id}/relay.
// Accepted only while the same extension's approved mcp_tools.do with that request_id is running
// and the text digest matches the approved text; otherwise returns 403. Idempotent by request_id.
func (h *Manager) postMeetingLiveRelay(w http.ResponseWriter, r *http.Request) {
	if h.isMember() {
		writeErrCode(w, http.StatusForbidden, codeMeetingsForbidden, i18n.Err("hub-meetings.forbidden"))
		return
	}
	p := principalOf(r.Context())
	extID := strings.TrimSpace(p.Extension)
	if extID == "" {
		writeErrCode(w, http.StatusForbidden, codeMeetingsForbidden, i18n.Err("hub-meetings.forbidden"))
		return
	}
	recID := strings.TrimSpace(r.PathValue("id"))
	if recID == "" {
		writeMeetingsErr(w, meetingwire.ErrBadInput)
		return
	}
	var req meetingLiveRelayRequest
	if !readMeetingsBody(w, r, &req) {
		return
	}
	reqID := strings.TrimSpace(req.RequestID)
	delivery := strings.TrimSpace(req.Delivery)
	text := strings.TrimSpace(req.Text)
	textDigest := relayTextDigest(text)

	if reason := h.meetingRelayGate.verify(extID, reqID, textDigest); reason != "" {
		h.audit(r.Context(), extID, auditMeetingRelayRefused, actorOf(r.Context()), map[string]any{
			"recording_id": recID,
			"request_id":   reqID,
			"delivery":     delivery,
			"reason":       reason,
		})
		writeErrCode(w, http.StatusForbidden, codeMeetingsForbidden, i18n.Err("hub-meetings.forbidden"))
		return
	}
	if (delivery != "speak" && delivery != "post") || text == "" || utf8.RuneCountInString(text) > liveRelayMaxTextRunes {
		writeMeetingsErr(w, meetingwire.ErrBadInput)
		return
	}

	exec, existing, refuseReason := h.meetingRelayGate.claim(extID, reqID, recID, delivery, textDigest)
	if refuseReason != "" {
		h.audit(r.Context(), extID, auditMeetingRelayRefused, actorOf(r.Context()), map[string]any{
			"recording_id": recID,
			"request_id":   reqID,
			"delivery":     delivery,
			"reason":       refuseReason,
		})
		writeErrCode(w, http.StatusForbidden, codeMeetingsForbidden, i18n.Err("hub-meetings.forbidden"))
		return
	}
	if existing {
		select {
		case <-exec.done:
		case <-r.Context().Done():
			writeErrCode(w, http.StatusServiceUnavailable, codeMeetingsUnavailable, i18n.Err("hub-meetings.err_unavailable"))
			return
		}
		h.audit(r.Context(), extID, auditMeetingRelay, actorOf(r.Context()), map[string]any{
			"recording_id": recID,
			"request_id":   reqID,
			"delivery":     delivery,
			"outcome":      exec.outcome.delivery,
			"reason":       exec.outcome.reason,
			"relay_id":     exec.outcome.relayID,
			"text_digest":  textDigest,
			"idempotent":   true,
		})
		if exec.err != nil {
			writeLiveRelayErr(w, exec.err)
			return
		}
		writeJSON(w, exec.outcome.raw)
		return
	}

	outcome, err := h.liveMeetingRelay(r.Context(), recID, delivery, text, reqID)
	exec.outcome = outcome
	exec.err = err
	close(exec.done)

	auditDetail := map[string]any{
		"recording_id": recID,
		"request_id":   reqID,
		"delivery":     delivery,
		"outcome":      outcome.delivery,
		"reason":       outcome.reason,
		"relay_id":     outcome.relayID,
		"text_digest":  textDigest,
		"idempotent":   false,
	}
	if err != nil {
		auditDetail["error"] = true
	}
	h.audit(r.Context(), extID, auditMeetingRelay, actorOf(r.Context()), auditDetail)

	if err != nil {
		writeLiveRelayErr(w, err)
		return
	}
	writeJSON(w, outcome.raw)
}

func writeLiveRelayErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errLiveRelayBadInput):
		writeMeetingsErr(w, meetingwire.ErrBadInput)
	case errors.Is(err, errLiveMeetingsUnavailable):
		writeMeetingsErr(w, meetingwire.ErrNotReady)
	default:
		writeErrCode(w, http.StatusBadGateway, codeMeetingsUnavailable, i18n.Err("hub-meetings.err_unavailable"))
	}
}

// ---- Approval-bound relay gate ----

type relayApprovalGate struct {
	mu           sync.Mutex
	active       map[string]*runningRelayApproval
	finished     map[string]struct{}
	finishedRing []string
}

type runningRelayApproval struct {
	extension string
	digests   []string
	exec      *relayExecution
}

type relayExecution struct {
	recordingID string
	delivery    string
	textDigest  string
	done        chan struct{}
	outcome     liveRelayOutcome
	err         error
}

func (g *relayApprovalGate) begin(extID, requestID string, digests []string) func() {
	if g == nil || extID == "" || requestID == "" || len(digests) == 0 {
		return func() {}
	}
	g.mu.Lock()
	if g.active == nil {
		g.active = map[string]*runningRelayApproval{}
	}
	if g.finished == nil {
		g.finished = map[string]struct{}{}
	}
	// Never reactivate a request_id that already completed.
	if _, used := g.finished[requestID]; used {
		g.mu.Unlock()
		return func() {}
	}
	g.active[requestID] = &runningRelayApproval{
		extension: extID,
		digests:   slices.Clone(digests),
	}
	g.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			delete(g.active, requestID)
			if g.finished == nil {
				g.finished = map[string]struct{}{}
			}
			if _, ok := g.finished[requestID]; !ok {
				g.finished[requestID] = struct{}{}
				g.finishedRing = append(g.finishedRing, requestID)
				if len(g.finishedRing) > relayFinishedHistorySize {
					oldest := g.finishedRing[0]
					g.finishedRing = g.finishedRing[1:]
					delete(g.finished, oldest)
				}
			}
			g.mu.Unlock()
		})
	}
}

func (g *relayApprovalGate) hasActiveExtension(extID string) bool {
	if g == nil || extID == "" {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, run := range g.active {
		if run != nil && run.extension == extID {
			return true
		}
	}
	return false
}

func (g *relayApprovalGate) verify(extID, requestID, textDigest string) string {
	if g == nil || extID == "" || requestID == "" {
		return "missing_request_id"
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	run := g.active[requestID]
	if run == nil {
		if _, was := g.finished[requestID]; was {
			return "replay"
		}
		return "no_running_approval"
	}
	if run.extension != extID {
		return "wrong_extension"
	}
	if !relayDigestMatches(run.digests, textDigest) {
		return "text_mismatch"
	}
	return ""
}

func (g *relayApprovalGate) claim(extID, requestID, recordingID, delivery, textDigest string) (*relayExecution, bool, string) {
	if g == nil || extID == "" || requestID == "" {
		return nil, false, "missing_request_id"
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	run := g.active[requestID]
	if run == nil {
		if _, was := g.finished[requestID]; was {
			return nil, false, "replay"
		}
		return nil, false, "no_running_approval"
	}
	if run.extension != extID {
		return nil, false, "wrong_extension"
	}
	if !relayDigestMatches(run.digests, textDigest) {
		return nil, false, "text_mismatch"
	}
	if run.exec != nil {
		if run.exec.recordingID == recordingID && run.exec.delivery == delivery &&
			subtle.ConstantTimeCompare([]byte(run.exec.textDigest), []byte(textDigest)) == 1 {
			return run.exec, true, ""
		}
		return nil, false, "idempotency_conflict"
	}
	exec := &relayExecution{
		recordingID: recordingID,
		delivery:    delivery,
		textDigest:  textDigest,
		done:        make(chan struct{}),
	}
	run.exec = exec
	return exec, false, ""
}

func relayTextDigest(text string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(text)))
	return hex.EncodeToString(sum[:])
}

func relayDigestMatches(allowed []string, got string) bool {
	if got == "" {
		return false
	}
	for _, want := range allowed {
		if len(want) == len(got) && subtle.ConstantTimeCompare([]byte(want), []byte(got)) == 1 {
			return true
		}
	}
	return false
}

// approvedRelayTextDigests extracts the SHA-256 digests of the owner-approved text fields from an
// mcp_tools write call's arguments. When visibleFields is non-empty, only those declared field paths
// are checked; otherwise only the top-level "text" field is accepted.
func approvedRelayTextDigests(args json.RawMessage, visibleFields []string) []string {
	if len(args) == 0 {
		return nil
	}
	var root map[string]any
	if err := json.Unmarshal(args, &root); err != nil || len(root) == 0 {
		return nil
	}
	fields := visibleFields
	if len(fields) == 0 {
		fields = []string{"text"}
	}
	var digests []string
	seen := map[string]struct{}{}
	for _, path := range fields {
		for _, val := range extractJSONStrings(root, strings.Split(strings.TrimSpace(path), ".")) {
			trimmed := strings.TrimSpace(val)
			if trimmed == "" {
				continue
			}
			d := relayTextDigest(trimmed)
			if _, dup := seen[d]; dup {
				continue
			}
			seen[d] = struct{}{}
			digests = append(digests, d)
		}
	}
	return digests
}

func extractJSONStrings(cur any, parts []string) []string {
	if len(parts) == 0 || cur == nil {
		return nil
	}
	part := parts[0]
	isSlice := strings.HasSuffix(part, "[]")
	key := strings.TrimSuffix(part, "[]")
	m, ok := cur.(map[string]any)
	if !ok {
		return nil
	}
	next, exists := m[key]
	if !exists || next == nil {
		return nil
	}
	rest := parts[1:]
	if isSlice {
		arr, ok := next.([]any)
		if !ok {
			return nil
		}
		var out []string
		for _, elem := range arr {
			if len(rest) == 0 {
				if s, ok := elem.(string); ok {
					out = append(out, s)
				}
			} else {
				out = append(out, extractJSONStrings(elem, rest)...)
			}
		}
		return out
	}
	if len(rest) == 0 {
		if s, ok := next.(string); ok {
			return []string{s}
		}
		return nil
	}
	return extractJSONStrings(next, rest)
}
