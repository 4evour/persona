package voice

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// voice_output, vc_url and vc_key as the settings form gives them (docs/assistant/voice.md "Voice conversion"):
// without voice_output a call's voice is what it was (TTS with tts_url, the realtime voice without); a choice whose
// address is missing or bad plays the realtime voice with a warning.
func TestVoiceOutputSettings(t *testing.T) {
	for _, tc := range []struct {
		name, form string
		want       string
		warnings   []string
	}{
		{"no tts_url: the realtime voice, as before", `{}`, VoiceOutputOriginal, nil},
		{"tts_url: TTS, as before", `{"tts_url":"https://tts.example.com"}`, VoiceOutputTTS, nil},
		{"original over tts_url", `{"voice_output":"original","tts_url":"https://tts.example.com"}`, VoiceOutputOriginal, nil},
		{"tts", `{"voice_output":"tts","tts_url":"https://tts.example.com"}`, VoiceOutputTTS, nil},
		{"tts without tts_url", `{"voice_output":"tts"}`, VoiceOutputOriginal, []string{WarnVoiceOutputNoTTS}},
		{"convert", `{"voice_output":"convert","vc_url":"https://vc.example.com"}`, VoiceOutputConvert, nil},
		{"convert over tts_url", `{"voice_output":"convert","vc_url":"http://127.0.0.1:9880/v1/audio/convert","tts_url":"https://tts.example.com"}`, VoiceOutputConvert, nil},
		{"convert without vc_url", `{"voice_output":"convert","tts_url":"https://tts.example.com"}`, VoiceOutputOriginal, []string{WarnVoiceOutputNoVC}},
		{"convert with a bad vc_url", `{"voice_output":"convert","vc_url":"wss://vc.example.com"}`, VoiceOutputOriginal, []string{WarnVCURL, WarnVoiceOutputNoVC}},
		{"vc_url alone: unchanged", `{"vc_url":"https://vc.example.com","tts_url":"https://tts.example.com"}`, VoiceOutputTTS, nil},
		{"an unknown mode: automatic", `{"voice_output":"loud","tts_url":"https://tts.example.com"}`, VoiceOutputTTS, []string{WarnVoiceOutput}},
		{"a bad realtime voice for conversion", `{"voice_output":"convert","vc_url":"https://vc.example.com","vc_source_voice":"a b"}`, VoiceOutputConvert, []string{WarnVCSourceVoice}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var form map[string]any
			if err := json.Unmarshal([]byte(tc.form), &form); err != nil {
				t.Fatal(err)
			}
			form["url"] = "wss://live.example.com/v1/live"
			raw, _ := json.Marshal(form)
			c, err := Merge(Sources{Form: raw, Key: "k", TTSKey: "tk", VCKey: "vk"})
			if err != nil {
				t.Fatal(err)
			}
			if got := c.CallVoiceOutput(); got != tc.want {
				t.Fatalf("CallVoiceOutput %q, want %q", got, tc.want)
			}
			var warned []string
			for _, w := range c.Warnings {
				if slices.Contains([]string{WarnVCURL, WarnVCSourceVoice, WarnVoiceOutput, WarnVoiceOutputNoTTS, WarnVoiceOutputNoVC}, w) {
					warned = append(warned, w)
				}
			}
			if !slices.Equal(warned, tc.warnings) {
				t.Fatalf("warnings %v, want %v", warned, tc.warnings)
			}
		})
	}
}

// vc_key goes with the settings form's vc_url only, as tts_key with tts_url: never from JSON, never with a vc_url of
// hub.json's, dropped with a vc_url that is not valid; and only to the converter.
func TestVCKeyIsTheFormsAddressOnly(t *testing.T) {
	c, err := Merge(Sources{Form: json.RawMessage(`{"vc_url":"https://vc.example.com/base/","vc_key":"in the form"}`), VCKey: " vk "})
	if err != nil {
		t.Fatal(err)
	}
	vc := c.VC()
	if !vc.Configured() || vc.Key() != "vk" || vc.ConvertURL() != "wss://vc.example.com/base/v1/audio/convert" ||
		vc.VoicesURL() != "https://vc.example.com/base/v1/audio/convert/voices" {
		t.Fatalf("vc: %+v", vc)
	}
	if b, _ := json.Marshal(c); strings.Contains(string(b), `"vk"`) || strings.Contains(string(b), "in the form") {
		t.Fatalf("the key is in the config's JSON: %s", b)
	}
	hub, err := Merge(Sources{HubJSON: json.RawMessage(`{"providers":[{"id":"rt","url":"wss://live.example.com/v1/live","key":"k"}],"vc_url":"https://vc.example.com"}`), VCKey: "vk"})
	if err != nil {
		t.Fatal(err)
	}
	if !hub.VC().Configured() || hub.VC().Key() != "" {
		t.Fatalf("hub.json's vc_url took the form's key: %+v", hub.VC())
	}
	bad, err := Merge(Sources{Form: json.RawMessage(`{"vc_url":"https://user:pass@vc.example.com"}`), VCKey: "vk"})
	if err != nil {
		t.Fatal(err)
	}
	if bad.VC().Configured() || bad.VCKey != "" || !slices.Contains(bad.Warnings, WarnVCURL) {
		t.Fatalf("a bad vc_url: %+v %v", bad.VC(), bad.Warnings)
	}
}

