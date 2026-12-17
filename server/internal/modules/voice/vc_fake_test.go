package voice

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// An in-process voice converter speaking the converter wire (docs/assistant/voice.md "Voice conversion"), a fake
// clock for the bridge's timers, and the source pattern the tests feed: sample p of the source is p%30000+1, so each
// sample says where it was, and the fake's "character voice" is its negation, so each sample out says whether it was
// converted.

func vcSrcSample(p int64) int16 { return int16(p%30000 + 1) }

// vcSrc is the source from position from, n samples.
func vcSrc(from, n int64) []byte {
	out := make([]byte, 0, n*2)
	for p := from; p < from+n; p++ {
		out = binary.LittleEndian.AppendUint16(out, uint16(vcSrcSample(p)))
	}
	return out
}

// vcConv is the fake converter's output for that source.
func vcConv(from, n int64) []byte {
	out := make([]byte, 0, n*2)
	for p := from; p < from+n; p++ {
		out = binary.LittleEndian.AppendUint16(out, uint16(-vcSrcSample(p)))
	}
	return out
}

// vcPad zero-pads pcm to whole frames of frame bytes.
func vcPad(pcm []byte, frame int) []byte {
	if r := len(pcm) % frame; r != 0 {
		pcm = append(pcm, make([]byte, frame-r)...)
	}
	return pcm
}

// vcCrossed is the frame at a fallback: the converted frame faded out as the original fades in over its n samples.
func vcCrossed(conv, orig []byte, n int) []byte {
	out := slices.Clone(orig)
	for i := 0; i < n; i++ {
		w := float64(i+1) / float64(n+1)
		c := float64(int16(binary.LittleEndian.Uint16(conv[2*i:])))
		o := float64(int16(binary.LittleEndian.Uint16(orig[2*i:])))
		binary.LittleEndian.PutUint16(out[2*i:], uint16(clampInt16(c*(1-w)+o*w)))
	}
	return out
}

// fakeVCClock is a clock that moves only when a test moves it; its timers fire in Advance, on the test's goroutine.
type fakeVCClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeVCTimer
}

type fakeVCTimer struct {
	k    *fakeVCClock
	at   time.Time
	f    func()
	done bool
}

func newFakeVCClock() *fakeVCClock { return &fakeVCClock{now: time.Unix(1_800_000_000, 0)} }

func (k *fakeVCClock) Now() time.Time {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.now
}

func (k *fakeVCClock) AfterFunc(d time.Duration, f func()) vcTimer {
	k.mu.Lock()
	defer k.mu.Unlock()
	t := &fakeVCTimer{k: k, at: k.now.Add(d), f: f}
	k.timers = append(k.timers, t)
	return t
}

func (t *fakeVCTimer) Stop() bool {
	t.k.mu.Lock()
	defer t.k.mu.Unlock()
	was := !t.done
	t.done = true
	return was
}

// Advance moves the clock on by d and fires the timers due by then, earliest first.
func (k *fakeVCClock) Advance(d time.Duration) {
	k.mu.Lock()
	k.now = k.now.Add(d)
	var due []*fakeVCTimer
	for _, t := range k.timers {
		if !t.done && !t.at.After(k.now) {
			t.done = true
			due = append(due, t)
		}
	}
	k.timers = slices.DeleteFunc(k.timers, func(t *fakeVCTimer) bool { return t.done })
	k.mu.Unlock()
	slices.SortStableFunc(due, func(a, b *fakeVCTimer) int { return a.at.Compare(b.at) })
	for _, t := range due {
		t.f()
	}
}

// fakeConverter serves GET /v1/audio/convert and its voices. auto converts what comes as it comes and answers end at
// once; otherwise a test sends the output (fcConn.emit). failStart answers start with an error frame, silent not at all.
type fakeConverter struct {
	t   *testing.T
	srv *httptest.Server

	mu        sync.Mutex
	auto      bool
	failStart bool
	silent    bool
	latencyMS int // what its ready says
	readyRate int // the rate its ready says (0: start's)
	conns     []*fcConn
	headers   []http.Header
	voiceAuth []string
	connCh    chan *fcConn
}

