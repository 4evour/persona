package kb

import (
	"slices"
	"testing"
	"time"
)

func TestApplyUserPreservesSensitiveCategories(t *testing.T) {
	st, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &Engine{Store: st}
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)

	// 1. Project update records SensitiveCategories in the dedicated add-only field without polluting user Tags,
	// and subsequent user tag edits cannot erase or overwrite SensitiveCategories.
	if _, err := e.ApplyUser(KindProject, "atlas", UserUpdate{
		Update: Update{Name: "Atlas", Tags: []string{"infra", "routing"}},
	}); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	if _, err := e.ApplyUser(KindProject, "atlas", UserUpdate{
		Update:              Update{Log: "Personal note logged"},
		SensitiveCategories: []string{"finance", "ignored-unknown", "FINANCE"},
	}); err != nil {
		t.Fatalf("update project with sensitive category: %v", err)
	}
	pr, ok := e.Store.Project("atlas")
	if !ok {
		t.Fatal("project atlas missing")
	}
	if !slices.Equal(pr.SensitiveCategories, []string{"finance"}) {
		t.Fatalf("project SensitiveCategories = %v, want [finance]", pr.SensitiveCategories)
	}
	if slices.Contains(pr.Tags, "finance") || slices.Contains(pr.Tags, "ignored-unknown") {
		t.Fatalf("project user Tags unexpectedly polluted by sensitive categories: %v", pr.Tags)
	}
	if got := Tagged(e.List(KindProject, ""), "finance"); len(got) != 0 {
		t.Fatalf("tag filter finance unexpectedly enumerated sensitive project: %+v", got)
	}
	// Replace user Tags with a completely different set (and then empty slice): SensitiveCategories must survive.
	if _, err := e.ApplyUser(KindProject, "atlas", UserUpdate{
		Update: Update{Tags: []string{"platform"}},
	}); err != nil {
		t.Fatalf("replace project tags: %v", err)
	}
	pr, _ = e.Store.Project("atlas")
	if !slices.Equal(pr.Tags, []string{"platform"}) || !slices.Equal(pr.SensitiveCategories, []string{"finance"}) {
		t.Fatalf("after tag replace: Tags=%v SensitiveCategories=%v", pr.Tags, pr.SensitiveCategories)
	}
	if sens, cat, exists := e.EntitySensitivity(KindProject, "atlas"); !exists || !sens || cat != "finance" {
		t.Fatalf("EntitySensitivity(project/atlas) = (%v, %q, %v), want (true, finance, true)", sens, cat, exists)
	}
	if sens, cat, ok := e.EntitySensitivityFromRel("projects/atlas/timeline.md"); !ok || !sens || cat != "finance" {
		t.Fatalf("EntitySensitivityFromRel(projects/atlas/timeline.md) = (%v, %q, %v), want (true, finance, true)", sens, cat, ok)
	}

	// 2. Three-step monotonic doc transition: health -> finance (clears Category) -> finance again (must stay empty!).
	if _, err := e.PutUserDoc(DocWrite{
		ID:    "annual-notes",
		Title: "Annual Notes",
		Body:  "General overview",
		Tags:  []string{"archive"},
	}, now); err != nil {
		t.Fatalf("seed doc: %v", err)
	}
	if _, err := e.ApplyUser(KindDoc, "annual-notes", UserUpdate{
		Update:              Update{Note: "Step 1 checkup note"},
		SensitiveCategories: []string{"health"},
	}); err != nil {
		t.Fatalf("step 1 doc health: %v", err)
	}
	doc, _ := e.Store.Item(KindDoc, "annual-notes")
	if !doc.Sensitive || doc.Category != "health" || !slices.Equal(doc.SensitiveCategories, []string{"health"}) {
		t.Fatalf("step 1 doc = (Sensitive=%v, Category=%q, SensitiveCategories=%v)", doc.Sensitive, doc.Category, doc.SensitiveCategories)
	}
	if slices.Contains(doc.Tags, "health") {
		t.Fatalf("doc user Tags unexpectedly polluted: %v", doc.Tags)
	}
	if _, err := e.ApplyUser(KindDoc, "annual-notes", UserUpdate{
		Update:              Update{Note: "Step 2 personal budget note"},
		SensitiveCategories: []string{"finance"},
	}); err != nil {
		t.Fatalf("step 2 doc finance: %v", err)
	}
	doc, _ = e.Store.Item(KindDoc, "annual-notes")
	if !doc.Sensitive || doc.Category != "" || !slices.Equal(doc.SensitiveCategories, []string{"finance", "health"}) {
		t.Fatalf("step 2 doc = (Sensitive=%v, Category=%q, SensitiveCategories=%v)", doc.Sensitive, doc.Category, doc.SensitiveCategories)
	}
	if _, err := e.ApplyUser(KindDoc, "annual-notes", UserUpdate{
		Update:              Update{Note: "Step 3 another finance note"},
		SensitiveCategories: []string{"finance"},
	}); err != nil {
		t.Fatalf("step 3 doc finance repeat: %v", err)
	}
	doc, _ = e.Store.Item(KindDoc, "annual-notes")
	if !doc.Sensitive || doc.Category != "" || !slices.Equal(doc.SensitiveCategories, []string{"finance", "health"}) {
		t.Fatalf("step 3 doc downgraded Category: (Sensitive=%v, Category=%q, SensitiveCategories=%v)", doc.Sensitive, doc.Category, doc.SensitiveCategories)
	}

	// 3. Pre-existing untyped sensitive doc (Sensitive=true, Category="") stays untyped fail-closed after single-category update.
	if _, err := e.PutUserDoc(DocWrite{
		ID:        "untyped-sens",
		Title:     "Untyped Sensitive",
		Body:      "Private record",
		Sensitive: true,
	}, now); err != nil {
		t.Fatalf("seed untyped doc: %v", err)
	}
	if _, err := e.ApplyUser(KindDoc, "untyped-sens", UserUpdate{
		Update:              Update{Note: "Budget addendum"},
		SensitiveCategories: []string{"finance"},
	}); err != nil {
		t.Fatalf("update untyped sensitive doc: %v", err)
	}
	untyped, _ := e.Store.Item(KindDoc, "untyped-sens")
	if !untyped.Sensitive || untyped.Category != "" {
		t.Fatalf("untyped sensitive doc narrowed Category = %q, want empty", untyped.Category)
	}

	// 4. Person, chat, meeting, event, topic, and recording all expose EntitySensitivity + Entry sensitivity.
	if err := st.PutPerson(&Person{ID: "person-1", Name: "Alex", Tagging: Tagging{Tags: []string{"team"}}}); err != nil {
		t.Fatalf("seed person: %v", err)
	}
	if _, err := e.ApplyUser(KindPerson, "person-1", UserUpdate{
		Update:              Update{Note: "Family contact note"},
		SensitiveCategories: []string{"relationships"},
	}); err != nil {
		t.Fatalf("update person: %v", err)
	}
	person, ok := e.Store.Person("person-1")
	if !ok || !slices.Equal(person.Tags, []string{"team"}) || !slices.Equal(person.SensitiveCategories, []string{"relationships"}) {
		t.Fatalf("person = %+v", person)
	}
	if sens, cat, ok := e.EntitySensitivityFromRel("people/person-1/summary.md"); !ok || !sens || cat != "relationships" {
		t.Fatalf("EntitySensitivityFromRel(person) = (%v, %q, %v)", sens, cat, ok)
	}

	if err := st.PutItem(&Item{Kind: KindMeeting, ID: "meet-1", Title: "Checkup Sync", At: now, Seen: now}); err != nil {
		t.Fatalf("seed meeting: %v", err)
	}
	if _, err := e.ApplyUser(KindMeeting, "meet-1", UserUpdate{
		Update:              Update{Note: "Health follow-up"},
		SensitiveCategories: []string{"health"},
	}); err != nil {
		t.Fatalf("update meeting: %v", err)
	}
	if sens, cat, ok := e.EntitySensitivityFromRel("meetings/meet-1.json"); !ok || !sens || cat != "health" {
		t.Fatalf("EntitySensitivityFromRel(meeting) = (%v, %q, %v)", sens, cat, ok)
	}
	if list := e.List(KindMeeting, ""); len(list) != 1 || !list[0].Sensitive || list[0].Category != "health" {
		t.Fatalf("meeting List entry = %+v", list)
	}
}
