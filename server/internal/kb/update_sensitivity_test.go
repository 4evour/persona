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

	// 1. Project update merges sensitive categories additively without clobbering existing tags.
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
	for _, want := range []string{"infra", "routing", "finance"} {
		if !slices.Contains(pr.Tags, want) {
			t.Fatalf("project tags = %v, want %q preserved", pr.Tags, want)
		}
	}
	if slices.Contains(pr.Tags, "ignored-unknown") {
		t.Fatalf("project tags unexpectedly kept unknown category: %v", pr.Tags)
	}

	// 2. Document update with a single sensitive category marks Sensitive=true, sets Category, and preserves existing tags.
	if _, err := e.PutUserDoc(DocWrite{
		ID:    "annual-notes",
		Title: "Annual Notes",
		Body:  "General overview",
		Tags:  []string{"archive"},
	}, now); err != nil {
		t.Fatalf("seed doc: %v", err)
	}
	if _, err := e.ApplyUser(KindDoc, "annual-notes", UserUpdate{
		Update:              Update{Note: "Updated personal budget note"},
		SensitiveCategories: []string{"finance"},
	}); err != nil {
		t.Fatalf("update doc single sensitive category: %v", err)
	}
	doc, ok := e.Store.Item(KindDoc, "annual-notes")
	if !ok {
		t.Fatal("doc annual-notes missing")
	}
	if !doc.Sensitive || doc.Category != "finance" {
		t.Fatalf("doc after single category = (Sensitive=%v, Category=%q), want (true, finance)", doc.Sensitive, doc.Category)
	}
	if !slices.Contains(doc.Tags, "archive") || !slices.Contains(doc.Tags, "finance") {
		t.Fatalf("doc tags = %v, want archive and finance", doc.Tags)
	}

	// 3. Adding a second distinct sensitive category keeps Sensitive=true, clears single Category (fail-closed for
	// single-category third-party grants), and retains all sensitive tags.
	if _, err := e.ApplyUser(KindDoc, "annual-notes", UserUpdate{
		Update:              Update{Note: "Updated with checkup reminder"},
		SensitiveCategories: []string{"health"},
	}); err != nil {
		t.Fatalf("update doc second sensitive category: %v", err)
	}
	doc, ok = e.Store.Item(KindDoc, "annual-notes")
	if !ok {
		t.Fatal("doc annual-notes missing after second update")
	}
	if !doc.Sensitive || doc.Category != "" {
		t.Fatalf("doc after second distinct category = (Sensitive=%v, Category=%q), want (true, empty for fail-closed)", doc.Sensitive, doc.Category)
	}
	for _, want := range []string{"archive", "finance", "health"} {
		if !slices.Contains(doc.Tags, want) {
			t.Fatalf("doc tags = %v, want %q", doc.Tags, want)
		}
	}

	// 4. Person update also merges sensitive categories additively into Tagging.Tags.
	if err := st.PutPerson(&Person{ID: "person-1", Name: "Alex", Tagging: Tagging{Tags: []string{"team"}}}); err != nil {
		t.Fatalf("seed person: %v", err)
	}
	if _, err := e.ApplyUser(KindPerson, "person-1", UserUpdate{
		Update:              Update{Note: "Family contact note"},
		SensitiveCategories: []string{"relationships"},
	}); err != nil {
		t.Fatalf("update person with sensitive category: %v", err)
	}
	person, ok := e.Store.Person("person-1")
	if !ok || !slices.Contains(person.Tags, "team") || !slices.Contains(person.Tags, "relationships") {
		t.Fatalf("person tags = %+v, want team and relationships", person)
	}
}
