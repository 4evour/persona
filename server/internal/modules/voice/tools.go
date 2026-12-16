package voice

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/nwverse/persona/server/internal/channel"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/larkmeetingwire"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/voicelint"
)

// The function tools an ordinary protocol-1 voice call may declare (live dialect with tools): what Persona knows and
// the agents on the user's machines, through the hub's API. Protocol-2 bound calls declare boundTools instead (which
// adds inbox_list, calendar_upcoming, and draft_reply). Their descriptions are prompts (prompts/mcp/voice), and so is
// what they answer (prompts/voice/tool_result.md, prompts/voice/read_result.md, prompts/voice/refused.md).
var toolNames = []string{"search_knowledge", "kb_get", "todo_list", "schedule_list", "list_agents", "send_to_agent", "ask_persona"}

// allToolOrder defines the canonical declaration order across both protocol-1 and protocol-2 tool sets.
var allToolOrder = []string{"search_knowledge", "kb_get", "inbox_list", "todo_list", "calendar_upcoming", "schedule_list", "list_agents", "draft_reply", "send_to_agent", "ask_persona"}

// readTools are the quick tools that only read (#33179, #33376): their result goes straight back to the model on its
// call, never held to the user-speech gate (gate.go: reading is not gated) nor sent to a conversation.
var readTools = []string{"search_knowledge", "kb_get", "inbox_list", "todo_list", "calendar_upcoming", "schedule_list", "list_agents"}

// draftTools create a confirmation card on the phone without sending outward (#33376); held to the user-speech gate.
var draftTools = []string{"draft_reply"}

// controlTools are the bound conversation's controls (#33179), in place of the "Status:" / "Stop:" / "Answer:" marks a
// delegation starts with (send.go, which still reads them): get_status reads its live state (not gated), stop_target
// stops its turn and answer_card answers its question (both behind the gate, as their marks are).
var controlTools = []string{"get_status", "stop_target", "answer_card"}

// boundTools are a call bound to a conversation's (protocol 2): the quick tools that only read, reply drafting
// (phone-confirmed only), the conversation's controls, and delegate_task, which hands work to that conversation
// (docs/assistant/voice.md "Sending, gates, and 409").
var boundTools = slices.Concat(readTools, draftTools, controlTools, []string{"delegate_task"})

// toolPrompts are the prompts (mcp/voice/voice_*) of the tools declared under another name: kb_get and todo_list are
// other scenes' tools too (mcp/kb, mcp/todo), and every prompt's name is reserved for extensions' MCP tools
// (extmgr), so the generic names stay off that list.
var toolPrompts = map[string]string{
	"kb_get":            "voice_kb_get",
	"inbox_list":        "voice_inbox_list",
	"todo_list":         "voice_todo_list",
	"calendar_upcoming": "voice_calendar_upcoming",
	"schedule_list":     "voice_schedule_list",
	"draft_reply":       "voice_draft_reply",
	"get_status":        "voice_get_status",
	"stop_target":       "voice_stop_target",
	"answer_card":       "voice_answer_card",
}

// toolLabels are what the app shows while a tool runs.
var toolLabels = map[string]string{
	"search_knowledge":  "查知识库",
	"kb_get":            "读知识库",
	"inbox_list":        "看收件箱",
	"todo_list":         "看待办",
	"calendar_upcoming": "看日程",
	"schedule_list":     "看提醒",
	"list_agents":       "看 Agents",
	"draft_reply":       "起草回复",
	"send_to_agent":     "发给 Agent",
	"ask_persona":       "交给 Persona",
	"delegate_task":     "交给对话",
}

// toolDecls declares the named tools, in toolNames' order, then controlTools' (delegate_task, remain_silent,
// change_look and avatar_expression last). meeting: a meeting call's, whose delegate_task is described as asking the meeting
// conversation (mcp/voice/meeting_delegate_task: none of the bound call's marks, which a meeting call does not read,
// meeting.go).
func toolDecls(names []string, meeting bool, language ...string) []toolDecl {
	out := make([]toolDecl, 0, len(names))
	for _, n := range slices.Concat(allToolOrder, controlTools, []string{"delegate_task", "remain_silent", lookTool, expressionTool}) {
		if !slices.Contains(names, n) {
			continue
		}
		t := prompts.Tool(cmp.Or(toolPrompts[n], n), language...)
		if meeting && n == "delegate_task" {
			t = prompts.Tool("meeting_delegate_task", language...)
		}
		out = append(out, toolDecl{Type: "function", Name: n, Description: t.Description, Parameters: t.InputSchema})
	}
	return out
}

