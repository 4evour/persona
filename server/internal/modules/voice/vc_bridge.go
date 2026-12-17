package voice

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// Voice conversion bridge for calls (#34065, docs/assistant/voice.md "Voice conversion").
//
// With voice_output convert a call's upstream speaks as in original mode, and its audio goes through an external
// converter that returns the same speech in the character's voice, over the converter wire (vc_url's
// /v1/audio/convert WebSocket): start / ready, binary PCM16 LE chunks up, end / ended per reply, clear / cleared per
// generation, and converted chunks down as [gen uint32 LE][pos uint64 LE] + PCM16 LE, pos the source sample position.
//
// The bridge is a delay line for the upstream's audio and its reply boundaries: the call hands it the upstream audio
// (Audio) and the boundaries the service marks (Reply, End) as they come, and it hands back, in the same order, 20 ms
// PCM16 frames at the call's rate (onFrame) and the boundaries (onReply), so the call's reply frames, the avatar's
// route and the pacing go by the converted audio as they went by the upstream's. A reply the service does not mark
// begins with its first audio and ends after vcTimings.idleEnd without more.
//
// Each reply keeps its source PCM by sample position. A reply whose conversion fails (the converter cannot be reached
// or never says ready, no converted audio within firstAudio of when its original audio would have started playing,
// converted audio more than behind late, the connection drops, an error frame) plays on as its original audio from the
// position already played, with a crossfade over the frame converted audio was held back for, and replies queued
// behind it play as original too; the next reply tries again. breakAfter such replies in a row pause conversion for
// breakFor (the plugin's vcBreaker): replies then play their original audio directly, and the converter is dialed
// again as the pause ends.
//
// Converted audio is taken only for source the converter was sent: a chunk at a position it was not sent is dropped,
// one longer than its source is cut at that source's end, and a gap before a chunk is filled from the source. A
// converter speaking a rate of its own is resampled as one stream across chunks that follow one another.
//
// Clear (a barge-in, a reconnect, a pause) bumps the call's generation, drops every queued frame and the source kept,
// and sends the converter clear with a new converter generation; its output of an older one is dropped. Callbacks
// run on the bridge's own goroutine with no bridge lock held: they check the generation under the call's mu (Gen),
// which Clear is called under, so nothing of a cleared reply plays after the clear.
const (
	vcFirstAudioMost = 600 * time.Millisecond // a reply's first converted audio is this late: its original plays
	vcBehindMost     = time.Second            // converted audio falls this far behind real time: the original plays
	vcCrossfade      = 20 * time.Millisecond  // from converted to original audio, at a fallback
	vcBreakAfter     = 3                      // replies in a row that fell back before conversion pauses
	vcBreakFor       = 5 * time.Minute        // how long it pauses
	vcIdleEnd        = 500 * time.Millisecond // a reply the service does not mark ends after this long without audio
	vcLatencyMargin  = 300 * time.Millisecond // on top of the delay the converter declares (ready.latency_ms)
	vcLatencyMost    = 2 * time.Second        // the most of a declared delay allowed for: no call waits a minute
	vcBlockMS        = 250                    // the block size asked of the converter
	vcDialMost       = 5 * time.Second        // the converter's WebSocket; then, on the bridge's clock, its ready
	vcWriteMost      = 5 * time.Second        // one write to the converter
	vcHeader         = 12                     // gen uint32 + pos uint64 before each converted chunk
)

// vcTimings are the bridge's durations and its breaker's count (tests make them their own).
// firstAudio and behind are floors: a converter that declares a longer delay (ready.latency_ms, one serving several
// calls on one GPU with longer blocks) gets that delay, up to latencyMost, plus margin. ready is how long a link may
// wait for the converter's ready before it is let go (0: no limit).
type vcTimings struct {
	firstAudio, behind, margin, latencyMost, crossfade, idleEnd, breakFor, ready time.Duration
	breakAfter                                                                   int
}

func defaultVCTimings() vcTimings {
	return vcTimings{firstAudio: vcFirstAudioMost, behind: vcBehindMost, margin: vcLatencyMargin,
		latencyMost: vcLatencyMost, crossfade: vcCrossfade, idleEnd: vcIdleEnd, breakFor: vcBreakFor, ready: vcDialMost,
		breakAfter: vcBreakAfter}
}

// vcClock is the bridge's time: the wall clock, or a test's fake one.
type vcClock interface {
	Now() time.Time
	AfterFunc(d time.Duration, f func()) vcTimer
}

// vcTimer is a timer of a vcClock.
type vcTimer interface{ Stop() bool }

// vcWallClock is the real time.
type vcWallClock struct{}

func (vcWallClock) Now() time.Time { return time.Now() }

func (vcWallClock) AfterFunc(d time.Duration, f func()) vcTimer { return time.AfterFunc(d, f) }

// vcBreaker counts the replies in a row whose conversion failed, for all calls of the plugin: after breakAfter of them
// conversion pauses for breakFor; the first reply after that tries again, and one converted to its end starts over.
type vcBreaker struct {
	mu     sync.Mutex
	failed int
	until  time.Time
}

// open says whether conversion is paused at now.
func (k *vcBreaker) open(now time.Time) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return now.Before(k.until)
}

// openUntil says whether conversion is paused at now, and until when.
func (k *vcBreaker) openUntil(now time.Time) (time.Time, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.until, now.Before(k.until)
}

