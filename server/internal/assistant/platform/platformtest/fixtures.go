package platformtest

import (
	"encoding/json"
	"testing"
	"time"
)

// The arguments of the assistant's tools as a model sends them, by their public JSON contract, so a test still
// compiles against the code before a change, and a poll for what a test waits on.

// ParkEvidence is a source-backed park's evidence for admission tests: kind's (person_reply, merge_review,
// external_event, date), waiting on target for wake, sourceURL its source. Its receipt was sent before the test starts.
func ParkEvidence(kind, target, sourceURL, wake string) map[string]any {
	evidence := map[string]any{"kind": kind, "next_actor": "external", "target": target, "wake": wake}
	switch kind {
	case "person_reply":
		evidence["contact"] = map[string]any{"channel": "GitHub discussion", "url": "https://example.com/messages/42", "sender": "task supervisor",
			"sent_at": time.Now().Add(-time.Minute).UTC().Format(time.RFC3339), "request": "Please reply with the agreed decision.", "status": "sent"}
	case "merge_review":
		evidence["url"], evidence["ready"] = sourceURL, true
		evidence["contact"] = map[string]any{"channel": "GitHub review request", "url": "https://example.com/messages/43", "sender": "task supervisor",
			"sent_at": time.Now().Add(-time.Minute).UTC().Format(time.RFC3339), "request": "Please review and merge this ready change.", "status": "sent"}
	case "external_event", "date":
		evidence["url"] = sourceURL
	}
	return evidence
}

// ParkEvidenceArgs is a parked review's arguments whose evidence is kind's (as ParkEvidence's), waiting on a reviewer.
func ParkEvidenceArgs(kind string) map[string]any {
	e := map[string]any{"kind": kind, "next_actor": "external", "target": "reviewer-a", "wake": "The named reviewer replies in the linked thread"}
	a := map[string]any{"verdict": "parked", "reason": "The requested review is outside the Agent's control",
		"waiting_on": "someone_else", "until": "3d", "evidence": e}
	switch kind {
	case "person_reply", "merge_review":
		e["contact"] = map[string]any{"channel": "project discussion", "url": "https://example.org/messages/request-1",
			"sender": "requester-a", "sent_at": time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano),
			"request": "Please review the ready change and reply in this thread", "status": "sent"}
		if kind == "merge_review" {
			e["ready"], e["url"] = true, "https://github.com/example/project/pull/42"
		}
	case "external_event":
		a["waiting_on"] = "external_event"
		e["target"], e["url"], e["wake"] = "upstream check run 42", "https://example.org/checks/42", "The bound check run completes"
	case "date":
		a["waiting_on"], a["until"] = "date", time.Now().UTC().Add(72*time.Hour).Format(time.RFC3339Nano)
		e["target"], e["url"], e["wake"] = "the announced application window", "https://example.org/announcements/applications", "The recorded opening date arrives"
	}
	return a
}

// PlanArgs is task_plan's arguments for one task (a crash fix on the computer "box"), with overrides set on it.
func PlanArgs(t testing.TB, overrides map[string]any) json.RawMessage {
	t.Helper()
	task := map[string]any{
		"title":      "Fix login crash",
		"prompt":     "Fix the crash and add a regression test",
		"machine":    "box",
		"cwd":        "/code/app",
		"role":       "worker",
		"readonly":   false,
		"why":        "repository is on box",
		"permission": "bypassPermissions",
	}
	for k, v := range overrides {
		task[k] = v
	}
	raw, err := json.Marshal(map[string]any{"tasks": []map[string]any{task}})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// Poll is whether check holds by timeout, asking every 5ms and once more at the end; the test's end fails it.
func Poll(t testing.TB, timeout time.Duration, check func() bool) bool {
	t.Helper()
	timer := time.NewTimer(timeout)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer timer.Stop()
	defer ticker.Stop()
	for {
		if check() {
			return true
		}
		select {
		case <-t.Context().Done():
			t.Fatalf("owner-action poll: %v", t.Context().Err())
			return false
		case <-timer.C:
			return check()
		case <-ticker.C:
		}
	}
}
