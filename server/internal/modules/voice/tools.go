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
	"github.com/nwverse/persona/server/internal/recordingwire"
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

// toolLabelKeys maps voice tools to their localized progress labels shown while a tool runs.
var toolLabelKeys = map[string]string{
	"search_knowledge":  "voice-session.tool_search_knowledge",
	"kb_get":            "voice-session.tool_kb_get",
	"inbox_list":        "voice-session.tool_inbox_list",
	"todo_list":         "voice-session.tool_todo_list",
	"calendar_upcoming": "voice-session.tool_calendar_upcoming",
	"schedule_list":     "voice-session.tool_schedule_list",
	"list_agents":       "voice-session.tool_list_agents",
	"draft_reply":       "voice-session.tool_draft_reply",
	"send_to_agent":     "voice-session.tool_send_to_agent",
	"ask_persona":       "voice-session.tool_ask_persona",
	"delegate_task":     "voice-session.tool_delegate_task",
}

// toolDecls declares the named tools, in toolNames' order, then controlTools' (delegate_task, remain_silent,
// change_look and avatar_expression last). meeting: a meeting call's, whose delegate_task is described as asking the meeting
// conversation (mcp/voice/meeting_delegate_task: none of the bound call's marks, which a meeting call does not read,
// meeting.go).
func toolDecls(names []string, meeting bool, language ...string) []toolDecl {
	out := make([]toolDecl, 0, len(names))
	hasCalendar := slices.Contains(names, "calendar_upcoming")
	for _, n := range slices.Concat(allToolOrder, controlTools, []string{"delegate_task", "remain_silent", lookTool, expressionTool}) {
		if !slices.Contains(names, n) {
			continue
		}
		var t prompts.MCPTool
		switch {
		case meeting && n == "delegate_task":
			t = prompts.Tool("meeting_delegate_task", language...)
		case n == "schedule_list":
			t = prompts.VoiceScheduleListTool(hasCalendar, language...)
		default:
			t = prompts.Tool(cmp.Or(toolPrompts[n], n), language...)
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
			v.StuckCard = briefCardOf(ix)
		} else if a.TurnErrorCode != "" {
			v.Stuck = a.TurnErrorCode
		} else if a.Work != nil && a.Work.Phase == "blocked" && strings.TrimSpace(a.Work.Line) != "" {
			v.Stuck = clipRunes(oneLine(a.Work.Line), 100)
		}
		if v.Work == "" && v.Stuck == "" && v.StuckCard == nil && strings.TrimSpace(a.LastText) != "" {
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

// genericMeetingTitles are short or recurring generic meeting names that repeat across unrelated meetings and must
// never be matched by title alone without metadata confirming the same series.
var genericMeetingTitles = map[string]bool{
	"1 1": true, "1on1": true, "1 on 1": true, "one on one": true,
	"standup": true, "stand up": true, "daily": true, "daily standup": true, "daily sync": true,
	"weekly": true, "weekly sync": true, "weekly meeting": true, "sync": true,
	"check in": true, "checkin": true, "catch up": true, "catchup": true,
	"meeting": true, "call": true, "chat": true, "review": true, "retro": true, "retrospective": true,
	"planning": true, "all hands": true, "team sync": true, "team meeting": true, "staff meeting": true,
	"status": true, "status update": true, "update": true,
	"周会": true, "例会": true, "早会": true, "晨会": true, "站会": true, "日会": true, // i18n-ignore: generic calendar meeting titles
	"月会": true, "双周会": true, "复盘": true, "复盘会": true, "评审": true, "评审会": true, // i18n-ignore: generic calendar meeting titles
	"同步": true, "同步会": true, "对齐": true, "对齐会": true, "讨论": true, "讨论会": true, // i18n-ignore: generic calendar meeting titles
	"一对一": true, "会议": true, "开会": true, "定例": true, "朝会": true, "ミーティング": true, // i18n-ignore: generic calendar meeting titles
}

func isGenericMeetingTitle(norm string) bool {
	return norm == "" || runeLen(norm) <= 3 || genericMeetingTitles[norm]
}

func normalizeMeetingNo(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// sameCalendarEventSeries reports whether two calendar event IDs refer to the same event or two instances of the
// same recurring series (matching base before a trailing unix-timestamp suffix like "_1700000000").
func sameCalendarEventSeries(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	splitSeries := func(id string) (string, bool) {
		idx := strings.LastIndexByte(id, '_')
		if idx <= 0 || len(id)-idx-1 < 8 {
			return "", false
		}
		for _, r := range id[idx+1:] {
			if r < '0' || r > '9' {
				return "", false
			}
		}
		return id[:idx], true
	}
	ba, oka := splitSeries(a)
	bb, okb := splitSeries(b)
	return oka && okb && ba == bb
}

// sameRecurringSlot reports whether startedAt falls on the same weekday and within 30 minutes of evStart's time of
// day (at least 1 day earlier), indicating a prior occurrence of a recurring calendar series.
func sameRecurringSlot(startedAt, evStart time.Time) bool {
	s, e := startedAt.UTC(), evStart.UTC()
	if !s.Before(e.Add(-12 * time.Hour)) {
		return false
	}
	if s.Weekday() != e.Weekday() {
		return false
	}
	sMin := s.Hour()*60 + s.Minute()
	eMin := e.Hour()*60 + e.Minute()
	diff := sMin - eMin
	if diff < 0 {
		diff = -diff
	}
	return diff <= 30
}

// recordingMetaMatchesEvent checks a recording's metadata (server-side meeting_no match, meeting/items events/<id>
// links, calendar.title and started_at, plus legacy event_id/meeting_no) BEFORE any title fallback.
// Conflicting metadata always rejects the recording; generic short titles never match on title alone.
func recordingMetaMatchesEvent(ev larkmeetingwire.CalendarUpcomingEvent, hitName string, raw json.RawMessage, serverMeetingNoMatched bool) bool {
	if len(raw) == 0 {
		return false
	}
	var meta struct {
		EventID         larkmeetingwire.LarkCalendarEventID `json:"event_id"`
		CalendarEventID larkmeetingwire.LarkCalendarEventID `json:"calendar_event_id"`
		MeetingNo       string                              `json:"meeting_no"`
		Meeting         *recordingwire.MeetingRef           `json:"meeting"`
		ImportedMeeting *recordingwire.MeetingRef           `json:"imported_meeting"`
		Items           []string                            `json:"items"`
		Calendar        *recordingwire.RecordingCalendar    `json:"calendar"`
		StartedAt       time.Time                           `json:"started_at"`
		Name            string                              `json:"name"`
		Title           string                              `json:"title"`
	}
	if json.Unmarshal(raw, &meta) != nil {
		return false
	}
	if !meta.StartedAt.IsZero() && !ev.Start.IsZero() && !meta.StartedAt.Before(ev.Start) {
		return false
	}
	if serverMeetingNoMatched {
		return true
	}

	hasLink := false
	evNo := normalizeMeetingNo(ev.MeetingNo)
	if recNo := normalizeMeetingNo(meta.MeetingNo); recNo != "" {
		hasLink = true
		if evNo != "" {
			return recNo == evNo
		}
	}

	var eventIDs []string
	addEventID := func(id string) {
		if s := strings.TrimSpace(id); s != "" {
			eventIDs = append(eventIDs, s)
		}
	}
	addEventID(string(meta.EventID))
	addEventID(string(meta.CalendarEventID))
	if meta.Meeting != nil && meta.Meeting.Kind == recordingwire.MeetingRefEvents {
		addEventID(string(meta.Meeting.ID))
	}
	if meta.ImportedMeeting != nil && meta.ImportedMeeting.Kind == recordingwire.MeetingRefEvents {
		addEventID(string(meta.ImportedMeeting.ID))
	}
	for _, it := range meta.Items {
		if id, ok := strings.CutPrefix(strings.TrimSpace(it), "events/"); ok {
			addEventID(id)
		}
	}
	if len(eventIDs) > 0 {
		hasLink = true
		evID := strings.TrimSpace(string(ev.EventID))
		if evID == "" {
			return false
		}
		for _, id := range eventIDs {
			if sameCalendarEventSeries(id, evID) {
				return true
			}
		}
		return false
	}

	wantTitle := normalizeMeetingTitle(ev.Title)
	if meta.Calendar != nil && strings.TrimSpace(meta.Calendar.Title) != "" {
		hasLink = true
		if wantTitle == "" || normalizeMeetingTitle(meta.Calendar.Title) != wantTitle {
			return false
		}
		if isGenericMeetingTitle(wantTitle) {
			return !meta.StartedAt.IsZero() && !ev.Start.IsZero() && sameRecurringSlot(meta.StartedAt, ev.Start)
		}
		return true
	}
	if meta.Meeting != nil && strings.TrimSpace(meta.Meeting.Name) != "" {
		hasLink = true
		if wantTitle == "" || normalizeMeetingTitle(meta.Meeting.Name) != wantTitle {
			return false
		}
		if isGenericMeetingTitle(wantTitle) {
			return !meta.StartedAt.IsZero() && !ev.Start.IsZero() && sameRecurringSlot(meta.StartedAt, ev.Start)
		}
		return true
	}

	if hasLink || isGenericMeetingTitle(wantTitle) {
		return false
	}
	return normalizeMeetingTitle(meta.Name) == wantTitle ||
		normalizeMeetingTitle(meta.Title) == wantTitle ||
		normalizeMeetingTitle(hitName) == wantTitle
}

// lookupMatchingRecordingNote finds a short summary from a past recording only after reading its metadata and
// confirming it belongs to the same meeting series as ev (never matching a generic title or overriding conflicting metadata).
func lookupMatchingRecordingNote(ctx context.Context, hub *hubClient, ev larkmeetingwire.CalendarUpcomingEvent) string {
	hits, serverMeetingNoMatched, err := hub.searchKnowledgeWithMeetingNo(ctx, strings.TrimSpace(ev.Title), "recordings", ev.MeetingNo)
	if err != nil || len(hits) == 0 {
		return ""
	}
	for i := 0; i < len(hits) && i < 2; i++ {
		hit := hits[i]
		if hit.Entry.ID == "" {
			continue
		}
		d, gerr := hub.kbGet(ctx, "recordings", hit.Entry.ID)
		if gerr != nil || !recordingMetaMatchesEvent(ev, hit.Entry.Name, d.Meta, serverMeetingNoMatched) {
			continue
		}
		if s := strings.TrimSpace(hit.Entry.OneLine); s != "" {
			return clipRunes(oneLine(s), 160)
		}
		if s := recordingBriefText(d); s != "" {
			return clipRunes(oneLine(s), 160)
		}
		if s := strings.TrimSpace(searchHit(hit).Line); s != "" {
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