// runTool runs one of the hub tools (ask_persona is the conversation's: it answers later) and returns what the model
// is told, in language l.
func runTool(ctx context.Context, hub *hubClient, l i18n.Lang, name, args string) string {
	res := prompts.VoiceToolResult{Lang: string(l), Tool: name}
	var in struct {
		Query       string `json:"query"`
		Kind        string `json:"kind"` // search_knowledge: one kind only, as kb_search takes it (recordings for meetings)
		MachineID   string `json:"machine_id"`
		SessionID   string `json:"session_id"`
		Text        string `json:"text"`
		ID          string `json:"id"`
		InboxID     string `json:"inbox_id"`
		Instruction string `json:"instruction"`
		Filter      string `json:"filter"`
		Source      string `json:"source"`
		Machine     string `json:"machine"`
		State       string `json:"state"`
	}
	if strings.TrimSpace(args) != "" && json.Unmarshal([]byte(args), &in) != nil {
		if slices.Contains([]string{"kb_get", "todo_list", "schedule_list", "inbox_list", "calendar_upcoming", "draft_reply"}, name) {
			return prompts.RenderVoiceReadResult(prompts.VoiceReadResult{Tool: name, Code: "bad_args"})
		}
		res.Code = "bad_args"
		return prompts.RenderVoiceToolResult(res)
	}
	switch name {
	case "kb_get", "todo_list", "schedule_list":
		return readTool(ctx, hub, l, name, strings.TrimSpace(in.Kind), strings.TrimSpace(in.ID), strings.TrimSpace(in.Query))
	case "inbox_list":
		return runInboxListTool(ctx, hub, strings.TrimSpace(in.Filter), strings.TrimSpace(in.Query), strings.TrimSpace(in.Source))
	case "calendar_upcoming":
		return runCalendarUpcomingTool(ctx, hub, strings.TrimSpace(in.Query))
	case "draft_reply":
		return runDraftReplyTool(ctx, hub, strings.TrimSpace(in.InboxID), strings.TrimSpace(in.Instruction), strings.TrimSpace(in.Text))
	case "search_knowledge":
		if strings.TrimSpace(in.Query) == "" {
			res.Code = "bad_args"
			break
		}
		hits, err := hub.searchKnowledge(ctx, in.Query, strings.TrimSpace(in.Kind))
		if err != nil {
			res.Code, res.Reason = "failed", hubReason(err)
			break
		}
		for i, r := range hits {
			if i == searchMost {
				break
			}
			res.Hits = append(res.Hits, searchHit(r))
		}
	case "list_agents":
		agents, machines, cards, err := fetchFleetState(ctx, hub)
		if err != nil {
			res.Code, res.Reason = "failed", hubReason(err)
			break
		}
		res.Agents = formatFleetAgents(l, agents, machines, cards, strings.TrimSpace(in.Machine), strings.TrimSpace(in.State), fleetMost)
	case "send_to_agent":
		task := clipRunes(in.Text, taskMost)
		if in.MachineID == "" || in.SessionID == "" || strings.TrimSpace(in.Text) == "" {
			res.Code = "bad_args"
			break
		}
		if channel.IsApprovalWord(answerText(in.Text)) {
			qctx, qcancel := context.WithTimeout(ctx, 5*time.Second)
			ixs, ierr := hub.interactions(qctx)
			qcancel()
			if ierr == nil && slices.ContainsFunc(ixs, func(ix proto.Interaction) bool {
				return ix.MachineID == in.MachineID && ix.SessionID == in.SessionID &&
					slices.Contains(approvalCards, ix.Kind) && requiresScreenConfirm(ix)
			}) {
				return prompts.RenderVoiceRefused(prompts.VoiceRefused{
					Lang:   string(l),
					Code:   "failed",
					Task:   task,
					Reason: i18n.T(l, "voice-session.outbound_approval_on_screen"),
					Agent:  true,
				})
			}
		}
		// As long as a send to the main conversation may take (sendTimeout): an agent that is offline is resumed first.
		sess, _ := hub.session(ctx, in.MachineID, in.SessionID)
		sctx, cancel := context.WithTimeout(ctx, sendTimeout(sess))
		err := hub.send(sctx, in.MachineID, in.SessionID, in.Text, voiceMessageID())
		cancel()
		if err != nil {
			code, reason := sendFailure(maybeSent(err))
			reason, _ = localizeVoiceHubError(l, reason)
			return prompts.RenderVoiceRefused(prompts.VoiceRefused{Lang: string(l), Code: code, Task: task, Reason: reason, Agent: true})
		}
	default:
		res.Code = "unknown_tool"
	}
	return prompts.RenderVoiceToolResult(res)
}