// fail counts one reply that fell back at now; paused when that paused conversion, until then.
func (k *vcBreaker) fail(now time.Time, tm vcTimings) (until time.Time, paused bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.failed++
	if k.failed < tm.breakAfter {
		return time.Time{}, false
	}
	k.until = now.Add(tm.breakFor)
	return k.until, true
}

// ok counts one reply converted to its end.
func (k *vcBreaker) ok() {
	k.mu.Lock()
	k.failed = 0
	k.mu.Unlock()
}

// Why a reply fell back to its original audio (the log's reason).
const (
	vcWhyConnect    = "connect"     // the converter could not be reached
	vcWhyFirstAudio = "first_audio" // no converted audio in time
	vcWhyBehind     = "behind"      // converted audio fell behind real time
	vcWhyDropped    = "dropped"     // the connection dropped
	vcWhyError      = "error"       // the converter sent an error frame
)

type vcBridgeConfig struct {
	ep      VCEndpoint
	voice   string
	rate    int // the call's audio rate: what the upstream speaks and the app plays
	clock   vcClock
	timings vcTimings
	breaker *vcBreaker
	// dial opens the converter's WebSocket (nil: dialVC).
	dial func(ctx context.Context, ep VCEndpoint) (*websocket.Conn, error)
	// onFrame gets one 20 ms frame of generation gen; cut is closed once gen is cleared or the bridge closes.
	onFrame func(gen uint64, pcm []byte, cut <-chan struct{})
	// onReply gets a boundary the call marked (Reply: start, End: its end) as the audio before it is out.
	onReply func(gen uint64, start bool)
	logf    func(format string, args ...any)
}

// vcReply is one reply's source in the bridge, from its first sample (start) to its end.
type vcReply struct {
	n          uint64
	explicit   bool  // the call marked it (Reply): its boundaries go back through onReply
	closes     bool  // the call ended it (End): its end goes back through onReply
	start, end int64 // source positions (samples since the bridge began); end once ended
	ended      bool
	lastAt     time.Time // its last source came
	// original: it plays its original audio (it fell back, or direct: conversion was paused as it began).
	original, direct bool
	sent             int64 // its source sent to the converter up to here
	endSent          bool  // its end was flushed
	opened           bool  // its start went back through onReply
	converted        bool  // converted audio of it went out
}

// vcOut is one thing for the call: a frame or a boundary.
type vcOut struct {
	gen   uint64
	frame []byte
	start bool // a boundary (frame nil): its start, else its end
	cut   <-chan struct{}
}

// vcFlush is an end the converter was sent: n, and the source position it covers up to.
type vcFlush struct {
	n    uint64
	upTo int64
}

// vcSched is when the source from abs on would play were it the original audio (the measure of real time).
type vcSched struct {
	abs int64
	at  time.Time
}

type vcBridge struct {
	ep      VCEndpoint
	voice   string
	rate    int
	frame   int // bytes of 20 ms at rate
	clock   vcClock
	tm      vcTimings
	brk     *vcBreaker
	dial    func(ctx context.Context, ep VCEndpoint) (*websocket.Conn, error)
	onFrame func(gen uint64, pcm []byte, cut <-chan struct{})
	onReply func(gen uint64, start bool)
	logf    func(format string, args ...any)
	ctx     context.Context
	cancel  context.CancelFunc

	gen atomic.Uint64 // the call's generation: Clear moves it on

	mu       sync.Mutex
	closed   bool
	cut      chan struct{} // closed as the generation is cleared (then a new one) or the bridge closes
	abs      int64         // the next source position
	carry    []byte        // an odd byte of source left over
	ring     []byte        // the source from ringAt to abs
	ringAt   int64
	sched    []vcSched
	schedEnd time.Time
	replies  []*vcReply // not all out yet, in order
	next     uint64
	played   int64  // the head reply's audio went out up to here
	xfade    []byte // converted audio of the frame at played, to cross into the original from
	out      []vcOut
	wake     chan struct{}
	timer    vcTimer
	timerN   int

	// The converter: its link (nil none), whether one is being dialed, its generation, where that generation's
	// position 0 is (genBase) and its source sent up to (sentAbs, -1 nothing yet), and its converted audio not yet
	// out, from convEnd-len(conv)/2 to convEnd (-1: none of this generation yet).
	link      *vcLink
	dialing   bool
	redialed  bool    // a link lost mid-call was dialed again (once per reply)
	warm      vcTimer // dials as conversion's pause ends
	streamGen uint32
	genBase   int64
	sentAbs   int64
	conv      []byte
	convEnd   int64
	// A converter at a rate of its own: the resampler of the run of chunks that follow one another (nil: none under
	// way), where the run's output began (rsAt) and has come to (rsOut samples at the call's rate), and the source
	// position the next chunk of the run is at (rsNext), and the source sent as it took its last chunk (rsLimit).
	rs                           *ttsResampler
	rsAt, rsOut, rsNext, rsLimit int64
	// The ends the converter was sent (ends numbers them) and not answered yet, where the last one went (flushedTo),
	// and up to where its converted audio is all in (doneTo, from its ended): -1 none in this generation.
	ends      uint64
	flushes   []vcFlush
	flushedTo int64
	doneTo    int64
	wg        sync.WaitGroup
}

