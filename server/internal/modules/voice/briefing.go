package voice

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// Per-owner post-call briefing memory (#33376): remembers when the owner's last ordinary voice call
// hung up and the state enums of active agents and pending card refs at that moment, so the next call
// opens with a 1-2 sentence summary of what finished and what got stuck since hang-up.
//
// Privacy: only a fixed owner slot key, timestamps, machine/session keys, state enums and card refs are
// persisted — never owner names, titles, message text, or links.

const (
	briefingFile      = "call_briefing.json"
	briefingVersion   = 1
	briefingOwnersMax = 16
	briefingItemsMax  = 5
	briefingOwnerKey  = "owner"
)

type briefingStore struct {
	Version int                       `json:"version"`
	Owners  map[string]briefingRecord `json:"owners"`
}

type briefingRecord struct {
	HangupAt   time.Time         `json:"hangup_at"`
	AgentSnap  map[string]string `json:"agent_snap,omitempty"`
	CardRefs   []string          `json:"card_refs,omitempty"`
	CardsKnown bool              `json:"cards_known,omitempty"`
}

type briefingMemory struct {
	mu      sync.Mutex
	path    string
	records map[string]briefingRecord
	logf    func(string, ...any)
}

func newBriefingMemory(dataDir string, logf func(string, ...any)) *briefingMemory {
	m := &briefingMemory{records: map[string]briefingRecord{}, logf: logf}
	if strings.TrimSpace(dataDir) != "" {
		m.path = filepath.Join(dataDir, briefingFile)
		m.load()
	}
	return m
}

// ownerMemoryKey returns the fixed key for this hub's owner so raw or hashable owner names never touch disk
// and renaming the owner's display name in settings does not lose briefing continuity.
func ownerMemoryKey(_ string) string {
	return briefingOwnerKey
}

func (m *briefingMemory) load() {
	if m.path == "" {
		return
	}
	b, err := os.ReadFile(m.path)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		if m.logf != nil {
			m.logf("briefing: load failed: %v", pathless(err))
		}
		return
	}
	var st briefingStore
	if json.Unmarshal(b, &st) != nil || st.Version != briefingVersion || len(st.Owners) == 0 {
		return
	}
	m.mu.Lock()
	for k, v := range st.Owners {
		if !v.HangupAt.IsZero() {
			m.records[k] = v
		}
	}
	m.mu.Unlock()
}

func (m *briefingMemory) saveLocked() {
	if m.path == "" {
		return
	}
	if len(m.records) > briefingOwnersMax {
		// Evict oldest hang-up records beyond the cap.
		type pair struct {
			k  string
			at time.Time
		}
		pairs := make([]pair, 0, len(m.records))
		for k, v := range m.records {
			pairs = append(pairs, pair{k, v.HangupAt})
		}
		slices.SortFunc(pairs, func(a, b pair) int { return a.at.Compare(b.at) })
		for _, p := range pairs[:len(pairs)-briefingOwnersMax] {
			delete(m.records, p.k)
		}
	}
	raw, err := json.Marshal(briefingStore{Version: briefingVersion, Owners: m.records})
	if err != nil {
		return
	}
	dir := filepath.Dir(m.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".call_briefing_*.tmp")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return
	}
	if err := tmp.Close(); err != nil {
		return
	}
	if err := os.Rename(tmpName, m.path); err != nil {
		return
	}
	ok = true
}

// recordHangup remembers the hang-up timestamp and non-sensitive fleet snapshot for owner.
// Pass a non-nil cards slice (including empty []proto.Interaction{}) when pending cards were read; pass nil when the
// card list could not be read so pre-existing cards are not falsely reported as new on the next call.
func (m *briefingMemory) recordHangup(owner string, at time.Time, agents []proto.Session, cards []proto.Interaction) {
	if m == nil || at.IsZero() {
		return
	}
	snap := make(map[string]string, len(agents))
	for _, a := range agents {
		if a.Assistant || a.MachineID == "" || a.SessionID == "" {
			continue
		}
		snap[a.MachineID+"/"+a.SessionID] = a.State
	}
	cardsKnown := cards != nil
	cardRefs := make([]string, 0, len(cards))
	for _, ix := range cards {
		if ix.ID != "" {
			cardRefs = append(cardRefs, ix.ID)
		}
	}
	key := ownerMemoryKey(owner)
	m.mu.Lock()
	m.records[key] = briefingRecord{
		HangupAt:   at.UTC(),
		AgentSnap:  snap,
		CardRefs:   cardRefs,
		CardsKnown: cardsKnown,
	}
	m.saveLocked()
	m.mu.Unlock()
}

// lastHangup returns the recorded hang-up record for owner, if any.
func (m *briefingMemory) lastHangup(owner string) (briefingRecord, bool) {
	if m == nil {
		return briefingRecord{}, false
	}
	key := ownerMemoryKey(owner)
	m.mu.Lock()
	rec, ok := m.records[key]
	m.mu.Unlock()
	if !ok || rec.HangupAt.IsZero() {
		return briefingRecord{}, false
	}
	return rec, true
}

