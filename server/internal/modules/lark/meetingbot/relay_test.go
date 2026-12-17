package meetingbot

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nwverse/persona/server/internal/botcard"
	"github.com/nwverse/persona/server/internal/extwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/larkmeetingwire"
	"github.com/nwverse/persona/server/internal/recordingwire"
)

type relayFakeClient struct {
	mu          sync.Mutex
	chatMsgs    []string
	userMsgs    []string
	cardUpdates int
	chatErr     error
	nextMsgSeq  int
}

func (c *relayFakeClient) AppID() string  { return "app-test" }
func (c *relayFakeClient) Domain() string { return "feishu.cn" }
func (c *relayFakeClient) BotInfo(context.Context) (botcard.BotInfo, error) {
	return botcard.BotInfo{Name: "Persona"}, nil
}
func (c *relayFakeClient) BotJoin(context.Context, string, string) (string, error) {
	return "mtg-1", nil
}
func (c *relayFakeClient) BotLeave(context.Context, string) error { return nil }
func (c *relayFakeClient) BotEvents(context.Context, string, string, int) (larkmeetingwire.EventsPage, error) {
	return larkmeetingwire.EventsPage{}, nil
}
func (c *relayFakeClient) MeetingGet(context.Context, string) (larkmeetingwire.MeetingInfo, error) {
	return larkmeetingwire.MeetingInfo{}, nil
}
func (c *relayFakeClient) RealtimeEndpoint(context.Context, string) (larkmeetingwire.RealtimeEndpoint, error) {
	return larkmeetingwire.RealtimeEndpoint{}, nil
}
func (c *relayFakeClient) ReadSharedDoc(context.Context, string, larkmeetingwire.DocObjType, larkmeetingwire.DocToken) (larkmeetingwire.SharedDoc, error) {
	return larkmeetingwire.SharedDoc{}, nil
}
func (c *relayFakeClient) Resource(context.Context, string, string, string, int64) ([]byte, string, error) {
	return nil, "", nil
}
func (c *relayFakeClient) Send(context.Context, string, string, string, string, string) (string, error) {
	return "om-send", nil
}
func (c *relayFakeClient) SendUser(_ context.Context, _, _, content, _ string) (string, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextMsgSeq++
	c.userMsgs = append(c.userMsgs, content)
	return fmt.Sprintf("om-user-%d", c.nextMsgSeq), "oc-owner", nil
}
func (c *relayFakeClient) UpdateCard(context.Context, string, string) error {
	c.mu.Lock()
	c.cardUpdates++
	c.mu.Unlock()
	return nil
}
func (c *relayFakeClient) UserName(context.Context, string) (string, error) { return "Alice", nil }
func (c *relayFakeClient) BotMessage(_ context.Context, _, text, _ string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.chatErr != nil {
		return c.chatErr
	}
	c.chatMsgs = append(c.chatMsgs, text)
	return nil
}

type relayFakeAudioConn struct {
	mu       sync.Mutex
	frames   []string
	pcmBytes int
}

func (c *relayFakeAudioConn) Read(context.Context) (bool, []byte, error) {
	return false, nil, errors.New("eof")
}
func (c *relayFakeAudioConn) WriteText(_ context.Context, data []byte) error {
	c.mu.Lock()
	c.frames = append(c.frames, string(data))
	c.mu.Unlock()
	return nil
}
func (c *relayFakeAudioConn) WriteBinary(_ context.Context, data []byte) error {
	c.mu.Lock()
	c.pcmBytes += len(data)
	c.mu.Unlock()
	return nil
}
func (c *relayFakeAudioConn) Close() error { return nil }

type relayFakeHost struct {
	client       *relayFakeClient
	ownerName    string
	ownerAliases []string
	lang         i18n.Lang
	speakPCM     []byte
	speakRate    int
	speakErr     error
	meetingsOff  bool
	mu           sync.Mutex
	logs         []string
}