// vcLink is one WebSocket to the converter, with its writes in order on their own goroutine.
type vcLink struct {
	conn    *websocket.Conn
	ready   bool
	rate    int
	latency time.Duration // what its ready said (latency_ms), up to vcTimings.latencyMost
	readyBy vcTimer       // lets it go when its ready is overdue
	strayed bool          // it sent audio for a position it was not sent (logged once)
	ctx     context.Context
	cancel  context.CancelFunc
	mu      sync.Mutex
	queue   []vcMsg
	wake    chan struct{}
}

type vcMsg struct {
	typ websocket.MessageType
	b   []byte
}

func newVCBridge(cfg vcBridgeConfig) *vcBridge {
	rate := cfg.rate
	if !validTTSRate(rate) {
		rate = ttsDefaultRate
	}
	if cfg.clock == nil {
		cfg.clock = vcWallClock{}
	}
	if cfg.timings == (vcTimings{}) {
		cfg.timings = defaultVCTimings()
	}
	if cfg.breaker == nil {
		cfg.breaker = &vcBreaker{}
	}
	if cfg.dial == nil {
		cfg.dial = dialVC
	}
	if cfg.logf == nil {
		cfg.logf = func(string, ...any) {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	b := &vcBridge{ep: cfg.ep, voice: cfg.voice, rate: rate, frame: rate / 50 * 2, clock: cfg.clock, tm: cfg.timings,
		brk: cfg.breaker, dial: cfg.dial, onFrame: cfg.onFrame, onReply: cfg.onReply, logf: cfg.logf, ctx: ctx,
		cancel: cancel, cut: make(chan struct{}), wake: make(chan struct{}, 1), sentAbs: -1, convEnd: -1, flushedTo: -1,
		doneTo: -1}
	b.wg.Add(1)
	go b.deliver()
	return b
}

// Gen is the call's generation of the bridge's output.
func (b *vcBridge) Gen() uint64 { return b.gen.Load() }

// Warm dials the converter ahead of the call's first reply, or as conversion's pause ends. Never blocks.
func (b *vcBridge) Warm() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	if until, open := b.brk.openUntil(b.clock.Now()); open {
		b.warmAtLocked(until)
		return
	}
	b.ensureLinkLocked()
}

// Reply marks the start of a reply the service marked (evReply): the one before ends. Never blocks.
func (b *vcBridge) Reply() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	if t := b.tailLocked(); t != nil && !t.ended {
		b.endLocked(t)
	}
	b.openLocked(true)
	b.pumpLocked()
}

// End marks the end of the reply under way (evTurnEnd): its end goes back through onReply once its audio is out,
// marked or not (a service that marks only ends, such as codex). A turn with no audio still open gets an end of its
// own, in order. Never blocks.
func (b *vcBridge) End() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	t := b.tailLocked()
	if t == nil || t.ended {
		b.next++
		t = &vcReply{n: b.next, start: b.abs, end: b.abs, ended: true, original: true, sent: b.abs}
		b.replies = append(b.replies, t)
	} else {
		b.endLocked(t)
	}
	t.closes = true
	b.pumpLocked()
}

// Audio takes a piece of the upstream's audio (PCM16 LE at the call's rate). Never blocks.
func (b *vcBridge) Audio(pcm []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || len(pcm) == 0 {
		return
	}
	if len(b.carry) > 0 {
		pcm = append(b.carry, pcm...)
		b.carry = nil
	}
	if len(pcm)%2 == 1 {
		b.carry = []byte{pcm[len(pcm)-1]}
		pcm = pcm[:len(pcm)-1]
	}
	if len(pcm) == 0 {
		return
	}
	t := b.tailLocked()
	if t == nil || t.ended {
		t = b.openLocked(false)
	}
	now := b.clock.Now()
	at := now
	if b.schedEnd.After(at) {
		at = b.schedEnd
	}
	b.sched = append(b.sched, vcSched{abs: b.abs, at: at})
	b.schedEnd = at.Add(pcmDuration(len(pcm), b.rate))
	b.ring = append(b.ring, pcm...)
	b.abs += int64(len(pcm) / 2)
	t.lastAt = now
	if !t.original {
		b.sendPendingLocked()
	}
	b.pumpLocked()
}

// Clear drops everything of the call's generation (a barge-in, a reconnect, a pause; the call's mu held): its frames
// and boundaries not out yet, the source kept, and what the converter holds of it (clear). Never blocks.
func (b *vcBridge) Clear() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.gen.Add(1)
	close(b.cut)
	b.cut = make(chan struct{})
	b.out, b.replies, b.xfade, b.carry = nil, nil, nil, nil
	b.ring, b.ringAt, b.played = nil, b.abs, b.abs
	b.sched, b.schedEnd = nil, time.Time{}
	b.stopTimerLocked()
	if b.link != nil {
		b.newGenLocked()
	} else {
		b.sentAbs, b.conv, b.convEnd, b.flushes, b.flushedTo, b.doneTo, b.rs = -1, nil, -1, nil, -1, -1, nil
	}
}

// Active says whether a reply is still in the bridge or its frames not out yet.
func (b *vcBridge) Active() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.replies) > 0 || len(b.out) > 0
}

