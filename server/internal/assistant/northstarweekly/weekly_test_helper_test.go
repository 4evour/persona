package northstarweekly

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/nwverse/persona/server/internal/assistant/settings"
	"github.com/nwverse/persona/server/internal/assistant/todo/statestore"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/db/dbtest"
)

func TestMain(m *testing.M) { os.Exit(dbtest.Main(m)) }

var weeklyDBTemplate struct {
	sync.Mutex
	dsn string
}

const (
	workspaceNew      = "new"
	workspaceExisting = "existing"
	workspaceNone     = "none"
)

type weeklyNorthStar struct {
	ReadingDay string
	TimeZone   string
	Weeks      []northStarWeek
	Rows       []northStarRowOut
}

type northStarWeek struct {
	Start string
	End   string
	since time.Time
	until time.Time
}

type northStarRowOut struct {
	ID       string
	Cells    []any
	Snapshot any
}

type AutoReview struct {
	ID        string     `json:"id,omitempty"`
	State     string     `json:"state,omitempty"`
	StartedAt time.Time  `json:"started_at,omitzero"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`
}

type TaskWorkspace struct {
	Mode     string `json:"mode,omitempty"`
	Existing string `json:"existing,omitempty"`
}

type TaskWorkspaceResolved struct {
	Path    string `json:"path,omitempty"`
	Created bool   `json:"created,omitempty"`
	Reused  bool   `json:"reused,omitempty"`
	Shared  bool   `json:"shared,omitempty"`
}

type testPlanTask struct {
	TodoID            string                 `json:"todo_id,omitempty"`
	ReuseTodo         string                 `json:"reuse_todo,omitempty"`
	ReservedTodoID    string                 `json:"reserved_todo_id,omitempty"`
	Workspace         *TaskWorkspace         `json:"workspace,omitempty"`
	WorkspaceResolved *TaskWorkspaceResolved `json:"workspace_resolved,omitempty"`
}

type Todo struct {
	ID         string
	DoneAt     *time.Time
	DoneBy     string
	StartError string
}

type Settings struct {
	Timezone string   `json:"timezone,omitempty"`
	Main     string   `json:"main,omitempty"`
	Leaders  []string `json:"leaders,omitempty"`
}

func freshDatabases(t *testing.T) { t.Helper() }

func setSettings(t *testing.T, database *db.DB, fn func(*Settings)) {
	t.Helper()
	v := Settings{Main: "main-chat", Leaders: []string{"dot-chat"}}
	fn(&v)
	mustDo(t, database.PutSetting(context.Background(), settings.ProfileKey, v))
}

func mustDo(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func refusedAsReadOnly(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "25006"
}

func reopenedDetail(t *Todo, row db.TodoRow) map[string]any {
	at := row.UpdatedAt
	if row.ReopenedAt != nil {
		at = *row.ReopenedAt
	}
	return map[string]any{
		"todo":         t.ID,
		"done_by":      t.DoneBy,
		"judge":        false,
		"after":        at.Sub(*t.DoneAt).Seconds(),
		"was_finished": t.StartError == "" && t.DoneBy != db.DoneByCancelled,
	}
}

func northStarWeeklyDB(t *testing.T) (*db.DB, *db.DB, *db.DB, string) {
	t.Helper()
	base := os.Getenv(dbtest.Env)
	if base == "" {
		t.Skip(dbtest.Env + " not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	weeklyDBTemplate.Lock()
	if weeklyDBTemplate.dsn == "" {
		tpl, err := dbtest.Template(ctx, base)
		if err != nil {
			weeklyDBTemplate.Unlock()
			t.Fatal(err)
		}
		all, err := db.Open(ctx, tpl, db.AllSets)
		if err != nil {
			weeklyDBTemplate.Unlock()
			t.Fatal(err)
		}
		all.Close()
		weeklyDBTemplate.dsn = db.DatabaseName(tpl)
	}
	tpl := weeklyDBTemplate.dsn
	weeklyDBTemplate.Unlock()

	dsn, err := dbtest.Copy(dbtest.ForTest(ctx, t.Name()), base, tpl)
	mustDo(t, err)
	t.Cleanup(func() {
		rctx, rcancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer rcancel()
		_ = dbtest.Return(rctx, base, dsn)
	})
	manager, err := db.Open(ctx, dsn, db.ManagerSet)
	mustDo(t, err)
	manager.UseTodoState(statestore.Machine{})
	t.Cleanup(manager.Close)
	setSettings(t, manager, func(*Settings) {})
	hub, err := db.Open(ctx, dsn, db.HubSet)
	mustDo(t, err)
	t.Cleanup(hub.Close)
	return manager, manager, hub, dsn
}

func northStarWeeklyCommand(ctx context.Context, manager, hub *db.DB, date, tz string, now time.Time) (weeklyNorthStar, error) {
	report, err := Command(ctx, manager, hub, date, tz, now)
	if err != nil {
		return weeklyNorthStar{}, err
	}
	out := weeklyNorthStar{
		ReadingDay: report.ReadingDay(),
		TimeZone:   report.TimeZone(),
		Weeks:      make([]northStarWeek, len(report.Weeks())),
		Rows:       make([]northStarRowOut, len(report.Rows())),
	}
	for i, w := range report.Weeks() {
		out.Weeks[i] = northStarWeek{Start: w.Start(), End: w.End(), since: w.Since(), until: w.Until()}
	}
	for i, r := range report.Rows() {
		out.Rows[i] = northStarRowOut{ID: r.ID(), Cells: r.Cells(), Snapshot: r.Snapshot()}
	}
	return out, nil
}