// oneLine is s with its runs of white space (newlines too) as one space.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

const (
	// searchMost is how many entries a search tells the model, each with at most hitLines of its lines.
	searchMost = 8
	hitLines   = 2
	// readRunes is how much of an entry kb_get tells the model; listMost how many to-dos, inbox items or follow-ups a list does.
	readRunes        = 2400
	listMost         = 10
	fleetMost        = 20
	calendarNotesMax = 3
)

// fetchFleetState concurrently fetches active agent sessions, computer display names, and pending interaction cards.
func fetchFleetState(ctx context.Context, hub *hubClient) ([]proto.Session, map[string]string, []proto.Interaction, error) {
	var wg sync.WaitGroup
	var agents []proto.Session
	var aerr error
	var mlist []proto.Machine
	var cards []proto.Interaction
	wg.Add(3)
	go func() { defer wg.Done(); agents, aerr = hub.agents(ctx) }()
	go func() { defer wg.Done(); mlist, _ = hub.machines(ctx) }()
	go func() { defer wg.Done(); cards, _ = hub.interactions(ctx) }()
	wg.Wait()
	if aerr != nil {
		return nil, nil, nil, aerr
	}
	return agents, machineNameMap(mlist), cards, nil
}

func machineNameMap(list []proto.Machine) map[string]string {
	m := make(map[string]string, len(list))
	for _, x := range list {
		if x.ID != "" && strings.TrimSpace(x.Name) != "" {
			m[x.ID] = strings.TrimSpace(x.Name)
		}
	}
	return m
}

// formatFleetAgents builds a prioritized fleet view of up to limit agent sessions across computers,
// including human-readable computer name, what each is doing, and where it is stuck.
func formatFleetAgents(l i18n.Lang, agents []proto.Session, machines map[string]string, cards []proto.Interaction, machineFilter, stateFilter string, limit int) []prompts.VoiceAgent {
	cardBySession := map[string]proto.Interaction{}
	for _, ix := range cards {
		k := ix.MachineID + "/" + ix.SessionID
		if _, exists := cardBySession[k]; !exists {
			cardBySession[k] = ix
		}
	}
	rank := map[string]int{proto.StateNeedsYou: 0, proto.StateWorking: 1, proto.StateUnread: 2, proto.StateIdle: 3}
	mf := strings.ToLower(machineFilter)
	sf := strings.ToLower(stateFilter)
	var filtered []proto.Session
	for _, a := range agents {
		if a.Assistant || a.State == proto.StatusOffline {
			continue
		}
		mname := machineDisplayName(machines, a.MachineID)
		if mf != "" && !strings.Contains(strings.ToLower(mname), mf) && !strings.Contains(strings.ToLower(a.MachineID), mf) {
			continue
		}
		if sf != "" && sf != "all" && strings.ToLower(a.State) != sf {
			continue
		}
		filtered = append(filtered, a)
	}
	slices.SortStableFunc(filtered, func(a, b proto.Session) int {
		ra, okA := rank[a.State]
		if !okA {
			ra = 4
		}
		rb, okB := rank[b.State]
		if !okB {
			rb = 4
		}
		if ra != rb {
			return ra - rb
		}
		return b.UpdatedAt.Compare(a.UpdatedAt)
	})
	out := make([]prompts.VoiceAgent, 0, min(len(filtered), limit))
	for _, a := range filtered {
		if len(out) >= limit {
			break
		}
		key := a.MachineID + "/" + a.SessionID
		v := prompts.VoiceAgent{
			ID:      key,
			Machine: machineDisplayName(machines, a.MachineID),
			Title:   clipRunes(oneLine(firstNonEmpty(a.Title, path.Base(a.Cwd))), 80),
			State:   a.State,
		}
		if atWork(&a) && a.Activity != "" {
			v.Activity = activityIn(l, a.Activity)
		}
		if a.Work != nil && strings.TrimSpace(a.Work.Line) != "" {
			v.Work = clipRunes(oneLine(a.Work.Line), 120)
		}
		if ix, hasCard := cardBySession[key]; hasCard {
			v.Stuck = briefCardSummary(ix)
		} else if a.TurnErrorCode != "" {
			v.Stuck = a.TurnErrorCode
		} else if a.Work != nil && a.Work.Phase == "blocked" && strings.TrimSpace(a.Work.Line) != "" {
			v.Stuck = clipRunes(oneLine(a.Work.Line), 100)
		}
		if v.Work == "" && v.Stuck == "" && strings.TrimSpace(a.LastText) != "" {
			v.Last = clipRunes(oneLine(a.LastText), 160)
		}
		out = append(out, v)
	}
	return out
}