func (h *relayFakeHost) BotClient() (meetingClient, string, string, string, bool) {
	return h.client, "ou-owner", "oc-owner", "ou-bot", true
}
func (h *relayFakeHost) MeetingsEnabled() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.meetingsOff
}
func (h *relayFakeHost) Capture() recordingwire.Capture { return nil }
func (h *relayFakeHost) HasMeetingAudio(string) bool    { return true }
func (h *relayFakeHost) DialMeetingAudio(context.Context, string) (meetingAudioConn, error) {
	return nil, errors.New("unused")
}
func (h *relayFakeHost) DialVoice(context.Context) (meetingVoiceConn, error) {
	return nil, errors.New("unused")
}
func (h *relayFakeHost) MeetingPreferences(context.Context) (string, string) {
	return "hub", "listener"
}
func (h *relayFakeHost) RunContext() context.Context { return context.Background() }
func (h *relayFakeHost) Logf(format string, args ...any) {
	h.mu.Lock()
	h.logs = append(h.logs, fmt.Sprintf(format, args...))
	h.mu.Unlock()
}
func (h *relayFakeHost) UserLang() i18n.Lang                                  { return h.lang }
func (h *relayFakeHost) UserLocation() *time.Location                         { return time.UTC }
func (h *relayFakeHost) WebBase() string                                      { return "https://hub.example.test" }
func (h *relayFakeHost) DecorateOwnerCard(_ context.Context, c string) string { return c }
func (h *relayFakeHost) Audit(context.Context, string, map[string]any)        {}
func (h *relayFakeHost) IsMember() bool                                       { return false }
func (h *relayFakeHost) VoiceSpeak(_ context.Context, _, _ string) ([]byte, int, error) {
	if h.speakErr != nil {
		return nil, 0, h.speakErr
	}
	return h.speakPCM, h.speakRate, nil
}
func (h *relayFakeHost) OwnerAliases(context.Context) (string, []string) {
	return h.ownerName, h.ownerAliases
}

func makeSpeechPCM(sampleRate int, dur time.Duration, amp int16) []byte {
	n := int(int64(sampleRate) * int64(dur) / int64(time.Second))
	buf := make([]byte, n*2)
	for i := range n {
		v := amp
		if i%2 == 1 {
			v = -amp
		}
		binary.LittleEndian.PutUint16(buf[i*2:], uint16(v))
	}
	return buf
}

func newRelayTestEnv(t *testing.T, withUplink bool) (*Service, *session, *relayFakeHost, *relayFakeAudioConn) {
	t.Helper()
	client := &relayFakeClient{}
	host := &relayFakeHost{
		client:       client,
		ownerName:    "Alice",
		ownerAliases: []string{"Ali"},
		lang:         i18n.En,
		speakPCM:     makeSpeechPCM(24000, 2*time.Second, 1500),
		speakRate:    24000,
	}
	svc := NewService(host)
	svc.SetRelayPacing(false)

	sess := newSession(svc, client, nil, "123456789", "mtg-1", "Weekly Stability Review")
	sess.forOwner("ou-owner", nil)
	sess.attendance = recordingwire.AttendanceListener
	var aconn *relayFakeAudioConn
	if withUplink {
		aconn = &relayFakeAudioConn{}
		var writeMu sync.Mutex
		sess.audioUplink = newAudioUplink(aconn, &writeMu, nil, extwire.MeetingAudioFrame{
			Type:       extwire.MAFReady,
			Protocol:   extwire.MeetingAudioProtocolV2,
			SampleRate: 24000,
		})
	}
	svc.mu.Lock()
	svc.byMeetingID["mtg-1"] = sess
	svc.mu.Unlock()
	return svc, sess, host, aconn
}

func TestRelayWaitsForSilenceGapAndFramesAsOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc, sess, host, aconn := newRelayTestEnv(t, true)

		// Simulate active speech right now so relay must wait for the real 1.2 s production silence gap
		// on synctest's virtual clock with zero real wall-clock wait.
		sess.observeDownlinkPCM(makeSpeechPCM(16000, 40*time.Millisecond, 4000))

		res, ok, err := svc.RelayMessage(context.Background(), recordingwire.CaptureRelayRequest{
			RecordingID: recordingwire.ID(sess.recordingID),
			RelayID:     "rly-1",
			OwnerName:   "Alice",
			Text:        "Agree with plan B, ETA Friday.",
		})
		if err != nil || !ok {
			t.Fatalf("RelayMessage: ok=%v err=%v", ok, err)
		}
		if res.Delivery != recordingwire.RelayDeliverySpoken {
			t.Fatalf("expected spoken delivery, got %+v", res)
		}
		if res.WaitedMS < defaultRelaySilenceGap.Milliseconds() {
			t.Fatalf("expected relay to wait >=%dms for silence gap, waited_ms=%d", defaultRelaySilenceGap.Milliseconds(), res.WaitedMS)
		}
		if !strings.Contains(res.FramedText, "Alice") || !strings.Contains(res.FramedText, "Agree with plan B") {
			t.Fatalf("expected owner-relay framing, got %q", res.FramedText)
		}
		if aconn.pcmBytes == 0 || len(aconn.frames) < 2 {
			t.Fatalf("expected SpeakStart + audio + SpeakEnd on uplink, got frames=%d pcm=%d", len(aconn.frames), aconn.pcmBytes)
		}

		// Privacy: logs must not carry relayed text, owner name, or meeting title.
		host.mu.Lock()
		joinedLogs := strings.Join(host.logs, "\n")
		host.mu.Unlock()
		for _, secret := range []string{"Agree with plan B", "Alice", "Weekly Stability Review"} {
			if strings.Contains(joinedLogs, secret) {
				t.Fatalf("log leaked %q: %s", secret, joinedLogs)
			}
		}
	})
}

