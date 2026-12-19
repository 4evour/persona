package kb

import (
	"path/filepath"
	"slices"
	"strings"

	"github.com/nwverse/persona/server/internal/kbwire"
)

func normalizeSensitiveCategories(cats []string) []string {
	var out []string
	for _, raw := range cats {
		c := strings.TrimSpace(strings.ToLower(raw))
		if kbwire.IsSensitiveCategory(c) && !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	slices.Sort(out)
	return out
}

func mergeSensitiveCategories(existing, added []string) []string {
	if len(existing) == 0 && len(added) == 0 {
		return nil
	}
	combined := make([]string, 0, len(existing)+len(added))
	combined = append(combined, existing...)
	combined = append(combined, added...)
	return normalizeSensitiveCategories(combined)
}

func applySensitiveCategories(cats []string, t *Tagging) {
	norm := normalizeSensitiveCategories(cats)
	if len(norm) == 0 {
		return
	}
	t.SensitiveCategories = mergeSensitiveCategories(t.SensitiveCategories, norm)
}

func applySensitiveItem(cats []string, it *Item) {
	norm := normalizeSensitiveCategories(cats)
	if len(norm) == 0 {
		return
	}
	existingCat := strings.TrimSpace(strings.ToLower(it.Category))
	alreadyUntyped := it.Sensitive && !kbwire.IsSensitiveCategory(existingCat)
	combined := mergeSensitiveCategories(it.SensitiveCategories, norm)
	if kbwire.IsSensitiveCategory(existingCat) {
		combined = mergeSensitiveCategories(combined, []string{existingCat})
	}
	it.SensitiveCategories = combined
	it.Sensitive = true
	if alreadyUntyped || len(combined) != 1 {
		// Monotonic fail-closed: once an item is sensitive without a single category (explicitly
		// untyped sensitive or carrying multiple distinct sensitive categories), never narrow Category
		// back to a single category on subsequent updates.
		it.Category = ""
		return
	}
	it.Category = combined[0]
}

// SensitivityOfTagging reports whether an entity's add-only SensitiveCategories make it sensitive, and its single
// category when exactly one distinct sensitive category is present ("" when multiple, so single-category grants fail closed).
func SensitivityOfTagging(t Tagging) (sensitive bool, category string) {
	cats := normalizeSensitiveCategories(t.SensitiveCategories)
	switch len(cats) {
	case 0:
		return false, ""
	case 1:
		return true, cats[0]
	default:
		return true, ""
	}
}

// SensitivityOfItem reports an item's effective sensitivity and single category across Sensitive, Category, and
// add-only SensitiveCategories. Untyped sensitive items or items spanning multiple categories return (true, "").
func SensitivityOfItem(it *Item) (sensitive bool, category string) {
	if it == nil {
		return false, ""
	}
	cat := strings.TrimSpace(strings.ToLower(it.Category))
	catSens := kbwire.IsSensitiveCategory(cat)
	if it.Sensitive && !catSens {
		return true, ""
	}
	cats := normalizeSensitiveCategories(it.SensitiveCategories)
	if catSens {
		cats = mergeSensitiveCategories(cats, []string{cat})
	}
	switch len(cats) {
	case 0:
		return false, ""
	case 1:
		return true, cats[0]
	default:
		return true, ""
	}
}

func applyEntrySensitivity(en *Entry, sens bool, cat string) {
	if sens {
		en.Sensitive = true
		en.Category = cat
	}
}

// EntitySensitivity reports the effective sensitivity and single category (empty when untyped or multi-category) of any
// stored knowledge-base entity kind.
func (e *Engine) EntitySensitivity(kind, id string) (sensitive bool, category string, exists bool) {
	if e == nil || e.Store == nil || id == "" {
		return false, "", false
	}
	switch kind {
	case KindDoc, KindMeeting, KindEvent:
		it, ok := e.Store.Item(kind, id)
		if !ok {
			return false, "", false
		}
		sens, cat := SensitivityOfItem(it)
		return sens, cat, true
	case KindProject:
		p, ok := e.Store.Project(id)
		if !ok {
			return false, "", false
		}
		sens, cat := SensitivityOfTagging(p.Tagging)
		return sens, cat, true
	case KindPerson:
		p, ok := e.Store.Person(id)
		if !ok {
			return false, "", false
		}
		sens, cat := SensitivityOfTagging(p.Tagging)
		return sens, cat, true
	case KindChat:
		c, ok := e.Store.Chat(id)
		if !ok {
			return false, "", false
		}
		sens, cat := SensitivityOfTagging(c.Tagging)
		return sens, cat, true
	case KindTopic:
		t, ok := e.Store.Topic(id)
		if !ok {
			return false, "", false
		}
		sens, cat := SensitivityOfTagging(t.Tagging)
		return sens, cat, true
	case KindRecording:
		r, ok := e.Store.Recording(id)
		if !ok {
			return false, "", false
		}
		sens, cat := SensitivityOfTagging(r.Tagging)
		return sens, cat, true
	default:
		return false, "", false
	}
}

// EntitySensitivityFromRel resolves a store-relative search path (docs/<id>.json, meetings/<id>.json, events/<id>.json,
// projects/<id>/..., people/<id>/..., chats/<id>/..., topics/<id>/..., recordings/<id>/...) to its entity sensitivity.
func (e *Engine) EntitySensitivityFromRel(rel string) (sensitive bool, category string, ok bool) {
	p := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(rel)), "/")
	kind, rest, found := strings.Cut(p, "/")
	if !found || rest == "" {
		return false, "", false
	}
	var id string
	switch kind {
	case KindDoc, KindMeeting, KindEvent:
		if strings.Contains(rest, "/") {
			return false, "", false
		}
		var hasSuffix bool
		id, hasSuffix = strings.CutSuffix(rest, ".json")
		if !hasSuffix || id == "" {
			return false, "", false
		}
	case KindProject, KindPerson, KindChat, KindTopic, KindRecording:
		id, _, _ = strings.Cut(rest, "/")
		if id == "" || strings.HasPrefix(id, ".") {
			return false, "", false
		}
	default:
		return false, "", false
	}
	return e.EntitySensitivity(kind, id)
}
