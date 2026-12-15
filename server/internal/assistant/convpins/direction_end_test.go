package convpins

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

// Ending a direction, or converting it to a pin, reads who follows up its open tasks (#32807): no body and no choice
// are the main conversation, as before the choice existed; an unknown choice ends nothing.
func TestDirectionEndOpenTasks(t *testing.T) {
	var ended, edited []string
	mux := http.NewServeMux()
	handle := func(pattern string, handler http.HandlerFunc) { mux.Handle(pattern, handler) }
	Directions[struct{}](handle, nil, func(_ context.Context, id string, keep bool) (bool, error) {
		ended = append(ended, id+map[bool]string{true: ":keep", false: ":main"}[keep])
		return true, nil
	}, nil)
	Register(handle, "assistant", func(id string) bool { return id == "chat" }, func(_ context.Context, cmd Command) (assistantwire.ConversationPinReceipt, error) {
		receipt := assistantwire.ConversationPinReceipt{ConversationID: "chat", Pinned: true, Changed: true}
		cmd.Finish(receipt, func(id string, keep bool) {
			edited = append(edited, id+map[bool]string{true: ":keep", false: ":main"}[keep])
		}, func() {})
		return receipt, nil
	})
	for _, test := range []struct {
		body, want string
		status     int
	}{
		{"", "main", 200}, {"{}", "main", 200}, {`{"open_tasks":"main"}`, "main", 200}, {`{"open_tasks":"keep"}`, "keep", 200},
		{`{"open_tasks":"later"}`, "", 400}, {"keep", "", 400},
	} {
		for _, route := range []string{"end", "end-and-pin"} {
			ended, edited = nil, nil
			req := httptest.NewRequest("POST", "/api/v1/assistant/directions/chat/"+route, strings.NewReader(test.body))
			req.Header.Set(assistantwire.RoleHeader, "full")
			answer := httptest.NewRecorder()
			mux.ServeHTTP(answer, req)
			var receipt struct {
				Ended     bool   `json:"ended"`
				OpenTasks string `json:"open_tasks"`
			}
			_ = json.Unmarshal(answer.Body.Bytes(), &receipt)
			called := append(ended, edited...)
			if answer.Code != test.status || test.status != 200 && len(called) != 0 {
				t.Fatalf("%s %q: %d %s, called %v", route, test.body, answer.Code, answer.Body, called)
			}
			if test.status == 200 && (!receipt.Ended || receipt.OpenTasks != test.want || len(called) != 1 || called[0] != "chat:"+test.want) {
				t.Errorf("%s %q: %s, called %v", route, test.body, answer.Body, called)
			}
		}
	}
	if !Capabilities(httptest.NewRequest("GET", "/api/v1/assistant", nil), false).DirectionEndOpenTasks {
		t.Error("the profile does not say the manager reads the choice")
	}
}
