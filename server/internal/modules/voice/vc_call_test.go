package voice

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// Calls with voice_output convert, end to end: a GPT-Live upstream, the app, the avatar and an in-process converter
// (vc_fake_test.go), against docs/assistant/voice.md "Voice conversion".

// vcCallPlugin is a plugin whose calls convert through fc, with the key vk; its bridges run on a clock no one moves,
// so only the converter's answers decide what plays.
func vcCallPlugin(t *testing.T, up *fakeUpstream, fc *fakeConverter, edit func(*Config)) *Plugin {
	t.Helper()
	cfg := liveProvider(up)
	cfg.VoiceOutput, cfg.VCURL, cfg.VCKey = VoiceOutputConvert, fc.url(), "vk"
	if edit != nil {
		edit(&cfg)
	}
	pl := testPlugin(t, cfg, agentHub(t).server(t))
	pl.vcClock = newFakeVCClock()
	return pl
}

// vcUpstream is a GPT-Live service whose sessions speak at 24 kHz; conns gets each session's socket.
func vcUpstream(t *testing.T) (*fakeUpstream, chan *websocket.Conn) {
	conns := make(chan *websocket.Conn, 4)
	up := newFakeUpstream(t, func(u *fakeUpstream, c *websocket.Conn, f map[string]any) {
		if f["type"] == "session.start" {
			u.send(c, map[string]any{"type": "session.started", "session": map[string]any{
				"audio": map[string]any{"format": map[string]any{"type": "audio/pcm", "rate": 24000}}}})
			conns <- c
		}
	})
	return up, conns
}

// within waits for one value from ch.
func within[T any](t *testing.T, what string, ch <-chan T) T {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	select {
	case v := <-ch:
		return v
	case <-ctx.Done():
		t.Fatalf("no %s", what)
		var zero T
		return zero
	}
}

// appAudio reads the app's PCM until it has n bytes.
func appAudio(t *testing.T, a *app, n int) []byte {
	t.Helper()
	var got []byte
	for len(got) < n {
		got = append(got, within(t, "audio at the app", a.audio)...)
	}
	return got
}

// upSay has the upstream say text with audio (the source pattern from from, n samples) as reply id.
func upSay(up *fakeUpstream, conn *websocket.Conn, id, text string, from, n int64) {
	up.send(conn, replyLifecycleEvent(id, "response.created"))
	up.send(conn, map[string]any{"type": "session.output_transcript.delta", "delta": text})
	for p := from; p < from+n; p += 1200 {
		up.send(conn, map[string]any{"type": "session.output_audio.delta", "delta": b64(vcSrc(p, min(1200, from+n-p)))})
	}
	up.send(conn, replyLifecycleEvent(id, "response.completed"))
}

// A convert call: the upstream keeps speaking (no text-only output) in vc_source_voice, the app's voice goes to the
// converter with the key, and the app plays the converted audio inside the reply's frames while the caption is the
// upstream's transcript, word for word.
func TestVCCallPlaysConvertedAudio(t *testing.T) {
	fc := newFakeConverter(t, true)
	up, conns := vcUpstream(t)
	pl := vcCallPlugin(t, up, fc, func(c *Config) { c.VCSourceVoice = "ja_reader" })
	a := dialApp(t, pl, boundStart("a1", map[string]any{"voice": "maid"}))
	ready := a.until(ofType("ready"))
	if ready["voice"] != "maid" || ready["streaming_tts"] != false || ready["output_rate"] != float64(24000) {
		t.Fatalf("ready: %v", ready)
	}
	session := up.next("session.start")["session"].(map[string]any)
	if mods, _ := json.Marshal(session["output_modalities"]); strings.Contains(string(mods), "text") && !strings.Contains(string(mods), "audio") {
		t.Fatalf("asked for text-only output: %s", mods)
	}
	if audio, _ := session["audio"].(map[string]any); audio != nil {
		if out, _ := audio["output"].(map[string]any); out != nil && out["voice"] != "ja_reader" {
			t.Fatalf("the upstream was given voice %v, not vc_source_voice", out["voice"])
		}
	} else {
		t.Fatalf("the upstream was given no voice: %v", session)
	}
	conn := within(t, "upstream session", conns)
	cv := fc.conn(t)
	if m := cv.next(t, "start").m; m["voice"] != "maid" || m["rate"] != float64(24000) || m["block_ms"] != float64(vcBlockMS) {
		t.Fatalf("start: %v", m)
	}
	if got := fc.header(0).Get("Authorization"); got != "Bearer vk" {
		t.Fatalf("the converter got authorization %q", got)
	}
	up.mu.Lock()
	upAuth := up.headers[0].Get("Authorization")
	up.mu.Unlock()
	if got := upAuth; strings.Contains(got, "vk") {
		t.Fatalf("the converter's key went upstream: %q", got)
	}

	upSay(up, conn, "r1", "Hello there.", 0, 4800)
	var frames []map[string]any
	a.until(func(f map[string]any) bool {
		frames = append(frames, f)
		return f["type"] == "reply" && f["state"] == replyEnd
	})
	starts := slices.IndexFunc(frames, func(f map[string]any) bool { return f["type"] == "reply" && f["state"] == replyStart })
	caption := slices.ContainsFunc(frames, func(f map[string]any) bool {
		return f["type"] == "transcript" && f["role"] == "assistant" && strings.Contains(stringField(f, "text"), "Hello there.")
	})
	if starts < 0 || !caption {
		t.Fatalf("frames: %v", frames)
	}
	sameAudio(t, "the app's audio", appAudio(t, a, 9600), vcConv(0, 4800))
}