// Close ends the bridge (outside the call's mu): its link, timer and goroutine.
func (b *vcBridge) Close() {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	close(b.cut)
	b.out, b.replies = nil, nil
	b.stopTimerLocked()
	if b.warm != nil {
		b.warm.Stop()
	}
	if b.link != nil {
		b.link.close()
		b.link = nil
	}
	b.mu.Unlock()
	b.cancel()
	signalChan(b.wake)
	b.wg.Wait()
}

func (b *vcBridge) tailLocked() *vcReply {
	if len(b.replies) == 0 {
		return nil
	}
	return b.replies[len(b.replies)-1]
}

// openLocked begins a reply at the source's end: converted unless conversion is paused.
func (b *vcBridge) openLocked(explicit bool) *vcReply {
	b.next++
	r := &vcReply{n: b.next, explicit: explicit, start: b.abs, sent: b.abs}
	b.redialed = false
	if until, open := b.brk.openUntil(b.clock.Now()); open {
		r.original, r.direct = true, true
		b.warmAtLocked(until)
	} else {
		b.ensureLinkLocked()
	}
	b.replies = append(b.replies, r)
	return r
}

// endLocked ends reply r's source where it is now.
func (b *vcBridge) endLocked(r *vcReply) {
	r.ended, r.end = true, b.abs
	if !r.original {
		b.sendPendingLocked()
	}
}

// converting is the first reply still converted, if any.
func (b *vcBridge) convertingLocked() *vcReply {
	for _, r := range b.replies {
		if !r.original {
			return r
		}
	}
	return nil
}

// emitLocked queues o for the call.
func (b *vcBridge) emitLocked(o vcOut) {
	o.gen, o.cut = b.gen.Load(), b.cut
	b.out = append(b.out, o)
	signalChan(b.wake)
}

// source is the kept source from from to to (clipped to what is kept), as PCM.
func (b *vcBridge) sourceLocked(from, to int64) []byte {
	from, to = max(from, b.ringAt), min(to, b.abs)
	if to <= from {
		return nil
	}
	return b.ring[(from-b.ringAt)*2 : (to-b.ringAt)*2]
}

// pumpLocked sends the call what can go now, in order, and arms the timer.
func (b *vcBridge) pumpLocked() {
	for len(b.replies) > 0 {
		r := b.replies[0]
		if r.explicit && !r.opened {
			r.opened = true
			b.emitLocked(vcOut{start: true})
		}
		if r.original {
			b.originalOutLocked(r)
		} else {
			b.convertedOutLocked(r)
		}
		if !r.ended || b.played < r.end {
			break
		}
		if r.explicit || r.closes {
			b.emitLocked(vcOut{start: false})
		}
		if !r.original && r.end > r.start {
			b.brk.ok()
		}
		b.replies = b.replies[1:]
	}
	b.trimLocked()
	b.armLocked()
}

// originalOutLocked sends r's original audio from played, crossing into it from the converted frame kept at a fallback.
func (b *vcBridge) originalOutLocked(r *vcReply) {
	avail := b.abs
	if r.ended {
		avail = r.end
	}
	step := int64(b.frame / 2)
	for b.played+step <= avail || (r.ended && b.played < avail) {
		to := min(b.played+step, avail)
		f := b.padLocked(b.sourceLocked(b.played, to))
		if b.xfade != nil {
			crossfade(f, b.xfade, b.crossfadeSamples())
			b.xfade = nil
		}
		b.emitLocked(vcOut{frame: f})
		b.played = to
	}
}

// convertedOutLocked sends r's converted audio from played, keeping its last frame back until more comes (a fallback
// crosses from it) or r's conversion is complete.
func (b *vcBridge) convertedOutLocked(r *vcReply) {
	if b.convEnd < 0 {
		return
	}
	limit := b.convEnd
	if r.ended {
		limit = min(limit, r.end)
	}
	complete := r.ended && (b.convEnd >= r.end || b.doneTo >= r.end)
	hold := int64(b.frame / 2)
	if complete || b.doneTo >= b.convEnd {
		hold = 0 // nothing more comes before more source does
	}
	step := int64(b.frame / 2)
	for b.played+step <= limit-hold {
		b.emitLocked(vcOut{frame: b.padLocked(b.convLocked(b.played, b.played+step))})
		b.played += step
		r.converted = true
	}
	for complete && b.played < r.end {
		// The tail; a converter that left samples out has them filled from the source.
		to := min(b.played+step, r.end)
		f := append(b.convLocked(b.played, min(to, b.convEnd)), b.sourceLocked(max(b.played, b.convEnd), to)...)
		b.emitLocked(vcOut{frame: b.padLocked(f)})
		b.played = to
		r.converted = true
	}
}

// convLocked is the converted audio kept from from to to (clipped), as a copy.
func (b *vcBridge) convLocked(from, to int64) []byte {
	at := b.convEnd - int64(len(b.conv)/2)
	from, to = max(from, at), min(to, b.convEnd)
	if to <= from {
		return nil
	}
	return append([]byte(nil), b.conv[(from-at)*2:(to-at)*2]...)
}

// padLocked is pcm as one 20 ms frame: a copy, zero-padded.
func (b *vcBridge) padLocked(pcm []byte) []byte {
	f := make([]byte, b.frame)
	copy(f, pcm)
	return f
}

func (b *vcBridge) crossfadeSamples() int {
	n := int(int64(b.rate) * int64(b.tm.crossfade) / int64(time.Second))
	return min(max(n, 1), b.frame/2)
}