// searchHit is an entry a search found as the model is told it: "kind/id name" (what kb_get takes) and its one line
// and first lines; an older hub's line, by its path.
func searchHit(r kbResult) prompts.VoiceHit {
	var lines []string
	if o := strings.TrimSpace(r.Entry.OneLine); o != "" {
		lines = append(lines, o)
	}
	for i, h := range r.Hits {
		if i == hitLines {
			break
		}
		lines = append(lines, oneLine(h.Line))
	}
	line := clipRunes(oneLine(strings.Join(lines, " / ")), 300)
	if r.Entry.ID == "" {
		path := ""
		if len(r.Hits) > 0 {
			path = r.Hits[0].Path
		}
		return prompts.VoiceHit{Path: path, Line: line}
	}
	return prompts.VoiceHit{Path: r.Entry.Kind + "/" + r.Entry.ID + " " + clipRunes(oneLine(r.Entry.Name), 80), Line: line}
}

// readTool runs one of the quick tools that only read and are answered by voice/read_result (#33179): kb_get (kind,
// id), todo_list (query: words a title has; also includes waiting cards across computers) and schedule_list.
func readTool(ctx context.Context, hub *hubClient, l i18n.Lang, name, kind, id, query string) string {
	res := prompts.VoiceReadResult{Tool: name}
	switch name {
	case "kb_get":
		if kind == "" || id == "" {
			res.Code = "bad_args"
			break
		}
		d, err := hub.kbGet(ctx, kind, id)
		var he *hubError
		switch {
		case errors.As(err, &he) && he.Status == http.StatusNotFound:
			res.Code = "not_found"
		case err != nil:
			res.Code, res.Reason = "failed", hubReason(err)
		default:
			res.Entry = &prompts.VoiceEntry{Kind: firstNonEmpty(d.Kind, kind), Title: clipRunes(oneLine(entryTitle(d, id)), 120),
				Summary: clipRunes(oneLine(d.Summary), 600), Text: clipRunes(strings.TrimSpace(d.Recent), readRunes)}
		}
	case "todo_list":
		var wg sync.WaitGroup
		var todos []todoRow
		var terr error
		var cards []proto.Interaction
		wg.Add(2)
		go func() { defer wg.Done(); todos, terr = hub.openTodos(ctx) }()
		go func() { defer wg.Done(); cards, _ = hub.interactions(ctx) }()
		wg.Wait()
		if terr != nil {
			res.Code, res.Reason = "failed", hubReason(terr)
			break
		}
		var mlist []proto.Machine
		var agents []proto.Session
		if len(cards) > 0 {
			var mwg sync.WaitGroup
			mwg.Add(2)
			go func() { defer mwg.Done(); mlist, _ = hub.machines(ctx) }()
			go func() { defer mwg.Done(); agents, _ = hub.agents(ctx) }()
			mwg.Wait()
		}
		matched := filterVoiceTodos(todos, query, listMost)
		var loc *time.Location
		if slices.ContainsFunc(matched, func(t todoRow) bool { return t.DueAt != nil && !t.DueAt.IsZero() }) {
			loc = hub.userLocation(ctx)
		}
		res.Todos = formatVoiceTodos(matched, loc)
		res.Cards = formatPendingCards(cards, machineNameMap(mlist), agents, query, listMost)
	case "schedule_list":
		list, err := hub.followups(ctx)
		if err != nil {
			res.Code, res.Reason = "failed", hubReason(err)
			break
		}
		var matched []followup
		for _, f := range list {
			if len(matched) == listMost {
				break
			}
			if t := strings.TrimSpace(f.Title); t != "" {
				f.Title = t
				matched = append(matched, f)
			}
		}
		var loc *time.Location
		if slices.ContainsFunc(matched, func(f followup) bool { return !f.At.IsZero() }) {
			loc = hub.userLocation(ctx)
		}
		for _, f := range matched {
			res.Followups = append(res.Followups, prompts.VoiceFollowup{Title: clipRunes(oneLine(f.Title), 120), At: spokenTime(f.At, loc)})
		}
	}
	return prompts.RenderVoiceReadResult(res)
}