// fcConn is one hub connection to the fake converter.
type fcConn struct {
	c   *websocket.Conn
	got chan fcMsg // what the hub sent, in order (binary: its samples)

	mu      sync.Mutex
	gen     uint32
	in      []byte // this generation's input
	emitted int64  // samples of it sent back
	start   map[string]any
}

// fcMsg is one frame the hub sent: a text frame's type and fields, or a binary frame's sample count.
type fcMsg struct {
	typ     string
	m       map[string]any
	samples int
}

func newFakeConverter(t *testing.T, auto bool) *fakeConverter {
	fc := &fakeConverter{t: t, auto: auto, latencyMS: 300, connCh: make(chan *fcConn, 16)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/audio/convert/voices", func(w http.ResponseWriter, r *http.Request) {
		fc.mu.Lock()
		fc.voiceAuth = append(fc.voiceAuth, r.Header.Get("Authorization"))
		fc.mu.Unlock()
		_, _ = io.WriteString(w, `{"voices":[{"id":"hero","name":"Hero"},{"id":"maid","name":"Maid"}],"default":"hero"}`)
	})
	mux.HandleFunc("GET /v1/audio/convert", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		c.SetReadLimit(8 << 20)
		conn := &fcConn{c: c, got: make(chan fcMsg, 4096)}
		fc.mu.Lock()
		fc.conns = append(fc.conns, conn)
		fc.headers = append(fc.headers, r.Header.Clone())
		fc.mu.Unlock()
		fc.connCh <- conn
		fc.serve(conn)
	})
	fc.srv = httptest.NewServer(mux)
	t.Cleanup(fc.srv.Close)
	return fc
}

// url is the vc_url a hub is given: the base, http.
func (fc *fakeConverter) url() string { return fc.srv.URL }

func (fc *fakeConverter) set(auto, failStart bool) {
	fc.mu.Lock()
	fc.auto, fc.failStart = auto, failStart
	fc.mu.Unlock()
}

// setSilent has the converter leave start unanswered (no ready, no error) or answer it again.
func (fc *fakeConverter) setSilent(silent bool) {
	fc.mu.Lock()
	fc.silent = silent
	fc.mu.Unlock()
}

func (fc *fakeConverter) header(i int) http.Header {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return fc.headers[i]
}

func (fc *fakeConverter) voicesAuth() []string {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return slices.Clone(fc.voiceAuth)
}

func (fc *fakeConverter) connCount() int {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return len(fc.conns)
}

func (fc *fakeConverter) serve(conn *fcConn) {
	ctx := context.Background()
	for {
		typ, data, err := conn.c.Read(ctx)
		if err != nil {
			close(conn.got)
			return
		}
		fc.mu.Lock()
		auto, failStart, silent, latency, rate := fc.auto, fc.failStart, fc.silent, fc.latencyMS, fc.readyRate
		fc.mu.Unlock()
		if typ == websocket.MessageBinary {
			conn.mu.Lock()
			conn.in = append(conn.in, data...)
			conn.mu.Unlock()
			conn.got <- fcMsg{typ: "pcm", samples: len(data) / 2}
			if auto {
				conn.emit(len(data) / 2)
			}
			continue
		}
		var m map[string]any
		_ = json.Unmarshal(data, &m)
		kind, _ := m["type"].(string)
		conn.got <- fcMsg{typ: kind, m: m}
		switch kind {
		case "start":
			conn.mu.Lock()
			conn.start = m
			conn.mu.Unlock()
			switch {
			case silent:
				continue
			case failStart:
				conn.text(map[string]any{"type": "error", "code": "no_model", "message": "the model is not loaded"})
				continue
			}
			ready := map[string]any{"type": "ready", "rate": m["rate"], "latency_ms": latency}
			if rate != 0 {
				ready["rate"] = rate
			}
			conn.text(ready)
		case "end":
			if auto {
				conn.text(map[string]any{"type": "ended", "reply": m["reply"]})
			}
		case "clear":
			g, _ := m["gen"].(float64)
			conn.mu.Lock()
			conn.gen, conn.in, conn.emitted = uint32(g), nil, 0
			conn.mu.Unlock()
			conn.text(map[string]any{"type": "cleared", "gen": m["gen"]})
		}
	}
}