func TestRelayFallbacksNoGapTooLongAndNoAudio(t *testing.T) {
	t.Run("no silence gap within bounded wait falls back to chat", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			svc, sess, host, _ := newRelayTestEnv(t, true)
			loud := makeSpeechPCM(16000, 20*time.Millisecond, 5000)
			ambient := makeSpeechPCM(16000, 20*time.Millisecond, 80)
			sess.observeDownlinkPCM(ambient)
			sess.observeDownlinkPCM(loud)
			stopTalk := make(chan struct{})
			talkDone := make(chan struct{})
			go func() {
				defer close(talkDone)
				tk := time.NewTicker(200 * time.Millisecond)
				defer tk.Stop()
				step := 0
				for {
					select {
					case <-stopTalk:
						return
					case <-tk.C:
						// Realistic speech: brief inter-word dips keep the ambient noise floor low,
						// while syllables every 400 ms prevent a 1.2 s silence gap from opening.
						if step%2 == 0 {
							sess.observeDownlinkPCM(ambient)
						} else {
							sess.observeDownlinkPCM(loud)
						}
						step++
					}
				}
			}()

			res, ok, err := svc.RelayMessage(context.Background(), recordingwire.CaptureRelayRequest{
				RecordingID: recordingwire.ID(sess.recordingID),
				RelayID:     "rly-nogap",
				OwnerName:   "Alice",
				Text:        "Please keep IndexService canary at 5%.",
			})
			close(stopTalk)
			<-talkDone
			if err != nil || !ok {
				t.Fatalf("RelayMessage: ok=%v err=%v", ok, err)
			}
			if res.Delivery != recordingwire.RelayDeliveryChat || res.Reason != recordingwire.RelayReasonNoSilenceGap {
				t.Fatalf("expected chat fallback for no_silence_gap, got %+v", res)
			}
			if res.WaitedMS < defaultRelayMaxGapWait.Milliseconds() {
				t.Fatalf("expected bounded wait >=%dms, got %dms", defaultRelayMaxGapWait.Milliseconds(), res.WaitedMS)
			}
			host.client.mu.Lock()
			defer host.client.mu.Unlock()
			if len(host.client.chatMsgs) != 1 || !strings.Contains(host.client.chatMsgs[0], "Alice") {
				t.Fatalf("expected framed message in meeting chat, got %v", host.client.chatMsgs)
			}
		})
	})

	t.Run("over 10s audio cap falls back to meeting chat", func(t *testing.T) {
		svc, sess, host, aconn := newRelayTestEnv(t, true)
		host.speakPCM = makeSpeechPCM(24000, 12*time.Second, 1500)

		res, ok, err := svc.RelayMessage(context.Background(), recordingwire.CaptureRelayRequest{
			RecordingID: recordingwire.ID(sess.recordingID),
			RelayID:     "rly-long",
			OwnerName:   "Alice",
			Text:        "A very long explanation exceeding ten seconds.",
		})
		if err != nil || !ok {
			t.Fatalf("RelayMessage: ok=%v err=%v", ok, err)
		}
		if res.Delivery != recordingwire.RelayDeliveryChat || res.Reason != recordingwire.RelayReasonTooLongForVoice {
			t.Fatalf("expected chat fallback for too_long_for_voice, got %+v", res)
		}
		if aconn.pcmBytes != 0 {
			t.Fatalf("must not stream >10s audio to uplink, got %d bytes", aconn.pcmBytes)
		}
	})

	t.Run("no microphone permission falls back immediately to meeting chat", func(t *testing.T) {
		svc, sess, host, _ := newRelayTestEnv(t, false)
		sess.setSpeakUnavailable(recordingwire.SpeakRealtimeRefused)

		res, ok, err := svc.RelayMessage(context.Background(), recordingwire.CaptureRelayRequest{
			RecordingID: recordingwire.ID(sess.recordingID),
			RelayID:     "rly-noaudio",
			OwnerName:   "Alice",
			Text:        "I am joining in 2 minutes.",
		})
		if err != nil || !ok {
			t.Fatalf("RelayMessage: ok=%v err=%v", ok, err)
		}
		if res.Delivery != recordingwire.RelayDeliveryChat || res.Reason != recordingwire.RelayReasonNoAudioPermission {
			t.Fatalf("expected chat fallback for no_audio_permission, got %+v", res)
		}
		host.client.mu.Lock()
		defer host.client.mu.Unlock()
		if len(host.client.chatMsgs) != 1 {
			t.Fatalf("expected 1 chat message, got %v", host.client.chatMsgs)
		}
	})
}