// With the avatar live, the PCM it lip-syncs to is the converted audio.
func TestVCCallAvatarGetsConvertedAudio(t *testing.T) {
	setVar(t, &avatarDrain, 50*time.Millisecond)
	fc := newFakeConverter(t, true)
	up, conns := vcUpstream(t)
	pl := vcCallPlugin(t, up, fc, withAvatar)
	fake := newFakeAvatar()
	fake.attach(pl)
	a := dialApp(t, pl, boundStart("a1", avatarStartMore))
	a.until(ofType("ready"))
	conn := within(t, "upstream session", conns)
	s := fake.session(t)
	s.ev.video(keyAU(), true, 0)
	a.until(func(f map[string]any) bool { return f["type"] == "avatar" && f["state"] == avatarLive })

	upSay(up, conn, "r1", "Hello there.", 0, 4800)
	s.next(t, "open")
	_, pushed := s.next(t, "end")
	sameAudio(t, "the avatar's PCM", pushed, vcConv(0, 4800))
}

// The app's interrupt clears the converter; the old reply's frame held back and its tail still in flight never reach
// the app: the next audio it plays is the next reply's, converted.
func TestVCCallInterruptDropsTheOldTail(t *testing.T) {
	fc := newFakeConverter(t, false)
	up, conns := vcUpstream(t)
	pl := vcCallPlugin(t, up, fc, nil)
	a := dialApp(t, pl, boundStart("a1", nil))
	a.until(ofType("ready"))
	conn := within(t, "upstream session", conns)
	cv := fc.conn(t)

	up.send(conn, replyLifecycleEvent("r1", "response.created"))
	up.send(conn, map[string]any{"type": "session.output_audio.delta", "delta": b64(vcSrc(0, 9600))})
	cv.samples(t, 9600)
	cv.emit(4800)
	sameAudio(t, "before the interrupt", appAudio(t, a, 9*vcFrame*2), vcConv(0, 9*vcFrame))

	a.send(map[string]any{"type": "interrupt"})
	a.until(ofType("clear"))
	if m := cv.next(t, "clear").m; m["gen"] != float64(1) {
		t.Fatalf("clear: %v", m)
	}
	cv.raw(0, 4800, vcSrc(4800, 4800)) // the old generation's tail, still on its way

	up.send(conn, replyLifecycleEvent("r2", "response.created"))
	up.send(conn, map[string]any{"type": "session.output_audio.delta", "delta": b64(vcSrc(9600, 960))})
	up.send(conn, replyLifecycleEvent("r2", "response.completed"))
	cv.samples(t, 960)
	cv.emit(960)
	cv.text(map[string]any{"type": "ended", "reply": cv.next(t, "end").m["reply"]})
	sameAudio(t, "after the interrupt", appAudio(t, a, 960*2), vcConv(9600, 960))
}

// GET /voices of a convert extension lists the converter's voices, asked with its key; a TTS address set beside it
// does not change that, and a call's voice the converter does not list becomes its default.
func TestVCVoicesComeFromTheConverter(t *testing.T) {
	fc := newFakeConverter(t, true)
	up, _ := vcUpstream(t)
	pl := vcCallPlugin(t, up, fc, func(c *Config) { c.TTSURL = "http://127.0.0.1:9/v1" })
	srv := httptest.NewServer(pl.Handler())
	t.Cleanup(srv.Close)
	res, err := http.Get(srv.URL + "/voices")
	if err != nil {
		t.Fatal(err)
	}
	var list voiceList
	err = json.NewDecoder(res.Body).Decode(&list)
	res.Body.Close()
	if err != nil || list.Default != "hero" || len(list.Voices) != 2 || list.Voices[1].ID != "maid" || list.Stale {
		t.Fatalf("voices: %+v (%v)", list, err)
	}
	if auths := fc.voicesAuth(); len(auths) != 1 || auths[0] != "Bearer vk" {
		t.Fatalf("voices asked with %q", auths)
	}
	c := &conversation{pl: pl}
	if got := c.resolveVCVoice(context.Background(), "alloy", pl.cfg.VC()); got != "hero" {
		t.Fatalf("an unlisted voice became %q", got)
	}
	if got := c.resolveVCVoice(context.Background(), "maid", pl.cfg.VC()); got != "maid" {
		t.Fatalf("a listed voice became %q", got)
	}
}