// crossfade fades orig in over the first n samples, from conv (both PCM16 LE; orig is changed).
func crossfade(orig, conv []byte, n int) {
	n = min(n, len(orig)/2, len(conv)/2)
	for i := 0; i < n; i++ {
		w := float64(i+1) / float64(n+1)
		o := float64(int16(binary.LittleEndian.Uint16(orig[2*i:])))
		c := float64(int16(binary.LittleEndian.Uint16(conv[2*i:])))
		binary.LittleEndian.PutUint16(orig[2*i:], uint16(clampInt16(c*(1-w)+o*w)))
	}
}

// trimLocked lets go of what was played: the source, the schedule, the converted audio.
func (b *vcBridge) trimLocked() {
	if n := b.played - b.ringAt; n > 0 {
		n = min(n, int64(len(b.ring)/2))
		b.ring = b.ring[n*2:]
		b.ringAt += n
		if len(b.ring) == 0 {
			b.ring = nil
		}
	}
	i := 0
	for i+1 < len(b.sched) && b.sched[i+1].abs <= b.played {
		i++
	}
	b.sched = b.sched[i:]
	if b.convEnd >= 0 {
		at := b.convEnd - int64(len(b.conv)/2)
		if n := min(b.played-at, int64(len(b.conv)/2)); n > 0 {
			b.conv = b.conv[n*2:]
		}
		if b.convEnd < b.played { // the source played on past it (a short reply's tail): converted audio goes on from there
			b.conv, b.convEnd = nil, b.played
		}
	}
}

// schedAt is when the source at p would have played were it the original audio.
func (b *vcBridge) schedAt(p int64) time.Time {
	var s vcSched
	for _, e := range b.sched {
		if e.abs > p {
			break
		}
		s = e
	}
	if s.at.IsZero() {
		return b.clock.Now()
	}
	return s.at.Add(pcmDuration(int(p-s.abs)*2, b.rate))
}

func (b *vcBridge) stopTimerLocked() {
	b.timerN++
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
}

// armLocked sets the timer for what comes next on its own: the head reply's converted audio due (firstAudio for its
// first, behind after), or the end of a reply the call did not mark.
func (b *vcBridge) armLocked() {
	b.stopTimerLocked()
	if b.closed {
		return
	}
	var due time.Time
	if at, ok := b.dueLocked(); ok {
		due = at
	}
	if t := b.tailLocked(); t != nil && b.idleLocked(t) {
		if idle := t.lastAt.Add(b.tm.idleEnd); due.IsZero() || idle.Before(due) {
			due = idle
		}
	}
	if due.IsZero() {
		return
	}
	n := b.timerN
	b.timer = b.clock.AfterFunc(max(due.Sub(b.clock.Now()), 0), func() { b.fire(n) })
}

// idleLocked says whether the open reply t has something its quiet acts on: an unmarked reply ends then; a marked
// one has the converter flush what it was sent (an end), so its audio is not held back while the service, say,
// streams a function call before the reply's end.
func (b *vcBridge) idleLocked(t *vcReply) bool {
	switch {
	case t.ended || t.lastAt.IsZero():
		return false
	case !t.explicit:
		return true
	}
	return !t.original && b.link != nil && b.link.ready && b.sentAbs > b.flushedTo
}

// dueLocked is when the head reply's converted audio is late (and why), when it is converted and its source is in.
func (b *vcBridge) dueLocked() (time.Time, bool) {
	if len(b.replies) == 0 || b.replies[0].original {
		return time.Time{}, false
	}
	r := b.replies[0]
	avail := b.abs
	if r.ended {
		avail = r.end
	}
	if b.played >= avail || b.convEnd >= avail {
		return time.Time{}, false // waiting for the upstream (or the reply's end), not the converter
	}
	limit := b.tm.behind
	if !r.converted {
		limit = b.tm.firstAudio
	}
	if b.link != nil && b.link.latency > 0 {
		limit = max(limit, b.link.latency+b.tm.margin) // the delay the converter said it has is not lateness
	}
	return b.schedAt(b.played).Add(limit), true
}

// fire runs the timer armed as n.
func (b *vcBridge) fire(n int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || n != b.timerN {
		return
	}
	now := b.clock.Now()
	if t := b.tailLocked(); t != nil && b.idleLocked(t) && !now.Before(t.lastAt.Add(b.tm.idleEnd)) {
		if t.explicit {
			b.sendEndLocked(b.sentAbs)
		} else {
			b.endLocked(t)
		}
	}
	if due, ok := b.dueLocked(); ok && !now.Before(due) {
		why := vcWhyBehind
		if !b.replies[0].converted {
			why = vcWhyFirstAudio
		}
		b.fallBackLocked(why)
		return
	}
	b.pumpLocked()
}