func TestMentionCardDMReplyAndDeferredLateAnswer(t *testing.T) {
	svc, sess, host, _ := newRelayTestEnv(t, true)

	// 1. Send mention card and verify quote-reply + explicit DM relay command.
	m := recordingwire.LiveMention{
		ID:          "mnt-1",
		RecordingID: recordingwire.ID(sess.recordingID),
		Title:       "Weekly Stability Review",
		Kind:        recordingwire.MentionOwnerQuestion,
		Matched:     "Alice",
		Speaker:     "Bob",
		Text:        "Alice, is the IndexService patch ready?",
		Before:      []recordingwire.MentionLine{{Speaker: "Bob", Text: "Looking at latency now."}},
		After:       []recordingwire.MentionLine{{Speaker: "Carol", Text: "Waiting on Alice."}},
		AfterReady:  true,
		Status:      recordingwire.MentionStatusPending,
	}
	svc.OnMentionAlert(context.Background(), m)

	reply, handled := svc.HandleOwnerProxyDM(context.Background(), "om-user-1", "answer for me: Patch is merged and rolling out.")
	if !handled || !strings.Contains(reply, "Spoken in the meeting") {
		t.Fatalf("HandleOwnerProxyDM reply to mention card: handled=%v reply=%q", handled, reply)
	}

	reply2, handled2 := svc.HandleOwnerProxyDM(context.Background(), "", "in the meeting say: Thanks everyone, joining shortly.")
	if !handled2 || !strings.Contains(reply2, "Spoken in the meeting") {
		t.Fatalf("HandleOwnerProxyDM explicit command: handled=%v reply=%q", handled2, reply2)
	}

	// Free-form questions replying to a mention card and ambiguous "帮我说：" DMs must NOT broadcast into the meeting (S4, S5).
	if _, h := svc.HandleOwnerProxyDM(context.Background(), "om-user-1", "who is Bob? do I even work with him?"); h {
		t.Fatal("free-form question replying to mention card must be handed to Persona, not broadcast")
	}
	if _, h := svc.HandleOwnerProxyDM(context.Background(), "", "帮我说：怎么婉拒这个邀请"); h {
		t.Fatal("ambiguous '帮我说：' DM must not be intercepted as a meeting relay")
	}

	// Replayed card action for the same mention must execute at most once (M2).
	sess.setSpeakUnavailable(recordingwire.SpeakRealtimeRefused)
	for range 2 {
		if _, err := svc.HandleMentionCardAction(context.Background(), sess.recordingID, "mnt-replay", string(recordingwire.MentionActionRelay), "Ship plan B."); err != nil {
			t.Fatal(err)
		}
	}
	host.client.mu.Lock()
	replayedChats := len(host.client.chatMsgs)
	host.client.mu.Unlock()
	if replayedChats != 1 {
		t.Fatalf("replayed card action posted %d times, want 1", replayedChats)
	}

	// Multiple active sessions in DM must say multiple meetings are active rather than "No active meeting" (nit 3).
	sess2 := newSession(svc, host.client, nil, "987654321", "mtg-2", "Second Review")
	svc.mu.Lock()
	svc.byMeetingID["mtg-2"] = sess2
	svc.mu.Unlock()
	multiReply, multiHandled := svc.HandleOwnerProxyDM(context.Background(), "", "in the meeting say: hi")
	if !multiHandled || !strings.Contains(multiReply, "Multiple meetings") {
		t.Fatalf("expected multiple-meetings message, got handled=%v reply=%q", multiHandled, multiReply)
	}
	svc.mu.Lock()
	delete(svc.byMeetingID, "mtg-2")
	svc.mu.Unlock()

	// 2. Late answer routing: posts to meeting chat when allowed, falls back to owner DM when chat fails.
	host.client.mu.Lock()
	beforeLateChat := len(host.client.chatMsgs)
	host.client.mu.Unlock()
	sess.handleDeferredVoiceAnswer(context.Background(), "The canary threshold is 2 percent.")
	host.client.mu.Lock()
	chatCount := len(host.client.chatMsgs) - beforeLateChat
	host.client.chatErr = errors.New("chat write denied")
	beforeDM := len(host.client.userMsgs)
	host.client.mu.Unlock()
	if chatCount != 1 {
		t.Fatalf("expected late answer posted to meeting chat, got %d", chatCount)
	}

	sess.handleDeferredVoiceAnswer(context.Background(), "Only for owner when chat fails.")
	host.client.mu.Lock()
	afterDM := len(host.client.userMsgs)
	host.client.mu.Unlock()
	if afterDM != beforeDM+1 {
		t.Fatalf("expected late answer fallback to owner DM, before=%d after=%d", beforeDM, afterDM)
	}
}