// A pipeline upstream has no voice of its own: with voice_output convert its calls speak through TTS when tts_url is
// set and the way they did without it otherwise, never converted; dictation is never converted either.
func TestVCCallVoiceOutputOfEachUpstream(t *testing.T) {
	for _, tc := range []struct {
		name, dialect  string
		tts, dictation bool
		want           string
	}{
		{"live", DialectLive, true, false, VoiceOutputConvert},
		{"pipeline with tts_url", DialectPipeline, true, false, VoiceOutputTTS},
		{"pipeline without tts_url", DialectPipeline, false, false, VoiceOutputOriginal},
		{"dictation", DialectLive, false, true, VoiceOutputOriginal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{VoiceOutput: VoiceOutputConvert, VCURL: "https://vc.example.com"}
			if tc.tts {
				cfg.TTSURL = "https://tts.example.com"
			}
			cfg.validateTTS()
			cfg.validateVC()
			c := &conversation{pl: &Plugin{cfg: cfg}, dictation: tc.dictation}
			if got := c.callVoiceOutput(&Provider{ID: "p", Dialect: tc.dialect}); got != tc.want {
				t.Fatalf("%q, want %q", got, tc.want)
			}
		})
	}
}

// With the avatar live, each converted reply's expression comes from its own caption: the upstream's captions run
// ahead of the converted audio, so the next reply's caption is in while the reply before it still waits for its audio,
// and neither takes the other's.
func TestVCCallAvatarExpressionsFollowTheirReplies(t *testing.T) {
	setVar(t, &avatarDrain, 50*time.Millisecond)
	fc := newFakeConverter(t, false)
	uc, s := newUpCtlAvatarCallWith(t, testControls, func(c *Config, pl *Plugin) {
		if c != nil {
			c.VoiceOutput, c.VCURL = VoiceOutputConvert, fc.url()
		}
		if pl != nil {
			pl.vcClock = newFakeVCClock()
		}
	})
	cv := fc.conn(t)
	say := func(id, caption string) {
		uc.send(replyLifecycleEvent(id, "response.created"))
		uc.send(map[string]any{"type": "session.output_transcript.delta", "delta": caption})
		uc.a.until(func(f map[string]any) bool { return f["type"] == "transcript" && f["role"] == "assistant" })
		uc.audio(3200)
		uc.send(replyLifecycleEvent(id, "response.completed"))
		cv.samples(t, 1600)
		cv.next(t, "end")
	}
	say("r1", "Sure, I can do that. Haha! ")
	say("r2", "Wow, that was quick! ")
	cv.emit(3200) // both replies' audio, converted only now
	for _, want := range []string{"nod", "surprised"} {
		ops := slices.DeleteFunc(s.until(t, "open"), func(op fakeOp) bool { return op.kind == "key" })
		if got := ctlOps(ops); strings.Join(got, "|") != avatarCtlExpression+" "+want || ops[len(ops)-2].kind != "ctl" {
			t.Fatalf("before the stream of the reply that says %s: %v", want, got)
		}
	}
}

// A pipeline provider with external_tts false takes none of the global tts_url (#34216): with voice_output unset,
// GET /voices is its dialect's built-in list, as on main, and the global TTS endpoint is never asked.
func TestVCVoicesOfAPipelineWithoutTTS(t *testing.T) {
	var asked atomic.Int64
	tts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		_, _ = io.WriteString(w, `{"voices":[{"id":"global_tts_voice"}],"default":"global_tts_voice"}`)
	}))
	t.Cleanup(tts.Close)
	hub, _ := json.Marshal(map[string]any{
		"providers": []map[string]any{{"id": "pipe", "url": "https://llm.example.com/v1", "dialect": DialectPipeline,
			"key": "sk-pipe", "models": []string{"m1"}, "external_tts": false}},
		"tts_url": tts.URL,
	})
	cfg, err := Merge(Sources{HubJSON: hub})
	if err != nil {
		t.Fatal(err)
	}
	list, err := (&catalog{cfg: &cfg, now: time.Now}).voices(context.Background(), "pipe/m1")
	if err != nil || asked.Load() != 0 {
		t.Fatalf("voices %+v (%v): the global TTS endpoint was asked %d times", list, err, asked.Load())
	}
	want := builtinVoices(DialectPipeline)
	if list.Default != want.Default || len(list.Voices) != len(want.Voices) {
		t.Fatalf("voices %+v, want the built-in %+v", list, want)
	}
}