func formatPendingCards(cards []proto.Interaction, machines map[string]string, agents []proto.Session, query string, most int) []prompts.VoicePendingCard {
	if len(cards) == 0 {
		return nil
	}
	titleBySession := make(map[string]string, len(agents))
	for _, a := range agents {
		titleBySession[a.MachineID+"/"+a.SessionID] = clipRunes(oneLine(firstNonEmpty(a.Title, path.Base(a.Cwd))), 60)
	}
	words := strings.Fields(strings.ToLower(query))
	out := make([]prompts.VoicePendingCard, 0, min(len(cards), most))
	for _, ix := range cards {
		if len(out) >= most || ix.Delegating {
			continue
		}
		c := cardOf(ix)
		mname := machineDisplayName(machines, ix.MachineID)
		agentName := titleBySession[ix.MachineID+"/"+ix.SessionID]
		if len(words) > 0 {
			hay := strings.ToLower(mname + " " + agentName + " " + c.Kind)
			if !ix.Private {
				hay += " " + strings.ToLower(c.Text)
			}
			if slices.ContainsFunc(words, func(w string) bool { return !strings.Contains(hay, w) }) {
				continue
			}
		}
		out = append(out, prompts.VoicePendingCard{
			Machine:  mname,
			Agent:    agentName,
			Category: c.Kind,
			Tool:     c.Tool,
			Question: c.Text,
		})
	}
	return out
}

func runInboxListTool(ctx context.Context, hub *hubClient, filter, query, source string) string {
	res := prompts.VoiceReadResult{Tool: "inbox_list"}
	var wg sync.WaitGroup
	var items []voiceInboxRow
	var ierr error
	var loc *time.Location
	wg.Add(2)
	go func() { defer wg.Done(); items, ierr = hub.inboxItems(ctx) }()
	go func() { defer wg.Done(); loc = hub.userLocation(ctx) }()
	wg.Wait()
	if errors.Is(ierr, errHubNeedsUpdate) {
		res.Code = "hub_update_required"
		return prompts.RenderVoiceReadResult(res)
	}
	if ierr != nil {
		res.Code, res.Reason = "failed", hubReason(ierr)
		return prompts.RenderVoiceReadResult(res)
	}
	res.Inbox = formatVoiceInbox(items, filter, query, source, listMost, loc)
	return prompts.RenderVoiceReadResult(res)
}

func formatVoiceInbox(items []voiceInboxRow, filter, query, source string, most int, loc *time.Location) []prompts.VoiceInboxItem {
	f := strings.ToLower(strings.TrimSpace(filter))
	if f == "" {
		f = "needs_you"
	}
	src := strings.ToLower(strings.TrimSpace(source))
	words := strings.Fields(strings.ToLower(query))

	urgencyRank := func(it voiceInboxRow) int {
		switch {
		case it.Urgent:
			return 0
		case it.mentioned():
			return 1
		case it.Tier == "action":
			return 2
		case it.Tier == "fyi":
			return 3
		default:
			return 4
		}
	}
	urgencyWord := func(it voiceInboxRow) string {
		switch {
		case it.Urgent:
			return "urgent"
		case it.Tier == "action":
			return "needs_you"
		case it.Tier == "fyi":
			return "fyi"
		default:
			return "open"
		}
	}

	var matched []voiceInboxRow
	for _, it := range items {
		if !it.openVisible() {
			continue
		}
		if src != "" && !strings.EqualFold(it.Source, src) && !strings.Contains(strings.ToLower(it.SourceLabel), src) {
			continue
		}
		switch f {
		case "mentions":
			if !it.mentioned() {
				continue
			}
		case "urgent":
			if !it.Urgent {
				continue
			}
		case "needs_you":
			if !it.Urgent && !it.mentioned() && it.Tier != "action" {
				continue
			}
		}
		if len(words) > 0 {
			hay := strings.ToLower(it.Title + " " + it.Sender + " " + it.Where + " " + it.Summary + " " + it.Recap + " " + it.Preview)
			if slices.ContainsFunc(words, func(w string) bool { return !strings.Contains(hay, w) }) {
				continue
			}
		}
		matched = append(matched, it)
	}
	slices.SortStableFunc(matched, func(a, b voiceInboxRow) int {
		if ra, rb := urgencyRank(a), urgencyRank(b); ra != rb {
			return ra - rb
		}
		return b.UpdatedAt.Compare(a.UpdatedAt)
	})
	out := make([]prompts.VoiceInboxItem, 0, min(len(matched), most))
	for _, it := range matched {
		if len(out) >= most {
			break
		}
		summary := firstNonEmpty(it.Summary, it.Recap, it.Preview)
		out = append(out, prompts.VoiceInboxItem{
			Ref:       string(it.ID),
			Source:    firstNonEmpty(it.SourceLabel, it.Source),
			Urgency:   urgencyWord(it),
			Sender:    clipRunes(oneLine(it.Sender), 40),
			Where:     clipRunes(oneLine(it.Where), 50),
			Title:     clipRunes(oneLine(it.Title), 70),
			Summary:   clipRunes(oneLine(summary), 160),
			At:        spokenTime(it.UpdatedAt, loc),
			Mentioned: it.mentioned(),
			HasDraft:  it.Suggestion != nil && strings.TrimSpace(it.Suggestion.Text) != "",
		})
	}
	return out
}