func TestRelayMidSpeechFailureDoesNotRepostToChat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc, sess, host, _ := newRelayTestEnv(t, true)
		failConn := &failWriteAudioConn{}
		var writeMu sync.Mutex
		sess.audioUplink = newAudioUplink(failConn, &writeMu, nil, extwire.MeetingAudioFrame{
			Type: extwire.MAFReady, Protocol: extwire.MeetingAudioProtocolV2, SampleRate: 24000,
		})
		res, ok, err := svc.RelayMessage(context.Background(), recordingwire.CaptureRelayRequest{
			RecordingID: recordingwire.ID(sess.recordingID),
			RelayID:     "rly-partial",
			OwnerName:   "Alice",
			Text:        "Ship plan B.",
		})
		if err != nil || !ok {
			t.Fatalf("RelayMessage: ok=%v err=%v", ok, err)
		}
		if res.Delivery != recordingwire.RelayDeliveryFailed || res.Reason != recordingwire.RelayReasonPartialSpeech {
			t.Fatalf("expected partial_speech failure without chat repost, got %+v", res)
		}
		host.client.mu.Lock()
		chats := len(host.client.chatMsgs)
		host.client.mu.Unlock()
		if chats != 0 {
			t.Fatalf("must not repost to meeting chat after SpeakStart succeeded, got %d chat posts", chats)
		}
	})
}

func TestMentionCardRelayRetryAfterFailureDifferentTextAndCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc, sess, _, aconn := newRelayTestEnv(t, true)
		cb := context.Background()

		// 1. Failed attempt (recording not yet bound) must not be cached so a retry runs fresh.
		res1, err := svc.HandleMentionCardAction(cb, "rec-not-yet-bound", "mnt-retry", string(recordingwire.MentionActionRelay), "First try.")
		if err != nil || res1 == nil || res1.Toast == nil || res1.Toast.Type != "error" {
			t.Fatalf("first unbound attempt = (%+v, %v), want error toast", res1, err)
		}
		res2, err := svc.HandleMentionCardAction(cb, "rec-not-yet-bound", "mnt-retry", string(recordingwire.MentionActionRelay), "First try.")
		if err != nil || res2 == nil || res2 == res1 {
			t.Fatalf("failed relay must not be served from cache (res1=%p res2=%p err=%v)", res1, res2, err)
		}

		// 2. Successful relay caches exact wording, while a different wording for the same mention
		//    returns an explicit warning naming both sentences instead of silently showing the old result.
		svc.OnMentionAlert(cb, recordingwire.LiveMention{
			ID:          "mnt-diff",
			RecordingID: recordingwire.ID(sess.recordingID),
			Title:       "Weekly Review",
			Kind:        recordingwire.MentionOwnerQuestion,
			Matched:     "Alice",
			Text:        "Alice, are we shipping?",
		})
		okRes, err := svc.HandleMentionCardAction(cb, sess.recordingID, "mnt-diff", string(recordingwire.MentionActionRelay), "Sentence one.")
		if err != nil || okRes == nil || okRes.Toast == nil || okRes.Toast.Type != "success" {
			t.Fatalf("first relay = (%+v, %v), want success", okRes, err)
		}
		svc.wg.Wait()
		before := aconn.pcmBytes
		if before == 0 {
			t.Fatal("expected audio spoken for Sentence one.")
		}
		// Exact replay returns cached success without speaking again.
		replayRes, err := svc.HandleMentionCardAction(cb, sess.recordingID, "mnt-diff", string(recordingwire.MentionActionRelay), "Sentence one.")
		if err != nil || replayRes != okRes || aconn.pcmBytes != before {
			t.Fatalf("exact replay = (%p vs %p, err=%v, bytes=%d vs %d)", replayRes, okRes, err, aconn.pcmBytes, before)
		}
		// Different wording for the same mention tells the owner explicitly what was already relayed and quotes the new wording.
		diffRes, err := svc.HandleMentionCardAction(cb, sess.recordingID, "mnt-diff", string(recordingwire.MentionActionRelay), "A different sentence two.")
		if err != nil || diffRes == nil || diffRes.Toast == nil || diffRes.Toast.Type != "warning" {
			t.Fatalf("different wording response = (%+v, %v), want warning toast", diffRes, err)
		}
		if !strings.Contains(diffRes.Toast.Content, "Sentence one.") || !strings.Contains(diffRes.Toast.Content, "A different sentence two.") {
			t.Fatalf("different wording toast must quote both sentences, got %q", diffRes.Toast.Content)
		}
		if aconn.pcmBytes != before {
			t.Fatalf("different wording unexpectedly spoke without confirmation: %d -> %d", before, aconn.pcmBytes)
		}

		// 3. Releasing the session clears mentionCardsByID, mentionCardsByMsg, mentionActionResults, and mentionRelayedText.
		svc.releaseSlot(sess)
		svc.mu.Lock()
		cardsByID := len(svc.mentionCardsByID)
		cardsByMsg := len(svc.mentionCardsByMsg)
		actionResults := len(svc.mentionActionResults)
		relayedText := len(svc.mentionRelayedText)
		svc.mu.Unlock()
		if cardsByID != 0 || cardsByMsg != 0 || actionResults != 0 || relayedText != 0 {
			t.Fatalf("expected all mention tables cleared on releaseSlot, got id=%d msg=%d results=%d relayed=%d",
				cardsByID, cardsByMsg, actionResults, relayedText)
		}
	})
}