func TestDeriveVCURLs(t *testing.T) {
	for raw, want := range map[string][2]string{
		"http://127.0.0.1:9880":                   {"ws://127.0.0.1:9880/v1/audio/convert", "http://127.0.0.1:9880/v1/audio/convert/voices"},
		"https://vc.example.com/prefix/":          {"wss://vc.example.com/prefix/v1/audio/convert", "https://vc.example.com/prefix/v1/audio/convert/voices"},
		"https://vc.example.com/v1/audio/convert": {"wss://vc.example.com/v1/audio/convert", "https://vc.example.com/v1/audio/convert/voices"},
		" HTTPS://[::1]:8000 ":                    {"wss://[::1]:8000/v1/audio/convert", "https://[::1]:8000/v1/audio/convert/voices"},
	} {
		conv, voices, ok := DeriveVCURLs(raw)
		if !ok || conv != want[0] || voices != want[1] {
			t.Errorf("%q: %q %q %v", raw, conv, voices, ok)
		}
	}
	for _, raw := range []string{"", "vc.example.com", "wss://vc.example.com", "ftp://vc.example.com", "https://user:pw@vc.example.com",
		"https://vc.example.com?x=1", "https://vc.example.com/#f", "https://vc.example.com:0", "https://vc example.com"} {
		if _, _, ok := DeriveVCURLs(raw); ok {
			t.Errorf("%q was taken", raw)
		}
	}
}

// The call voice follows the TTS a call's provider resolves (Config.TTSFor, #34189): a provider's own tts_url makes
// TTS available on it alone, external_tts false keeps a provider on its own voice with a global tts_url, and
// voice_output still decides between them; a pipeline provider speaks through its TTS and is never converted.
func TestVoiceOutputFollowsTheProvidersTTS(t *testing.T) {
	off := false
	for _, tc := range []struct {
		name, mode, globalTTS string
		p                     Provider
		want, any             string // for p, and for no provider in particular
		warned                bool   // voice_output_no_tts
	}{
		{"its own tts_url, unset", "", "", Provider{TTSURL: "https://tts.example.com"}, VoiceOutputTTS, VoiceOutputOriginal, false},
		{"its own tts_url, tts", VoiceOutputTTS, "", Provider{TTSURL: "https://tts.example.com"}, VoiceOutputTTS, VoiceOutputOriginal, false},
		{"its own tts_url, original", VoiceOutputOriginal, "", Provider{TTSURL: "https://tts.example.com"}, VoiceOutputOriginal, VoiceOutputOriginal, false},
		{"external_tts false, unset", "", "https://tts.example.com", Provider{ExternalTTS: &off}, VoiceOutputOriginal, VoiceOutputTTS, false},
		{"external_tts false, tts", VoiceOutputTTS, "https://tts.example.com", Provider{ExternalTTS: &off}, VoiceOutputOriginal, VoiceOutputTTS, false},
		{"external_tts false, convert", VoiceOutputConvert, "https://tts.example.com", Provider{ExternalTTS: &off}, VoiceOutputConvert, VoiceOutputConvert, false},
		{"no TTS anywhere, tts", VoiceOutputTTS, "", Provider{}, VoiceOutputOriginal, VoiceOutputOriginal, true},
		{"a pipeline with its own tts_url, convert", VoiceOutputConvert, "", Provider{Dialect: DialectPipeline, TTSURL: "https://tts.example.com"}, VoiceOutputTTS, VoiceOutputConvert, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := tc.p
			p.ID, p.URL = "p", "wss://live.example.com/v1/live"
			cfg := Config{Providers: []Provider{p}, TTSURL: tc.globalTTS, VoiceOutput: tc.mode, VCURL: "https://vc.example.com"}
			cfg.validateTTS()
			cfg.validateVC()
			if got := cfg.CallVoiceOutputFor(&cfg.Providers[0]); got != tc.want {
				t.Fatalf("for the provider: %q, want %q", got, tc.want)
			}
			if got := cfg.CallVoiceOutput(); got != tc.any {
				t.Fatalf("for no provider in particular: %q, want %q", got, tc.any)
			}
			if got := slices.Contains(cfg.Warnings, WarnVoiceOutputNoTTS); got != tc.warned {
				t.Fatalf("voice_output_no_tts warned %v, want %v (%v)", got, tc.warned, cfg.Warnings)
			}
		})
	}
}

// Choosing a call's voice never reads its provider's credential (TTSFor does, for a provider's own tts_url, #34255):
// with a key file that cannot be read, a provider's own TTS is still the call voice when voice_output is unset (the
// call's start then fails on the credential, as its upstream's would), and with original or convert it is never read.
func TestCallVoiceOutputReadsNoCredential(t *testing.T) {
	for mode, want := range map[string]string{"": VoiceOutputTTS, VoiceOutputOriginal: VoiceOutputOriginal, VoiceOutputConvert: VoiceOutputConvert} {
		p := Provider{ID: "p", URL: "wss://live.example.com/v1/live", TTSURL: "https://tts.example.com", KeyFile: "/nonexistent/key"}
		cfg := Config{Providers: []Provider{p}, VoiceOutput: mode, VCURL: "https://vc.example.com"}
		cfg.validateTTS()
		cfg.validateVC()
		if got := cfg.CallVoiceOutputFor(&cfg.Providers[0]); got != want {
			t.Fatalf("voice_output %q: %q, want %q", mode, got, want)
		}
		if slices.Contains(cfg.Warnings, WarnVoiceOutputNoTTS) {
			t.Fatalf("voice_output %q: warned no TTS for a provider with its own tts_url", mode)
		}
	}
	p := Provider{ID: "p", TTSURL: "https://tts.example.com", KeyFile: "/nonexistent/key"}
	if _, err := (&Config{}).TTSFor(t.Context(), &p); err == nil {
		t.Fatal("TTSFor read no credential: the test does not test what it says")
	}
}