// fallBackLocked plays every reply still converted as its original audio, the head one from the position played on
// (crossing from its converted frame kept back), counts the failure and drops what the converter has of them.
func (b *vcBridge) fallBackLocked(why string) {
	head := b.convertingLocked()
	if head == nil {
		return
	}
	for _, r := range b.replies {
		r.original = true
	}
	if head == b.replies[0] && head.converted && b.convEnd >= b.played+int64(b.frame/2) {
		b.xfade = b.convLocked(b.played, b.played+int64(b.frame/2))
	}
	converted := time.Duration(0)
	if head == b.replies[0] {
		converted = pcmDuration(int(b.played-head.start)*2, b.rate)
	}
	switch l := b.link; {
	case l != nil && l.ready:
		b.newGenLocked()
	case l != nil: // it never said ready: let it go, so the next reply dials again
		b.link = nil
		l.close()
		fallthrough
	default:
		b.conv, b.convEnd, b.rs = nil, -1, nil
	}
	paused := ""
	if until, ok := b.brk.fail(b.clock.Now(), b.tm); ok {
		paused = fmt.Sprintf("; conversion pauses for %v after %d replies in a row", b.tm.breakFor, b.tm.breakAfter)
		b.warmAtLocked(until)
	}
	b.logf("warning voice_convert_fallback: reason %s, reply %d after %v converted: the rest plays in the original voice%s",
		why, head.n, logDur(converted), paused)
	b.pumpLocked()
}

// newGenLocked starts a new converter generation: clear, and nothing of it sent or converted yet.
func (b *vcBridge) newGenLocked() {
	b.streamGen++
	b.sentAbs, b.genBase = -1, 0
	b.conv, b.convEnd = nil, -1
	b.flushes, b.flushedTo, b.doneTo = nil, -1, -1
	b.rs = nil
	b.link.sendJSON(map[string]any{"type": "clear", "gen": b.streamGen})
}

// sendPendingLocked sends the converter the source of converted replies it has not had, and their ends. A reply that
// does not follow what was sent last begins a new generation, so the converter's positions stay the source's.
func (b *vcBridge) sendPendingLocked() {
	l := b.link
	if l == nil || !l.ready {
		return
	}
	for _, r := range b.replies {
		if r.original {
			continue
		}
		upTo := b.abs
		if r.ended {
			upTo = r.end
		}
		if r.sent < upTo {
			switch {
			case b.sentAbs < 0:
				b.genBase, b.convEnd = r.sent, r.sent
			case b.sentAbs != r.sent:
				b.newGenLocked()
				b.genBase, b.convEnd = r.sent, r.sent
			}
			l.send(websocket.MessageBinary, append([]byte(nil), b.sourceLocked(r.sent, upTo)...))
			r.sent, b.sentAbs = upTo, upTo
		}
		if r.ended && !r.endSent && r.end > r.start {
			r.endSent = true
			if b.flushedTo < r.end {
				b.sendEndLocked(r.end)
			}
		}
	}
}

// sendEndLocked has the converter convert and send all it was sent, up to upTo (end; its ended says it did).
func (b *vcBridge) sendEndLocked(upTo int64) {
	b.ends++
	b.flushes = append(b.flushes, vcFlush{n: b.ends, upTo: upTo})
	b.flushedTo = upTo
	b.link.sendJSON(map[string]any{"type": "end", "reply": b.ends})
}

// warmAtLocked dials the converter as conversion's pause ends at until, so the first reply after it does not wait
// for a dial.
func (b *vcBridge) warmAtLocked(until time.Time) {
	if b.warm != nil {
		b.warm.Stop()
	}
	b.warm = b.clock.AfterFunc(max(until.Sub(b.clock.Now()), 0), func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if !b.closed && !b.brk.open(b.clock.Now()) {
			b.ensureLinkLocked()
		}
	})
}

// ensureLinkLocked dials the converter unless a link is up or being dialed.
func (b *vcBridge) ensureLinkLocked() {
	if b.link != nil || b.dialing || b.closed {
		return
	}
	b.dialing = true
	b.wg.Add(1)
	go b.connect()
}

// connect dials the converter and says start; a ready overdue by vcTimings.ready lets the link go.
func (b *vcBridge) connect() {
	defer b.wg.Done()
	ctx, cancel := context.WithTimeout(b.ctx, vcDialMost)
	conn, err := b.dial(ctx, b.ep)
	cancel()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.dialing = false
	if b.closed {
		if conn != nil {
			_ = conn.CloseNow()
		}
		return
	}
	if err != nil {
		b.logf("voice conversion: the converter cannot be reached: %s", transportError(err))
		b.fallBackLocked(vcWhyConnect)
		return
	}
	conn.SetReadLimit(4 << 20)
	lctx, lcancel := context.WithCancel(b.ctx)
	l := &vcLink{conn: conn, ctx: lctx, cancel: lcancel, wake: make(chan struct{}, 1)}
	b.link, b.streamGen, b.sentAbs, b.genBase, b.conv, b.convEnd, b.rs = l, 0, -1, 0, nil, -1, nil
	b.flushes, b.flushedTo, b.doneTo = nil, -1, -1
	l.sendJSON(map[string]any{"type": "start", "voice": b.voice, "rate": b.rate, "block_ms": vcBlockMS})
	if b.tm.ready > 0 {
		l.readyBy = b.clock.AfterFunc(b.tm.ready, func() { b.unready(l) })
	}
	b.wg.Add(2)
	go func() {
		defer b.wg.Done()
		l.writes(func() { b.lost(l, vcWhyDropped) })
	}()
	go func() {
		defer b.wg.Done()
		b.read(l)
	}()
}

// unready lets l go when the converter has not said ready on it in time: a reply waiting on it falls back, and the
// next reply dials again.
func (b *vcBridge) unready(l *vcLink) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.link != l || l.ready {
		return
	}
	b.link = nil
	l.close()
	b.logf("voice conversion: the converter did not say ready within %v", b.tm.ready)
	b.fallBackLocked(vcWhyConnect)
}

