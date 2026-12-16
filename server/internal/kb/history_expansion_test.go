package kb

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connectorwire"
)

func TestHistoryListingExpansion(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		keep       bool
	}{
		{"discovered", HistoryUnlisted, true}, {"listed", "group", true}, {"whole", "dm", false},
		{"override", "group", false}, {"previously excluded", "group", false}, {"wider horizon", "group", false},
		{"missing scope", "group", false}, {"other filing", "group", false}, {"mixed", "group", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			days := 7
			sel := Defaults()
			sel.History = map[string]HistorySelection{"chat": {BackDays: &days}}
			st, e := selEngine(t, &sel)
			assets := e.HistoryAssets(func(context.Context, string, bool) bool { return true })
			p, _, err := assets.LoadPlan("chat")
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			chat := connectorwire.HistoryChat{ID: "next", Kind: tc.kind}
			list := []connectorwire.HistoryChat{{ID: "first", Kind: "dm"}}
			if tc.name == "previously excluded" {
				sel.SetItem(SelectionItem{Source: "chat", Kind: ItemChat, ID: "next"})
				list = append(list, chat)
			}
			if err := p.Regenerate(list, now); err != nil {
				t.Fatal(err)
			}
			if _, err := p.Approve(now); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(st.Dir, "history", "plan-chat.json")
			read := func() map[string]json.RawMessage {
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var record map[string]json.RawMessage
				if err := json.Unmarshal(raw, &record); err != nil {
					t.Fatal(err)
				}
				return record
			}
			before := read()
			added := []connectorwire.HistoryChat{chat}
			switch tc.name {
			case "previously excluded":
				sel.RemoveItem("chat", ItemChat, "next")
			case "override":
				sel.SetItem(SelectionItem{Source: "chat", Kind: ItemChat, ID: "next", Read: true})
			case "wider horizon":
				days++
			case "other filing":
				added[0].Source = "other"
			case "mixed":
				added = append(added, connectorwire.HistoryChat{ID: "direct", Kind: "dm"})
			case "missing scope":
				delete(before, "approved_unlisted")
				raw, err := json.Marshal(before)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, raw, 0600); err != nil {
					t.Fatal(err)
				}
			}
			p, _, err = assets.LoadPlan("chat")
			if err != nil {
				t.Fatal(err)
			}
			if err := p.Regenerate(added, now.Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			n, err := p.Review(true)
			if err != nil || (n == 0) != tc.keep {
				t.Fatalf("revoked %d, error %v", n, err)
			}
			after := read()
			if !tc.keep {
				if after["approved_at"] != nil || after["approved"] != nil || after["approved_unlisted"] != nil {
					t.Fatal("retained approval")
				}
				return
			}
			if len(after) != len(before) || string(before["approved_at"]) != string(after["approved_at"]) || string(before["approved_unlisted"]) != string(after["approved_unlisted"]) {
				t.Fatal("changed approval metadata")
			}
			for _, c := range []connectorwire.HistoryChat{list[0], chat} {
				req := assistantwire.KBHistoryRead{Source: "chat", Chat: c, Need: assets.Selection().Need("chat", c)}
				if _, err := assets.Authorize(t.Context(), req); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
