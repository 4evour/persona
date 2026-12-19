package spaceanchor

import (
	"context"
	"sort"
	"strings"

	"github.com/nwverse/persona/server/internal/kb"
	"github.com/nwverse/persona/server/internal/kb/kbrel"
	"github.com/nwverse/persona/server/internal/kbwire"
)

// ProjectStore is the read side of the KB needed for derivation. *kb.Store implements it.
type ProjectStore interface {
	ProjectStrict(slug string) (*kb.Project, bool, error)
	RelationsStrict() ([]kbwire.Relation, error)
}

// MemorySource is the project-memory dispatch reader. *kb.Engine implements it.
type MemorySource interface {
	ProjectMemoryForDispatch(slug string, outcomesMost, decisionsMost, pitfallsMost int) (kb.ProjectMemoryDispatch, bool)
}

// Knowledge bundles the file-first KB reads. Either field may be nil in a unit test; absent data never becomes a
// fabricated boundary or relation.
type Knowledge struct {
	Projects ProjectStore
	Memory   MemorySource
}

// DeriveOptions are the space facts the root package resolves without exposing Service types to this component.
type DeriveOptions struct {
	SpaceSlug string
	Title     string
	Projects  []string
	// Caller carries kbrel visibility for this turn. Its SpaceDenyMainRead callback must fail closed for unknown
	// spaces, as the assistant root's track policy does.
	Caller kbrel.Caller
	// TodoSpace resolves a memory record's TodoID to its space. known=false means missing, ambiguous or unknown;
	// space=="" is the unscoped/main case and is admitted only for an unblocked project and a non-denying current
	// space.
	TodoSpace func(ctx context.Context, todoID string) (space string, known bool)
	// DeniedElsewhere reports whether another space that denies main-read binds this project. When it is nil the
	// answer is treated as true: derivation fails closed rather than risking a cross-space pinned fact or decision.
	DeniedElsewhere func(ctx context.Context, project string) bool
	// CurrentDenyMainRead is this space's own DenyMainRead policy. It keeps unscoped/main todos out of a denying
	// space.
	CurrentDenyMainRead bool
}

// Derive builds the ephemeral card for a project-bound space with no active card. It is never persisted and Open is
// always empty.
func Derive(ctx context.Context, knowledge Knowledge, opt DeriveOptions) (Card, bool) {
	allProjects := boundFirst(opt.Projects, len(opt.Projects))
	if len(allProjects) == 0 {
		return Card{}, false
	}
	projects := allProjects[:min(len(allProjects), MaxProjects)]
	c := Card{SpaceSlug: opt.SpaceSlug, Title: strings.TrimSpace(opt.Title), Projects: projects, Derived: true}
	loaded := make(map[string]*kb.Project, len(allProjects))
	for _, slug := range allProjects {
		if knowledge.Projects == nil {
			continue
		}
		p, ok, err := knowledge.Projects.ProjectStrict(slug)
		if err == nil && ok && p != nil {
			loaded[slug] = p
		}
	}
	if p := loaded[projects[0]]; p != nil {
		c.Goal = p.Goal
		if c.Title == "" {
			c.Title = p.Name
		}
	}
	if c.Title == "" {
		c.Title = projects[0]
	}
	sensitive := make(map[string]bool, len(allProjects))
	for _, slug := range allProjects {
		sensitive[slug] = opt.DeniedElsewhere == nil || opt.DeniedElsewhere(ctx, slug)
	}
	// Pinned facts come only from the default project and never from a project shared with another denying space.
	if p := loaded[projects[0]]; p != nil && p.Pinned != "" && !sensitive[projects[0]] {
		c.Boundaries = append(c.Boundaries, Boundary{Text: p.Pinned, Source: "projects/" + projects[0] + "#pinned"})
	}
	c.Boundaries = appendDecisionBoundaries(ctx, knowledge, opt, allProjects, sensitive, c.Boundaries)
	c.Relations = deriveRelations(ctx, knowledge, opt, allProjects, loaded)
	return c, true
}

// FillRelations supplements an active card's empty relation list with visible derived edges. A non-empty stored
// list is authoritative and is never merged or reordered.
func FillRelations(ctx context.Context, knowledge Knowledge, opt DeriveOptions, c *Card) {
	if c == nil || len(c.Relations) > 0 {
		return
	}
	projects := boundFirst(opt.Projects, len(opt.Projects))
	if len(projects) == 0 {
		return
	}
	loaded := make(map[string]*kb.Project, len(projects))
	if knowledge.Projects != nil {
		for _, slug := range projects {
			if p, ok, err := knowledge.Projects.ProjectStrict(slug); err == nil && ok && p != nil {
				loaded[slug] = p
			}
		}
	}
	c.Relations = deriveRelations(ctx, knowledge, opt, projects, loaded)
}

