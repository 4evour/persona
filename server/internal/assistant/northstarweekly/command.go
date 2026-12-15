package northstarweekly

import (
	"context"
	"encoding/json"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/ownconfig"
	"github.com/nwverse/persona/server/internal/assistant/settings"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/identity"
	"github.com/nwverse/persona/server/internal/managerconf"
	"github.com/nwverse/persona/server/internal/proto"
)

const (
	dispatchSettingKey         = "agents.dispatch.tasks"
	agentArchivesKey           = "sessions.archived"
	maxSupervisionBatchMinutes = 60
)

// MarshalJSON encodes the weekly North Star report in the CLI's wire format.
func (r Report) MarshalJSON() ([]byte, error) {
	type weekWire struct {
		Start string `json:"start"`
		End   string `json:"end"`
	}
	type rowWire struct {
		ID       string `json:"id"`
		Cells    []any  `json:"cells,omitempty"`
		Snapshot any    `json:"snapshot,omitempty"`
	}
	out := struct {
		ReadingDay string     `json:"reading_day"`
		TimeZone   string     `json:"time_zone"`
		Weeks      []weekWire `json:"weeks"`
		Rows       []rowWire  `json:"rows"`
	}{
		ReadingDay: r.readingDay,
		TimeZone:   r.timeZone,
		Weeks:      make([]weekWire, len(r.weeks)),
		Rows:       make([]rowWire, len(r.rows)),
	}
	for i, w := range r.weeks {
		out.Weeks[i] = weekWire{Start: w.start, End: w.end}
	}
	for i, row := range r.rows {
		out.Rows[i] = rowWire{ID: row.id, Cells: row.cells, Snapshot: row.snapshot}
	}
	return json.Marshal(out)
}

type storedPlanTask struct {
	TodoID         string `json:"todo_id"`
	ReuseTodo      string `json:"reuse_todo"`
	ReservedTodoID string `json:"reserved_todo_id"`
	Workspace      *struct {
		Mode string `json:"mode"`
	} `json:"workspace"`
	WorkspaceResolved *struct {
		Created bool `json:"created"`
		Reused  bool `json:"reused"`
		Shared  bool `json:"shared"`
	} `json:"workspace_resolved"`
}

type dispatchTask struct {
	Session string    `json:"session"`
	Cwd     string    `json:"cwd"`
	At      time.Time `json:"at"`
}

type agentArchive struct {
	Archived bool          `json:"archived"`
	Session  proto.Session `json:"session"`
}

// Command loads the manager and hub settings and rows and builds the weekly North Star report.
func Command(ctx context.Context, manager, hub *db.DB, date, tz string, now time.Time) (Report, error) {
	var stored struct {
		Timezone string `json:"timezone"`
	}
	if _, err := manager.Setting(ctx, settings.ProfileKey, &stored); err != nil {
		return Report{}, err
	}
	loc := time.Local
	if stored.Timezone != "" {
		if l, err := time.LoadLocation(stored.Timezone); err == nil {
			loc = l
		}
	}
	if tz != "" {
		l, err := time.LoadLocation(tz)
		if err != nil {
			return Report{}, err
		}
		loc = l
	}
	in, err := NewInput(loc, date, now).Calendar()
	if err != nil {
		return Report{}, err
	}
	days, err := DailyReadouts(ctx, manager, hub, in)
	if err != nil {
		return Report{}, err
	}
	finished := make([][]string, len(in.Weeks()))
	finishedReady := true
	for i, week := range in.Weeks() {
		ids, ready, err := manager.NorthStarWeeklyFinishedTodos(ctx, week.Since(), week.Until())
		if err != nil {
			return Report{}, err
		}
		if !ready {
			finishedReady = false
			break
		}
		finished[i] = ids
	}
	plans, plansReady, err := manager.NorthStarWeeklyTaskPlans(ctx)
	if err != nil {
		return Report{}, err
	}
	own, ownErr := ownconfig.Read(managerconf.DefaultFile(identity.HomeDir()), maxSupervisionBatchMinutes)
	reviewOn, dispatchOn := false, false
	if own.Agents != nil {
		reviewOn = own.Agents.Review.On()
		dispatchOn = own.Agents.Dispatch.On()
	}
	reviews, reviewsReady, err := manager.NorthStarWeeklyAutoReviews(ctx)
	if err != nil {
		return Report{}, err
	}
	agents, agentsReady, err := manager.NorthStarWeeklyTodoAgents(ctx)
	if err != nil {
		return Report{}, err
	}
	var dispatched []dispatchTask
	if _, err := manager.Setting(ctx, dispatchSettingKey, &dispatched); err != nil {
		return Report{}, err
	}
	continuations, continuationsReady, err := manager.NorthStarWeeklyContinuations(ctx)
	if err != nil {
		return Report{}, err
	}
	archives := map[string]agentArchive{}
	if _, err := manager.Setting(ctx, agentArchivesKey, &archives); err != nil {
		return Report{}, err
	}

	in = in.Finished(finished, finishedReady).
		Plans(weeklyPlanTasks(plans), plansReady).
		Reviews(reviews, reviewsReady).
		Agents(agents, agentsReady).
		Dispatched(weeklyDispatchTimes(dispatched), dispatchOn).
		Continuations(continuations, continuationsReady).
		Archives(weeklyArchivedTimes(archives)).
		Features(reviewOn, ownErr == nil)

	return Build(ctx, manager, in, days)
}

func weeklyPlanTasks(rows []db.TaskPlanRow) []PlanTask {
	var tasks []PlanTask
	for _, raw := range rows {
		var stored []storedPlanTask
		_ = json.Unmarshal(raw.Tasks, &stored)
		for _, task := range stored {
			resolved := ""
			if task.WorkspaceResolved != nil {
				resolved = "resolved"
				switch {
				case task.WorkspaceResolved.Created:
					resolved = "created"
				case task.WorkspaceResolved.Reused:
					resolved = "reused"
				case task.WorkspaceResolved.Shared:
					resolved = "shared"
				}
			}
			mode := ""
			if task.Workspace != nil {
				mode = task.Workspace.Mode
			}
			tasks = append(tasks, NewPlanTask(task.TodoID, task.ReuseTodo, task.ReservedTodoID, mode, resolved))
		}
	}
	return tasks
}

func weeklyDispatchTimes(tasks []dispatchTask) []time.Time {
	at := make([]time.Time, len(tasks))
	for i, task := range tasks {
		at[i] = task.At
	}
	return at
}

func weeklyArchivedTimes(records map[string]agentArchive) map[string]time.Time {
	out := map[string]time.Time{}
	for id, record := range records {
		if record.Archived {
			out[id] = record.Session.UpdatedAt
		}
	}
	return out
}