// dialVC opens the converter's WebSocket, with its key when it has one (sent nowhere else).
func dialVC(ctx context.Context, ep VCEndpoint) (*websocket.Conn, error) {
	h := http.Header{}
	if key := ep.Key(); key != "" {
		h.Set("Authorization", "Bearer "+key)
	}
	conn, res, err := websocket.Dial(ctx, ep.ConvertURL(), &websocket.DialOptions{HTTPClient: directClient, HTTPHeader: h})
	if err != nil {
		if res != nil {
			return nil, fmt.Errorf("refused with %s", res.Status)
		}
		return nil, scrubTTSKey(err, ep.Key())
	}
	return conn, nil
}

// read takes what the converter sends on l until it ends.
func (b *vcBridge) read(l *vcLink) {
	for {
		typ, data, err := l.conn.Read(l.ctx)
		if err != nil {
			b.lost(l, vcWhyDropped)
			return
		}
		b.mu.Lock()
		if b.link != l {
			b.mu.Unlock()
			return
		}
		if typ == websocket.MessageBinary {
			b.convertedLocked(l, data)
		} else {
			b.controlLocked(l, data)
		}
		b.mu.Unlock()
	}
}

// lost: l failed (a read or a write): what is converted plays on in the original voice, and the next reply dials again.
func (b *vcBridge) lost(l *vcLink, why string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.link != l || b.closed {
		return
	}
	b.link = nil
	l.close()
	b.logf("voice conversion: the converter's connection ended")
	b.fallBackLocked(why)
	b.redialLocked(l)
}

// redialLocked dials again at once after a link that had started was lost, once per reply, so the next reply does
// not spend its first-audio time on a dial (a converter that refuses start is dialed again only by the next reply).
func (b *vcBridge) redialLocked(l *vcLink) {
	if l.ready && !b.redialed && !b.brk.open(b.clock.Now()) {
		b.redialed = true
		b.ensureLinkLocked()
	}
}

// controlLocked takes one of the converter's text frames.
func (b *vcBridge) controlLocked(l *vcLink, data []byte) {
	var m struct {
		Type    string  `json:"type"`
		Rate    int     `json:"rate"`
		Latency float64 `json:"latency_ms"`
		Reply   uint64  `json:"reply"`
		Code    string  `json:"code"`
	}
	if json.Unmarshal(data, &m) != nil {
		return
	}
	switch m.Type {
	case "ready":
		if l.ready {
			return
		}
		l.ready, l.rate = true, b.rate
		if l.readyBy != nil {
			l.readyBy.Stop()
		}
		declared, allowed := m.Latency, ""
		if most := float64(b.tm.latencyMost / time.Millisecond); m.Latency > most {
			m.Latency, allowed = most, fmt.Sprintf(" (allowed for up to %v)", b.tm.latencyMost)
		}
		if m.Latency > 0 {
			l.latency = time.Duration(m.Latency * float64(time.Millisecond))
		}
		if m.Rate >= TTSSampleRateMin && m.Rate <= TTSSampleRateMax {
			l.rate = m.Rate
		}
		b.rs = nil
		b.logf("voice conversion: ready, %d Hz, latency %.0f ms%s", l.rate, max(declared, 0), allowed)
		b.sendPendingLocked()
		b.armLocked() // the deadlines now allow for its delay
	case "ended":
		kept := b.flushes[:0]
		for _, f := range b.flushes {
			if f.n <= m.Reply {
				b.doneTo = max(b.doneTo, f.upTo)
			} else {
				kept = append(kept, f)
			}
		}
		b.flushes = kept
		b.endRunLocked() // it sent all it had: the resampler's held-back samples go in, and the next chunk starts anew
		b.pumpLocked()
	case "error":
		b.link = nil
		l.close()
		code := m.Code
		if key := b.ep.Key(); key != "" {
			code = strings.ReplaceAll(code, key, "[key]")
		}
		b.logf("voice conversion: the converter said error %s", firstNonEmpty(clipRunes(code, 64), "(no code)"))
		b.fallBackLocked(vcWhyError)
		b.redialLocked(l)
	}
}

// convertedLocked takes one chunk of converted audio from l: a later generation's only, at its source position, and
// only for source the converter was sent (a chunk at a position it was not sent is dropped).
func (b *vcBridge) convertedLocked(l *vcLink, data []byte) {
	if len(data) < vcHeader || b.sentAbs < 0 || b.convEnd < 0 || b.sentAbs < b.genBase {
		return
	}
	if binary.LittleEndian.Uint32(data[0:4]) != b.streamGen {
		return // of a generation cleared: never played
	}
	pos := binary.LittleEndian.Uint64(data[4:12])
	if pos >= uint64(b.sentAbs-b.genBase) {
		if !l.strayed {
			l.strayed = true
			b.logf("voice conversion: the converter sent audio for source it was not sent; dropped")
		}
		return
	}
	p := b.genBase + int64(pos) // below sentAbs: no overflow
	pcm := data[vcHeader:]
	pcm = pcm[:len(pcm)/2*2]
	if len(pcm) == 0 {
		return
	}
	if l.rate != b.rate {
		p, pcm = b.resampleLocked(l, p, pcm)
	}
	b.placeLocked(p, pcm)
	if b.rs != nil && b.rsAt+b.rsOut > b.sentAbs {
		b.rs = nil // its output ran past the source sent and was cut there: nothing more of that run is placed
	}
	b.pumpLocked()
}

