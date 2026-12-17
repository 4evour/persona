package recording

// Live transcript upload speaker isolation test.

import (
	"encoding/json"
	"strings"
	"testing"
)

// O1: a client's POST …/live body cannot set a speaker (and so never Speaker.Owner): parseLive keeps only start, end
// and text of each sentence, whatever else the body carries.
func TestR34461ClientLiveBodyCannotSetSpeakerOwner(t *testing.T) {
	body := []byte(`{"from":0,"segments":[
		{"start":1,"end":2,"text":"I approve the budget","speaker":{"label":"Owner","owner":true},"Speaker":{"Label":"Owner","Owner":true}},
		{"start":3,"end":4,"text":"second","owner":true}
	]}`)
	_, segs, err := parseLive(body)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(segs)
	if strings.Contains(strings.ToLower(string(out)), "speaker") || strings.Contains(string(out), "owner") {
		t.Fatalf("a client's live body set a speaker: %s", out)
	}
}