func TestAlreadyRelayedWarningAdvisesParsableCommandInAllLocales(t *testing.T) {
	for _, lang := range []i18n.Lang{i18n.En, i18n.ZhHans, i18n.Ja} {
		msg := i18n.T(lang, "botcard-meeting.relay_already_different_text", i18n.Args{"prev": "PREV", "next": "NEXT"})
		end := strings.LastIndex(msg, "NEXT")
		if end < 0 {
			t.Fatalf("%s: missing NEXT in %q", lang, msg)
		}
		start, q := -1, ""
		for _, open := range []string{"“", "「", "\""} {
			if i := strings.LastIndex(msg[:end], open); i > start {
				start, q = i, open
			}
		}
		if start < 0 {
			t.Fatalf("%s: missing quoted command in %q", lang, msg)
		}
		cmd := msg[start+len(q) : end+len("NEXT")]
		body, ok := parseRelayCommand(cmd)
		if !ok || body != "NEXT" {
			t.Fatalf("%s: advised command %q did not parse to NEXT (ok=%v body=%q)", lang, cmd, ok, body)
		}
	}
}

func TestMentionCardDifferentWordingWhileInFlightIsRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc, sess, host, aconn := newRelayTestEnv(t, true)
		host.speakPCM = makeSpeechPCM(24000, 2*time.Second, 1500)
		runCtx, stop := context.WithCancel(context.Background())
		defer stop()
		svc.mu.Lock()
		svc.runCtx = runCtx
		svc.mu.Unlock()
		sess.observeDownlinkPCM(makeSpeechPCM(16000, 40*time.Millisecond, 4000))

		cb := context.Background()
		first, err := svc.HandleMentionCardAction(cb, sess.recordingID, "mnt-inflight", string(recordingwire.MentionActionRelay), "Sentence one.")
		if err != nil || first == nil || first.Toast == nil || first.Toast.Type != "info" {
			t.Fatalf("first relay = (%+v, %v), want info toast", first, err)
		}
		second, err := svc.HandleMentionCardAction(cb, sess.recordingID, "mnt-inflight", string(recordingwire.MentionActionRelay), "Sentence two, different.")
		if err != nil || second == nil || second.Toast == nil || second.Toast.Type != "warning" {
			t.Fatalf("second different-wording while in-flight = (%+v, %v), want warning toast", second, err)
		}
		if !strings.Contains(second.Toast.Content, "Still relaying") || !strings.Contains(second.Toast.Content, "Sentence one.") || !strings.Contains(second.Toast.Content, "Sentence two, different.") {
			t.Fatalf("in-flight warning toast must say Still relaying and quote both sentences, got %q", second.Toast.Content)
		}
		svc.wg.Wait()
		single := len(host.speakPCM)
		if aconn.pcmBytes != single {
			t.Fatalf("expected exactly one relay spoken (%d bytes), got %d bytes", single, aconn.pcmBytes)
		}
	})
}