// computeBriefing compares the current fleet agents and pending cards against owner's last hang-up
// and returns a compact VoiceBriefing summarizing what finished and what got stuck since then.
// Returns nil when there is no previous hang-up or nothing changed.
func (m *briefingMemory) computeBriefing(owner string, agents []proto.Session, machines map[string]string, cards []proto.Interaction, loc *time.Location) *prompts.VoiceBriefing {
	rec, ok := m.lastHangup(owner)
	if !ok {
		return nil
	}
	oldCards := make(map[string]struct{}, len(rec.CardRefs))
	for _, id := range rec.CardRefs {
		oldCards[id] = struct{}{}
	}
	newCardBySession := map[string]proto.Interaction{}
	for _, ix := range cards {
		if ix.MachineID == "" || ix.SessionID == "" {
			continue
		}
		_, existed := oldCards[ix.ID]
		isNew := ix.CreatedAt.After(rec.HangupAt) || (rec.CardsKnown && !existed)
		if isNew {
			k := ix.MachineID + "/" + ix.SessionID
			if _, has := newCardBySession[k]; !has {
				newCardBySession[k] = ix
			}
		}
	}

	var finished, stuck []prompts.VoiceBriefingItem
	for _, a := range agents {
		if a.Assistant || a.State == proto.StatusOffline {
			continue
		}
		key := a.MachineID + "/" + a.SessionID
		prev, hadPrev := rec.AgentSnap[key]
		changedAfter := a.StateSince.After(rec.HangupAt) || a.UpdatedAt.After(rec.HangupAt)
		machineName := machineDisplayName(machines, a.MachineID)
		title := clipRunes(oneLine(firstNonEmpty(a.Title, path.Base(a.Cwd))), 70)

		// Stuck: newly needs_you, new pending card, blocked work, or turn error since hang-up.
		// Sessions already in needs_you before hang-up are not re-reported on mere UpdatedAt bumps.
		ix, hasNewCard := newCardBySession[key]
		isBlocked := a.Work != nil && a.Work.Phase == "blocked"
		isErrored := strings.TrimSpace(a.TurnErrorCode) != ""
		if a.State == proto.StateNeedsYou || hasNewCard || isBlocked || isErrored {
			alreadyStuck := hadPrev && prev == proto.StateNeedsYou
			newlyStuck := hasNewCard ||
				(!alreadyStuck && (a.State == proto.StateNeedsYou || isBlocked || isErrored) && (hadPrev || changedAfter)) ||
				(alreadyStuck && isErrored && a.StateSince.After(rec.HangupAt))
			if newlyStuck && len(stuck) < briefingItemsMax {
				detail := ""
				switch {
				case hasNewCard:
					detail = briefCardSummary(ix)
				case isErrored:
					detail = a.TurnErrorCode
				case a.Work != nil && strings.TrimSpace(a.Work.Line) != "":
					detail = clipRunes(oneLine(a.Work.Line), 90)
				}
				stuck = append(stuck, prompts.VoiceBriefingItem{
					Machine: machineName,
					Title:   title,
					Detail:  detail,
				})
			}
			continue
		}

		// Finished: became unread or transitioned from working/needs_you to unread/idle since hang-up.
		becameDone := (a.State == proto.StateUnread && (changedAfter || (hadPrev && prev != proto.StateUnread))) ||
			(a.State == proto.StateIdle && hadPrev && (prev == proto.StateWorking || prev == proto.StateNeedsYou))
		if becameDone && len(finished) < briefingItemsMax {
			detail := ""
			if a.Work != nil && strings.TrimSpace(a.Work.Line) != "" {
				detail = clipRunes(oneLine(a.Work.Line), 90)
			} else if strings.TrimSpace(a.LastText) != "" {
				detail = clipRunes(oneLine(a.LastText), 90)
			}
			finished = append(finished, prompts.VoiceBriefingItem{
				Machine: machineName,
				Title:   title,
				Detail:  detail,
			})
		}
	}
	if len(finished) == 0 && len(stuck) == 0 {
		return nil
	}
	return &prompts.VoiceBriefing{
		Since:    spokenTime(rec.HangupAt, loc),
		Finished: finished,
		Stuck:    stuck,
	}
}

func machineDisplayName(machines map[string]string, id string) string {
	if name := strings.TrimSpace(machines[id]); name != "" {
		return clipRunes(oneLine(name), 40)
	}
	return clipRunes(oneLine(id), 40)
}

// briefCardSummary describes a waiting card safely without ever leaking private card text, permission commands, or paths.
func briefCardSummary(ix proto.Interaction) string {
	if ix.Private {
		return "private card on phone"
	}
	switch ix.Kind {
	case proto.IxQuestion:
		if len(ix.Questions) > 0 {
			return "question: " + clipRunes(oneLine(questionVoiceText(ix, ix.Questions[0])), 80)
		}
		return "question"
	case proto.IxPlan:
		return "plan approval on phone"
	case proto.IxPermission:
		return "permission (" + permissionKind(ix.ToolName) + ") on phone"
	case proto.IxScreen:
		return "terminal dialog on phone"
	default:
		return "waiting on phone"
	}
}