func (conn *fcConn) text(v any) {
	b, _ := json.Marshal(v)
	_ = conn.c.Write(context.Background(), websocket.MessageText, b)
}

// emit sends back the next n samples of this generation's input, converted (negated), at their positions.
func (conn *fcConn) emit(n int) {
	conn.mu.Lock()
	from := conn.emitted
	n = min(n, len(conn.in)/2-int(from))
	if n <= 0 {
		conn.mu.Unlock()
		return
	}
	out := conn.chunk(conn.gen, uint64(from), conn.in[from*2:(from+int64(n))*2])
	conn.emitted += int64(n)
	conn.mu.Unlock()
	_ = conn.c.Write(context.Background(), websocket.MessageBinary, out)
}

// raw sends a converted chunk of gen at pos as it is (an old generation's, still in flight).
func (conn *fcConn) raw(gen uint32, pos uint64, src []byte) {
	_ = conn.c.Write(context.Background(), websocket.MessageBinary, conn.chunk(gen, pos, src))
}

// out sends pcm as converted audio of gen at pos, as it is (not the negated source).
func (conn *fcConn) out(gen uint32, pos uint64, pcm []byte) {
	frame := binary.LittleEndian.AppendUint32(nil, gen)
	frame = binary.LittleEndian.AppendUint64(frame, pos)
	_ = conn.c.Write(context.Background(), websocket.MessageBinary, append(frame, pcm...))
}

func (conn *fcConn) chunk(gen uint32, pos uint64, src []byte) []byte {
	out := binary.LittleEndian.AppendUint32(nil, gen)
	out = binary.LittleEndian.AppendUint64(out, pos)
	for i := 0; i+1 < len(src); i += 2 {
		out = binary.LittleEndian.AppendUint16(out, uint16(-int16(binary.LittleEndian.Uint16(src[i:]))))
	}
	return out
}

// next is the next frame the hub sent of type typ (binary frames are "pcm"), skipping others.
func (conn *fcConn) next(t *testing.T, typ string) fcMsg {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		select {
		case m, ok := <-conn.got:
			if !ok {
				t.Fatalf("the hub's connection closed before a %s frame", typ)
			}
			if m.typ == typ {
				return m
			}
		case <-ctx.Done():
			t.Fatalf("the converter never got a %s frame", typ)
		}
	}
}

// closed waits until the hub closes the connection, skipping what it sent before.
func (conn *fcConn) closed(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		select {
		case _, ok := <-conn.got:
			if !ok {
				return
			}
		case <-ctx.Done():
			t.Fatal("the hub kept the connection open")
		}
	}
}

// samples waits until the hub has sent n samples of PCM in all (from now on), skipping other frames.
func (conn *fcConn) samples(t *testing.T, n int) {
	t.Helper()
	for got := 0; got < n; {
		got += conn.next(t, "pcm").samples
	}
}

// conn waits for the hub's next connection.
func (fc *fakeConverter) conn(t *testing.T) *fcConn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	select {
	case c := <-fc.connCh:
		return c
	case <-ctx.Done():
		t.Fatal("the hub never connected to the converter")
		return nil
	}
}

// closedURL is the address of a converter that is not there.
func closedURL(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	u := srv.URL
	srv.Close()
	return u
}