func appendDecisionBoundaries(ctx context.Context, knowledge Knowledge, opt DeriveOptions, projects []string,
	sensitive map[string]bool, out []Boundary) []Boundary {
	if knowledge.Memory == nil || opt.TodoSpace == nil {
		return out
	}
	seen := map[string]bool{}
	type spaceResult struct {
		space string
		known bool
	}
	todoSpaces := map[string]spaceResult{}
	todoSpace := func(id string) (string, bool) {
		got, ok := todoSpaces[id]
		if !ok {
			got.space, got.known = opt.TodoSpace(ctx, id)
			todoSpaces[id] = got
		}
		return got.space, got.known
	}
	for _, b := range out {
		seen[b.Source+"\x00"+b.Text] = true
	}
	for _, slug := range projects {
		if sensitive[slug] || len(out) >= MaxBoundaries {
			continue
		}
		disp, ok := knowledge.Memory.ProjectMemoryForDispatch(slug, 0, 50, 0)
		if !ok {
			continue
		}
		for _, r := range disp.Decisions {
			if len(out) >= MaxBoundaries {
				break
			}
			if r.Verification != kb.ProjectMemoryOwner && r.Verification != kb.ProjectMemoryAccepted {
				continue // empty and agent_reported records are deliberately excluded
			}
			text := strings.TrimSpace(r.Decision)
			if text == "" {
				text = strings.TrimSpace(r.Conclusion)
			}
			if text == "" || r.TodoID == "" {
				continue
			}
			space, known := todoSpace(r.TodoID)
			if !known {
				continue
			}
			switch {
			case space == opt.SpaceSlug && space != "":
				// This conversation's own todo.
			case space == "" && !opt.CurrentDenyMainRead:
				// Unscoped/main work is admitted only when no deny-main-read condition is active.
			default:
				continue
			}
			b := Boundary{Text: text, Source: "todo/" + r.TodoID}
			key := b.Source + "\x00" + b.Text
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, b)
		}
	}
	return out
}

func deriveRelations(ctx context.Context, knowledge Knowledge, opt DeriveOptions, projects []string,
	loaded map[string]*kb.Project) []Relation {
	if knowledge.Projects == nil {
		return nil
	}
	edges, err := knowledge.Projects.RelationsStrict()
	if err != nil {
		return nil
	}
	visible := kbrel.Visible(opt.Caller)
	allowed := map[string]bool{}
	projectRef := make(map[string]string, len(projects))
	for _, slug := range projects {
		ref := "projects/" + slug
		allowed[ref] = true
		projectRef[slug] = ref
	}
	// Key people are computed only from visible edges; their people/<id> refs join the bound projects as legal
	// endpoints.
	for _, slug := range projects {
		for _, id := range kbrel.KeyPeople(edges, projectRef[slug], opt.Caller, 8) {
			allowed["people/"+id] = true
		}
	}
	filtered := make([]kbwire.Relation, 0, len(edges))
	for _, edge := range kbrel.Sort(edges) {
		if !visible(edge) || !allowed[edge.From] || !allowed[edge.To] || edge.From == edge.To ||
			!validRelationKind(edge.Kind) {
			continue
		}
		filtered = append(filtered, edge)
	}
	sort.SliceStable(filtered, func(i, j int) bool {
		ri, rj := relationPriority(filtered[i].Kind), relationPriority(filtered[j].Kind)
		return ri < rj
	})
	if len(filtered) > MaxRelationTop {
		filtered = filtered[:MaxRelationTop]
	}
	out := make([]Relation, 0, len(filtered))
	for _, edge := range filtered {
		out = append(out, Relation{
			From: edge.From, Kind: edge.Kind, To: edge.To,
			FromName: relationDisplayName(knowledge.Projects, edge.From, loaded),
			ToName:   relationDisplayName(knowledge.Projects, edge.To, loaded),
			Basis:    edge.Basis,
		})
	}
	return out
}

func relationPriority(kind string) int {
	switch kind {
	case kbwire.RelationOwns:
		return 0
	case kbwire.RelationDecidesFor:
		return 1
	case kbwire.RelationDependsOn:
		return 2
	case kbwire.RelationConsumesFrom:
		return 3
	default:
		return 4
	}
}

type personNamer interface {
	Person(string) (*kb.Person, bool)
}
type topicNamer interface {
	Topic(string) (*kb.Topic, bool)
}

func relationDisplayName(store ProjectStore, ref string, projects map[string]*kb.Project) string {
	switch {
	case strings.HasPrefix(ref, "projects/"):
		if p := projects[strings.TrimPrefix(ref, "projects/")]; p != nil && p.Name != "" {
			return p.Name
		}
		return strings.TrimPrefix(ref, "projects/")
	case strings.HasPrefix(ref, "people/"):
		if namer, ok := store.(personNamer); ok {
			if p, ok := namer.Person(strings.TrimPrefix(ref, "people/")); ok && p != nil && p.Name != "" {
				return p.Name
			}
		}
	case strings.HasPrefix(ref, "topics/"):
		if namer, ok := store.(topicNamer); ok {
			if t, ok := namer.Topic(strings.TrimPrefix(ref, "topics/")); ok && t != nil && t.Name != "" {
				return t.Name
			}
		}
	}
	return ""
}

func boundFirst(projects []string, limit int) []string {
	seen := map[string]bool{}
	out := make([]string, 0, min(len(projects), limit))
	for _, p := range projects {
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
		if len(out) == limit {
			break
		}
	}
	return out
}