func runCalendarUpcomingTool(ctx context.Context, hub *hubClient, query string) string {
	res := prompts.VoiceReadResult{Tool: "calendar_upcoming"}
	var wg sync.WaitGroup
	var cal larkmeetingwire.CalendarUpcomingEvents
	var cerr error
	var loc *time.Location
	wg.Add(2)
	go func() { defer wg.Done(); cal, cerr = hub.upcomingCalendar(ctx) }()
	go func() { defer wg.Done(); loc = hub.userLocation(ctx) }()
	wg.Wait()
	if cerr != nil {
		var he *hubError
		if errors.As(cerr, &he) && (he.Status == http.StatusConflict || he.Status == http.StatusNotFound) {
			res.CalendarAccess = string(larkmeetingwire.LarkCalendarAccessUnavailable)
			return prompts.RenderVoiceReadResult(res)
		}
		res.Code, res.Reason = "failed", hubReason(cerr)
		return prompts.RenderVoiceReadResult(res)
	}
	res.CalendarAccess = string(cal.Calendar)
	if cal.Calendar != larkmeetingwire.LarkCalendarAccessReady {
		return prompts.RenderVoiceReadResult(res)
	}
	words := strings.Fields(strings.ToLower(query))
	events := make([]larkmeetingwire.CalendarUpcomingEvent, 0, len(cal.Events))
	for _, ev := range cal.Events {
		if len(words) > 0 {
			if ev.Private {
				continue // never let a keyword search probe a private event's title, location or attendees
			}
			hay := strings.ToLower(ev.Title + " " + ev.Location + " " + ev.OrganizerName + " " + strings.Join(ev.Attendees, " "))
			if slices.ContainsFunc(words, func(w string) bool { return !strings.Contains(hay, w) }) {
				continue
			}
		}
		events = append(events, ev)
		if len(events) >= listMost {
			break
		}
	}
	// Look up notes from a past recording for the top non-private upcoming meetings only when the recording
	// can be verified to match the same meeting (matching event_id, meeting_no, or normalized title).
	notes := make([]string, len(events))
	noteN := min(len(events), calendarNotesMax)
	if noteN > 0 {
		nctx, ncancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		var nwg sync.WaitGroup
		for i := range noteN {
			if events[i].Private || strings.TrimSpace(events[i].Title) == "" {
				continue
			}
			nwg.Add(1)
			go func(idx int, ev larkmeetingwire.CalendarUpcomingEvent) {
				defer nwg.Done()
				notes[idx] = lookupMatchingRecordingNote(nctx, hub, ev)
			}(i, events[i])
		}
		nwg.Wait()
		ncancel()
	}
	for i, ev := range events {
		endStr := ""
		if !ev.End.IsZero() {
			if loc != nil {
				endStr = ev.End.In(loc).Format("15:04")
			} else {
				endStr = ev.End.UTC().Format("15:04 UTC")
			}
		}
		if ev.Private {
			res.Events = append(res.Events, prompts.VoiceCalendarEvent{
				Start:      spokenTime(ev.Start, loc),
				End:        endStr,
				InProgress: ev.InProgress,
				Private:    true,
			})
			continue
		}
		res.Events = append(res.Events, prompts.VoiceCalendarEvent{
			Title:       clipRunes(oneLine(ev.Title), 80),
			Start:       spokenTime(ev.Start, loc),
			End:         endStr,
			Location:    clipRunes(oneLine(ev.Location), 60),
			Organizer:   clipRunes(oneLine(ev.OrganizerName), 40),
			Attendees:   clipList(ev.Attendees, 8, 32),
			HasVideo:    ev.HasVideo,
			InProgress:  ev.InProgress,
			LastSummary: notes[i],
		})
	}
	return prompts.RenderVoiceReadResult(res)
}