// vcEvent is what the bridge handed the call: a frame, or a boundary (start, or the end).
type vcEvent struct {
	gen   uint64
	frame []byte
	start bool
	end   bool
}

// vcHarness runs a bridge as a call would: its callbacks and Clear under one lock standing in for the call's mu.
type vcHarness struct {
	t      *testing.T
	b      *vcBridge
	clock  *fakeVCClock
	brk    *vcBreaker
	events chan vcEvent
	mu     sync.Mutex // the call's mu
	logMu  sync.Mutex
	logs   []string
}

func newVCHarness(t *testing.T, vcURL, key string, brk *vcBreaker) *vcHarness {
	t.Helper()
	conv, voices, ok := DeriveVCURLs(vcURL)
	if !ok {
		t.Fatalf("vc_url %q", vcURL)
	}
	if brk == nil {
		brk = &vcBreaker{}
	}
	h := &vcHarness{t: t, clock: newFakeVCClock(), brk: brk, events: make(chan vcEvent, 8192)}
	h.b = newVCBridge(vcBridgeConfig{ep: VCEndpoint{convertURL: conv, voicesURL: voices, key: key}, voice: "hero",
		rate: 24000, clock: h.clock, breaker: brk,
		onFrame: func(gen uint64, pcm []byte, _ <-chan struct{}) {
			h.mu.Lock()
			defer h.mu.Unlock()
			if gen == h.b.Gen() {
				h.events <- vcEvent{gen: gen, frame: pcm}
			}
		},
		onReply: func(gen uint64, start bool) {
			h.mu.Lock()
			defer h.mu.Unlock()
			if gen == h.b.Gen() {
				h.events <- vcEvent{gen: gen, start: start, end: !start}
			}
		},
		logf: func(format string, args ...any) {
			h.logMu.Lock()
			h.logs = append(h.logs, strings.TrimSpace(fmt.Sprintf(format, args...)))
			h.logMu.Unlock()
		}})
	t.Cleanup(h.b.Close)
	return h
}

// clear is the call's barge-in: Clear under the call's mu.
func (h *vcHarness) clear() {
	h.mu.Lock()
	h.b.Clear()
	h.mu.Unlock()
}

// next is the bridge's next event.
func (h *vcHarness) next() vcEvent {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	select {
	case e := <-h.events:
		return e
	case <-ctx.Done():
		h.t.Fatal("the bridge handed the call nothing")
		return vcEvent{}
	}
}

// frames reads n frames (no boundary between them) and returns their audio.
func (h *vcHarness) frames(n int) []byte {
	h.t.Helper()
	var out []byte
	for i := 0; i < n; i++ {
		e := h.next()
		if e.frame == nil {
			h.t.Fatalf("frame %d of %d: a boundary (start %v)", i, n, e.start)
		}
		out = append(out, e.frame...)
	}
	return out
}

// reply reads one marked reply: its start, its frames and its end; it returns the audio.
func (h *vcHarness) reply() []byte {
	h.t.Helper()
	if e := h.next(); !e.start {
		h.t.Fatalf("the reply did not begin with its start: %+v", e)
	}
	var out []byte
	for {
		e := h.next()
		if e.end {
			return out
		}
		if e.start {
			h.t.Fatal("a second start inside the reply")
		}
		out = append(out, e.frame...)
	}
}

// state reads the bridge's head reply under its lock.
func (h *vcHarness) headOriginal() bool {
	h.b.mu.Lock()
	defer h.b.mu.Unlock()
	return len(h.b.replies) > 0 && h.b.replies[0].original
}

func (h *vcHarness) logged(sub string) bool {
	h.logMu.Lock()
	defer h.logMu.Unlock()
	return slices.ContainsFunc(h.logs, func(l string) bool { return strings.Contains(l, sub) })
}

func (h *vcHarness) failed() int {
	h.brk.mu.Lock()
	defer h.brk.mu.Unlock()
	return h.brk.failed
}