// resampleLocked brings a chunk at the converter's own rate to the call's, and says where its output goes. Chunks that
// follow one another (each at the source position where the last one's source ended, give or take the rounding of a
// chunk's length) go through one resampler, which holds a sample or so of each back until the next comes: their
// output follows on. Any other chunk (after a gap, or an overlap) ends that run and starts a new one at its position,
// or where the converted audio is when that is within the rounding (after an end flushed the run, say), so no lone
// sample of the source comes between them.
func (b *vcBridge) resampleLocked(l *vcLink, p int64, pcm []byte) (int64, []byte) {
	n := int64(len(pcm) / 2)
	rate, from := int64(b.rate), int64(l.rate)
	if tol := (rate+from-1)/from + 1; b.rs == nil || p < b.rsNext-tol || p > b.rsNext+tol {
		b.endRunLocked()
		at := p
		if p >= b.convEnd-tol && p <= b.convEnd+tol {
			at = b.convEnd
		}
		b.rs, b.rsAt, b.rsOut = newTTSResampler(l.rate, b.rate), at, 0
	}
	at := b.rsAt + b.rsOut
	out := b.rs.process(pcm)
	b.rsOut += int64(len(out) / 2)
	b.rsNext, b.rsLimit = p+(n*rate+from/2)/from, b.sentAbs
	return at, out
}

// endRunLocked ends the resampler's run: the samples it held back go in right after its output, up to the end of the
// run's own source and of the source sent as it took its last chunk (a chunk's length rounded up does not reach into
// source sent after it), never after a gap (which would have the source fill it); the next chunk starts a new run at
// its own position.
func (b *vcBridge) endRunLocked() {
	if b.rs == nil {
		return
	}
	at := b.rsAt + b.rsOut
	if tail := b.rs.flush(); len(tail) > 0 && at <= b.convEnd {
		n := min(int64(len(tail)/2), max(min(b.rsNext, b.rsLimit)-at, 0))
		b.placeLocked(at, tail[:n*2])
	}
	b.rs = nil
}

// placeLocked keeps converted audio (at the call's rate) that begins at source position at: what was had already is
// not taken again, nothing past the source sent is kept (a chunk longer than its source does not run into the next
// reply), and the source fills a gap before it, so nothing is skipped.
func (b *vcBridge) placeLocked(at int64, pcm []byte) {
	from, to := max(at, b.convEnd), min(at+int64(len(pcm)/2), b.sentAbs)
	if to <= from {
		return
	}
	if from > b.convEnd {
		fill := b.sourceLocked(b.convEnd, from)
		b.conv = append(b.conv, fill...)
		b.convEnd += int64(len(fill) / 2)
		if b.convEnd < from { // not kept any more (played): positions go on from here
			b.conv, b.convEnd = nil, from
		}
	}
	b.conv = append(b.conv, pcm[(from-at)*2:(to-at)*2]...)
	b.convEnd = to
}

// deliver hands the call what the bridge queued, in order, on its own goroutine.
func (b *vcBridge) deliver() {
	defer b.wg.Done()
	for {
		b.mu.Lock()
		for len(b.out) == 0 && !b.closed {
			b.mu.Unlock()
			<-b.wake
			b.mu.Lock()
		}
		if b.closed {
			b.mu.Unlock()
			return
		}
		o := b.out[0]
		b.out = b.out[1:]
		if len(b.out) == 0 {
			b.out = nil
		}
		b.mu.Unlock()
		if o.gen != b.gen.Load() {
			continue
		}
		if o.frame != nil {
			if b.onFrame != nil {
				b.onFrame(o.gen, o.frame, o.cut)
			}
		} else if b.onReply != nil {
			b.onReply(o.gen, o.start)
		}
	}
}

func (l *vcLink) sendJSON(v any) {
	data, _ := json.Marshal(v)
	l.send(websocket.MessageText, data)
}

func (l *vcLink) send(typ websocket.MessageType, data []byte) {
	l.mu.Lock()
	l.queue = append(l.queue, vcMsg{typ: typ, b: data})
	l.mu.Unlock()
	signalChan(l.wake)
}

// writes writes l's queue in order until l closes; failed runs when a write fails.
func (l *vcLink) writes(failed func()) {
	for {
		l.mu.Lock()
		if len(l.queue) == 0 {
			l.mu.Unlock()
			select {
			case <-l.wake:
				continue
			case <-l.ctx.Done():
				return
			}
		}
		m := l.queue[0]
		l.queue[0] = vcMsg{}
		l.queue = l.queue[1:]
		if len(l.queue) == 0 {
			l.queue = nil
		}
		l.mu.Unlock()
		ctx, cancel := context.WithTimeout(l.ctx, vcWriteMost)
		err := l.conn.Write(ctx, m.typ, m.b)
		cancel()
		if err != nil {
			if l.ctx.Err() == nil {
				failed()
			}
			return
		}
	}
}

func (l *vcLink) close() {
	if l.readyBy != nil {
		l.readyBy.Stop()
	}
	l.cancel()
	_ = l.conn.CloseNow()
}