// normalizeMeetingTitle reduces a meeting or recording title to lowercase alphanumeric/letter tokens separated by
// single spaces so minor punctuation/case differences match without matching unrelated meetings.
func normalizeMeetingTitle(s string) string {
	var b strings.Builder
	inSpace := true
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			inSpace = false
		} else if !inSpace {
			b.WriteByte(' ')
			inSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

// recordingMetaMatchesEvent checks whether a recording's meta.json identifies the same calendar meeting as ev
// (by event_id, calendar_event_id, meeting_no, or normalized title).
func recordingMetaMatchesEvent(ev larkmeetingwire.CalendarUpcomingEvent, raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var meta struct {
		EventID         larkmeetingwire.LarkCalendarEventID `json:"event_id"`
		CalendarEventID larkmeetingwire.LarkCalendarEventID `json:"calendar_event_id"`
		MeetingNo       string                              `json:"meeting_no"`
		Name            string                              `json:"name"`
		Title           string                              `json:"title"`
	}
	if json.Unmarshal(raw, &meta) != nil {
		return false
	}
	if evID := strings.TrimSpace(string(ev.EventID)); evID != "" &&
		(strings.TrimSpace(string(meta.EventID)) == evID || strings.TrimSpace(string(meta.CalendarEventID)) == evID) {
		return true
	}
	if evNo := strings.TrimSpace(ev.MeetingNo); evNo != "" && strings.TrimSpace(meta.MeetingNo) == evNo {
		return true
	}
	wantTitle := normalizeMeetingTitle(ev.Title)
	if wantTitle == "" {
		return false
	}
	return normalizeMeetingTitle(meta.Name) == wantTitle || normalizeMeetingTitle(meta.Title) == wantTitle
}

// lookupMatchingRecordingNote finds a short summary from a past recording only when the recording can be confirmed
// to belong to the same meeting as ev (matching event_id, meeting_no, or exact normalized title).
func lookupMatchingRecordingNote(ctx context.Context, hub *hubClient, ev larkmeetingwire.CalendarUpcomingEvent) string {
	hits, err := hub.searchKnowledge(ctx, strings.TrimSpace(ev.Title), "recordings")
	if err != nil || len(hits) == 0 {
		return ""
	}
	wantTitle := normalizeMeetingTitle(ev.Title)
	// First check exact normalized title match on search hits (zero extra HTTP calls).
	for _, hit := range hits {
		if wantTitle != "" && normalizeMeetingTitle(hit.Entry.Name) == wantTitle {
			if s := strings.TrimSpace(hit.Entry.OneLine); s != "" {
				return clipRunes(oneLine(s), 160)
			}
			if hit.Entry.ID != "" {
				if d, gerr := hub.kbGet(ctx, "recordings", hit.Entry.ID); gerr == nil {
					if s := recordingBriefText(d); s != "" {
						return clipRunes(oneLine(s), 160)
					}
				}
			}
			if s := strings.TrimSpace(searchHit(hit).Line); s != "" {
				return clipRunes(oneLine(s), 160)
			}
			return ""
		}
	}
	// Otherwise, inspect metadata on at most the top 2 hits only when ev carries an event_id or meeting_no.
	if ev.EventID == "" && ev.MeetingNo == "" {
		return ""
	}
	for i := 0; i < len(hits) && i < 2; i++ {
		hit := hits[i]
		if hit.Entry.ID == "" {
			continue
		}
		d, gerr := hub.kbGet(ctx, "recordings", hit.Entry.ID)
		if gerr != nil || !recordingMetaMatchesEvent(ev, d.Meta) {
			continue
		}
		if s := strings.TrimSpace(hit.Entry.OneLine); s != "" {
			return clipRunes(oneLine(s), 160)
		}
		if s := recordingBriefText(d); s != "" {
			return clipRunes(oneLine(s), 160)
		}
		return ""
	}
	return ""
}

func clipList(items []string, most, maxRunes int) []string {
	if len(items) == 0 {
		return nil
	}
	out := make([]string, 0, min(len(items), most))
	for _, s := range items {
		if len(out) >= most {
			break
		}
		if v := clipRunes(oneLine(s), maxRunes); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// recordingBriefText returns a concise speakable snippet from a recording entry (preferring its
// summary or structured minutes summary/decisions, else skipping Markdown headings/metadata lines).
func recordingBriefText(d kbEntry) string {
	if s := strings.TrimSpace(d.Summary); s != "" {
		return s
	}
	if d.Minutes != nil {
		if s := strings.TrimSpace(d.Minutes.Summary); s != "" {
			return s
		}
		var decs []string
		for _, dec := range d.Minutes.Decisions {
			if t := strings.TrimSpace(dec.Text); t != "" {
				decs = append(decs, t)
				if len(decs) == 2 {
					break
				}
			}
		}
		if len(decs) > 0 {
			return strings.Join(decs, "; ")
		}
	}
	var kept []string
	for _, raw := range strings.Split(d.Recent, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "{") {
			continue
		}
		kept = append(kept, line)
		if len(kept) == 2 {
			break
		}
	}
	return strings.Join(kept, " ")
}

func runDraftReplyTool(ctx context.Context, hub *hubClient, inboxRef, instruction, text string) string {
	res := prompts.VoiceReadResult{Tool: "draft_reply"}
	if inboxRef == "" || (instruction == "" && text == "") {
		res.Code = "bad_args"
		return prompts.RenderVoiceReadResult(res)
	}
	// Look up the item first through the AI-visible inbox list so recipient/where and visibility rules match main chat.
	// If the hub is too old to confirm ai_visible filtering, fail closed before calling /draft.
	var recipient, where, original string
	items, ierr := hub.inboxItems(ctx)
	if errors.Is(ierr, errHubNeedsUpdate) {
		res.Code = "hub_update_required"
		return prompts.RenderVoiceReadResult(res)
	}
	if ierr == nil {
		for _, it := range items {
			if string(it.ID) == inboxRef {
				recipient = clipRunes(oneLine(firstNonEmpty(it.Sender, it.Title)), 60)
				where = clipRunes(oneLine(firstNonEmpty(it.Where, it.SourceLabel, it.Source)), 60)
				original = firstNonEmpty(it.Summary, it.Preview, it.Title)
				break
			}
		}
	}
	ans, err := hub.draftInboxReply(ctx, inboxRef, instruction, text)
	var he *hubError
	switch {
	case errors.As(err, &he) && he.Status == http.StatusNotFound:
		res.Code = "not_found"
		return prompts.RenderVoiceReadResult(res)
	case err != nil:
		res.Code, res.Reason = "failed", hubReason(err)
		return prompts.RenderVoiceReadResult(res)
	case ans.SuggestionVersion <= 0:
		res.Code = "no_card"
		return prompts.RenderVoiceReadResult(res)
	}
	var warnings []string
	if original != "" {
		report := voicelint.LintMessage(ans.Text,
			voicelint.WithSource(strings.TrimSpace(original+"\n"+instruction)),
			voicelint.WithSourceOnlyFacts(),
			voicelint.WithHardBlocksOnly(),
		)
		for _, hb := range report.HardBlocks {
			if m := strings.TrimSpace(hb.Msg); m != "" {
				warnings = append(warnings, clipRunes(oneLine(m), 100))
			}
		}
	}
	res.Draft = &prompts.VoiceDraftResult{
		Ref:       inboxRef,
		Recipient: recipient,
		Where:     where,
		Draft:     clipRunes(oneLine(ans.Text), 400),
		Warnings:  warnings,
		Version:   ans.SuggestionVersion,
	}
	return prompts.RenderVoiceReadResult(res)
}

// entryTitle is what an entry is called: its meta's name or title, else its id.
func entryTitle(d kbEntry, id string) string {
	var meta struct {
		Name  string `json:"name"`
		Title string `json:"title"`
	}
	_ = json.Unmarshal(d.Meta, &meta)
	return firstNonEmpty(meta.Name, meta.Title, d.ID, id)
}

// voiceTodos are at most most of todos (open, newest first) whose title has every word of query ("" all), as the
// voice model is told them, with due times formatted in loc (the owner's time zone, or explicit UTC when nil).
func voiceTodos(todos []todoRow, query string, most int, loc *time.Location) []prompts.VoiceTodo {
	return formatVoiceTodos(filterVoiceTodos(todos, query, most), loc)
}

func filterVoiceTodos(todos []todoRow, query string, most int) []todoRow {
	words := strings.Fields(strings.ToLower(query))
	var out []todoRow
	for _, t := range todos {
		if len(out) == most {
			break
		}
		title := strings.ToLower(t.Title)
		if slices.ContainsFunc(words, func(w string) bool { return !strings.Contains(title, w) }) {
			continue
		}
		out = append(out, t)
	}
	return out
}

func formatVoiceTodos(todos []todoRow, loc *time.Location) []prompts.VoiceTodo {
	var out []prompts.VoiceTodo
	for _, t := range todos {
		v := prompts.VoiceTodo{Title: clipRunes(oneLine(t.Title), 80)}
		if t.Ask != nil {
			v.State = "waiting"
		}
		if t.DueAt != nil {
			v.Due = spokenTime(*t.DueAt, loc)
		}
		out = append(out, v)
	}
	return out
}

// spokenTime is a time as the model is told it in the owner's time zone ("" for none): it says it the way people do.
// When the owner's zone is unknown (loc == nil), it formats in UTC and says so rather than reading the machine's clock.
func spokenTime(t time.Time, loc *time.Location) string {
	if t.IsZero() {
		return ""
	}
	if loc == nil {
		return t.UTC().Format("Mon 2006-01-02 15:04 UTC")
	}
	return t.In(loc).Format("Mon 2006-01-02 15:04")
}