func TestReplyToAlertCardWithAdvisedRelayCommandExecutesNewSentence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc, sess, _, aconn := newRelayTestEnv(t, true)
		cb := context.Background()
		svc.mu.Lock()
		svc.mentionCardsByMsg = map[string]*mentionCardRecord{
			"om-alert": {msgID: "om-alert", mention: recordingwire.LiveMention{ID: "mnt-followup", RecordingID: recordingwire.ID(sess.recordingID)}},
		}
		svc.mu.Unlock()

		if _, err := svc.HandleMentionCardAction(cb, sess.recordingID, "mnt-followup", string(recordingwire.MentionActionRelay), "Ship plan B."); err != nil {
			t.Fatal(err)
		}
		svc.wg.Wait()
		firstBytes := aconn.pcmBytes
		if firstBytes == 0 {
			t.Fatal("expected first relay spoken")
		}

		// Replying to the alert card with the advised explicit relay command executes the new sentence
		// targeting the alert card's meeting instead of repeating the already-relayed warning.
		reply, handled := svc.HandleOwnerProxyDM(cb, "om-alert", "in the meeting say: Ship plan C.")
		svc.wg.Wait()
		if !handled || !strings.Contains(reply, "Spoken in the meeting") || aconn.pcmBytes <= firstBytes {
			t.Fatalf("reply with advised command = (handled=%v reply=%q bytes=%d vs %d), want spoken relay", handled, reply, aconn.pcmBytes, firstBytes)
		}
	})
}

func TestReplyToInFlightAlertCardWithAdvisedRelayCommandExecutesNewSentence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc, sess, host, aconn := newRelayTestEnv(t, true)
		host.speakPCM = makeSpeechPCM(24000, 2*time.Second, 1500)
		runCtx, stop := context.WithCancel(context.Background())
		defer stop()
		svc.mu.Lock()
		svc.runCtx = runCtx
		svc.mentionCardsByMsg = map[string]*mentionCardRecord{
			"om-alert-inflight": {msgID: "om-alert-inflight", mention: recordingwire.LiveMention{ID: "mnt-inflight-reply", RecordingID: recordingwire.ID(sess.recordingID)}},
		}
		svc.mu.Unlock()
		sess.observeDownlinkPCM(makeSpeechPCM(16000, 40*time.Millisecond, 4000))

		cb := context.Background()
		if _, err := svc.HandleMentionCardAction(cb, sess.recordingID, "mnt-inflight-reply", string(recordingwire.MentionActionRelay), "Ship plan B."); err != nil {
			t.Fatal(err)
		}
		warn, err := svc.HandleMentionCardAction(cb, sess.recordingID, "mnt-inflight-reply", string(recordingwire.MentionActionRelay), "Ship plan C.")
		if err != nil || warn == nil || warn.Toast == nil || warn.Toast.Type != "warning" {
			t.Fatalf("different wording while in-flight = (%+v, %v), want warning toast", warn, err)
		}

		// Following the warning advice by replying to the alert card while the first relay is still in flight
		// queues and speaks the second sentence after the first completes.
		reply, handled := svc.HandleOwnerProxyDM(cb, "om-alert-inflight", "in the meeting say: Ship plan C.")
		svc.wg.Wait()
		single := len(host.speakPCM)
		if !handled || aconn.pcmBytes <= single {
			t.Fatalf("in-flight reply with advised command = (handled=%v reply=%q bytes=%d single=%d), want both sentences spoken", handled, reply, aconn.pcmBytes, single)
		}
	})
}

type failWriteAudioConn struct{ relayFakeAudioConn }

func (*failWriteAudioConn) WriteBinary(context.Context, []byte) error {
	return errors.New("uplink stream broken")
}

