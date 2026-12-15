package northstarweekly

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/northstar"
	"github.com/nwverse/persona/server/internal/db"
)

func TestNorthStarCommandReadsReadOnly(t *testing.T) {
	ctx := context.Background()
	s, _, hubDB, dsn := northStarWeeklyDB(t)
	setSettings(t, s, func(v *Settings) { v.Timezone = "Asia/Shanghai" })
	loc, err := time.LoadLocation("Asia/Shanghai")
	mustDo(t, err)
	// The hub's records of three app messages: one to the main conversation that failed to resume, one that went
	// through to the leader conversation, and one to an Agent (not read).
	ops := []struct{ id, path, state, body string }{
		{"00000000-0000-0000-0000-000000000001", "/api/v1/sessions/pc/main-chat/messages", "unknown", `{"code":"internal","detail":"claude exited: No conversation found with session ID: main-chat"}`},
		{"00000000-0000-0000-0000-000000000002", "/api/v1/sessions/pc/dot-chat/messages", "done", `{}`},
		{"00000000-0000-0000-0000-000000000003", "/api/v1/sessions/pc/worker/messages", "failed", `{"code":"offline"}`},
	}
	var latestMessageAt time.Time
	for _, op := range ops {
		target, _ := json.Marshal(map[string]string{"path": op.path, "query": ""})
		stored, _, err := hubDB.BeginClientOp(ctx, db.ClientOp{ID: op.id, DeviceID: "phone", Kind: "message", Target: target, Digest: "d"})
		mustDo(t, err)
		if stored.CreatedAt.After(latestMessageAt) {
			latestMessageAt = stored.CreatedAt
		}
		result, _ := json.Marshal(map[string]any{"status": 200, "body": []byte(op.body)})
		mustDo(t, hubDB.FinishClientOp(ctx, op.id, op.state, result))
	}
	ro, err := db.AttachReadOnly(ctx, dsn, db.ManagerSet)
	mustDo(t, err)
	t.Cleanup(ro.Close)
	roHub, err := db.AttachReadOnly(ctx, dsn, db.HubSet)
	mustDo(t, err)
	t.Cleanup(roHub.Close)
	if err := ro.PutSetting(ctx, "north-star-write-probe", 1); !refusedAsReadOnly(err) {
		t.Fatalf("the command's connection could write: %v", err)
	}
	// Postgres timestamps the messages on its own clock, which may be ahead of the test host's. The command only
	// counts records up to its supplied time, so wait until all fixture messages are inside that window.
	now := time.Now()
	if now.Before(latestMessageAt) {
		now = latestMessageAt
	}
	ns, err := northstar.CommandDay(ctx, ro, roHub, "", "", "", now)
	mustDo(t, err)
	if ns.TimeZone != loc.String() || ns.RecordingSince != nil {
		t.Fatalf("zone %s since %v", ns.TimeZone, ns.RecordingSince)
	}
	av := ns.Availability
	if av.Attempts != 2 || av.OK != 1 || av.Failed != 1 || av.ByOrigin[northstar.OriginAppOps].Attempts != 2 || av.Failures[0] != (northstar.FailureReason{Reason: "conversation_not_found", Count: 1}) {
		t.Fatalf("hub app messages: %+v %+v", av.Tally, av.Failures)
	}
	if _, err := northstar.CommandDay(ctx, ro, roHub, "tomorrow", "", "", time.Now()); err == nil {
		t.Fatal("a bad date was read")
	}
}