func TestAsyncCardRelayReturnsImmediatelyAndUpdatesCard(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc, sess, host, aconn := newRelayTestEnv(t, true)
		host.speakPCM = makeSpeechPCM(24000, 6*time.Second, 1500)
		svc.SetRelayPacing(true)
		svc.mu.Lock()
		svc.runCtx = t.Context()
		svc.mu.Unlock()

		// Pre-populate card record so UpdateCard runs on completion.
		svc.OnMentionAlert(context.Background(), recordingwire.LiveMention{
			ID: "mnt-async", RecordingID: recordingwire.ID(sess.recordingID),
			Kind: recordingwire.MentionOwnerQuestion, Matched: "Alice", Text: "Alice, ETA?", AfterReady: true,
			Status: recordingwire.MentionStatusPending,
		})
		sess.observeDownlinkPCM(makeSpeechPCM(16000, 40*time.Millisecond, 4000))

		cbCtx, cbCancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
		defer cbCancel()
		start := time.Now()
		resp, err := svc.HandleMentionCardAction(cbCtx, sess.recordingID, "mnt-async", string(recordingwire.MentionActionRelay), "ETA is Friday.")
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("HandleMentionCardAction: %v", err)
		}
		if elapsed >= 2500*time.Millisecond {
			t.Fatalf("async card callback blocked for %v (>= 2.5s budget)", elapsed)
		}
		if resp == nil || resp.Toast == nil || !strings.Contains(resp.Toast.Content, "Relaying") {
			t.Fatalf("expected immediate relaying toast, got %+v", resp)
		}

		// Replaying the same card action while in flight or after completion must not relay twice.
		if _, err := svc.HandleMentionCardAction(cbCtx, sess.recordingID, "mnt-async", string(recordingwire.MentionActionRelay), "ETA is Friday."); err != nil {
			t.Fatalf("replay HandleMentionCardAction: %v", err)
		}

		// Wait for the background relay goroutine to finish on synctest's virtual clock.
		svc.wg.Wait()

		wantBytes := len(host.speakPCM)
		aconn.mu.Lock()
		gotBytes := aconn.pcmBytes
		aconn.mu.Unlock()
		if gotBytes != wantBytes {
			t.Fatalf("expected full 6s relay audio (%d bytes), got %d", wantBytes, gotBytes)
		}
		host.client.mu.Lock()
		userMsgs := append([]string(nil), host.client.userMsgs...)
		host.client.mu.Unlock()
		if len(userMsgs) < 2 || !strings.Contains(userMsgs[len(userMsgs)-1], "Spoken in the meeting") {
			t.Fatalf("expected owner DM confirmation after async relay, got %q", userMsgs)
		}
	})
}

func TestRelayOwnerGateWithholdsForOtherOwnerOrMeetingsOff(t *testing.T) {
	cases := []struct {
		name        string
		owner       string
		meetingsOff bool
	}{
		{name: "other-owner", owner: "ou-alice"},
		{name: "meetings-off", owner: "ou-owner", meetingsOff: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, sess, host, _ := newRelayTestEnv(t, true)
			sess.forOwner(tc.owner, nil)
			host.mu.Lock()
			host.meetingsOff = tc.meetingsOff
			host.mu.Unlock()
			host.client.mu.Lock()
			host.client.chatErr = errors.New("chat write denied")
			host.client.mu.Unlock()

			// 1. Mention alert card must be withheld.
			svc.OnMentionAlert(context.Background(), recordingwire.LiveMention{
				ID: "mnt-gated", RecordingID: recordingwire.ID(sess.recordingID),
				Kind: recordingwire.MentionOwnerQuestion, Matched: "Alice", Text: "Alice, update?", AfterReady: true,
			})
			// 2. Remote card update & toast DM must be withheld even if a card record already exists.
			svc.mu.Lock()
			if svc.mentionCardsByID == nil {
				svc.mentionCardsByID = map[recordingwire.MentionID]*mentionCardRecord{}
			}
			svc.mentionCardsByID["mnt-gated"] = &mentionCardRecord{
				msgID:   "om-prev",
				owner:   tc.owner,
				mention: recordingwire.LiveMention{ID: "mnt-gated", RecordingID: recordingwire.ID(sess.recordingID)},
			}
			svc.mu.Unlock()
			svc.finishMentionCardAction(context.Background(), sess.recordingID, "mnt-gated",
				recordingwire.MentionActionKeepListening, "", "", "Kept listening", true)
			// 3. Deferred voice answer owner DM fallback must be withheld.
			sess.handleDeferredVoiceAnswer(context.Background(), "Private late answer.")

			host.client.mu.Lock()
			gotMsgs := len(host.client.userMsgs)
			gotUpdates := host.client.cardUpdates
			host.client.mu.Unlock()
			if gotMsgs != 0 || gotUpdates != 0 {
				t.Fatalf("owner gate leaked messages=%d cardUpdates=%d, want 0/0", gotMsgs, gotUpdates)
			}
		})
	}
}
