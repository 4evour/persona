package anchoradapt

import (
	"context"

	"github.com/nwverse/persona/server/internal/kb"
	"github.com/nwverse/persona/server/internal/kb/kbrel"
	"github.com/nwverse/persona/server/internal/kbwire"
)

// Space is one registered space's effective profile and privacy policy. RawProjects preserves the registry config for
// fail-closed cross-space checks even when effective-project parsing rejected the profile.
type Space struct {
	Slug         string
	Title        string
	Projects     []string
	RawProjects  []string
	ContextMode  string
	Archived     bool
	Builtin      bool
	DenyMainRead bool
}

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

// EngineSource opens the KB engine. *knowledge.Component implements Get without importing that component here.
type EngineSource interface {
	Get(context.Context) (*kb.Engine, error)
}

// DeriveOptions are the space facts the root package resolves without exposing Service types to the derivation.
type DeriveOptions struct {
	SpaceSlug string
	Title     string
	Projects  []string
	// Caller carries kbrel visibility for this turn. Its SpaceDenyMainRead callback must fail closed for unknown
	// spaces, as the assistant root's track policy does.
	Caller kbrel.Caller
	// TodoSpace resolves a memory record's TodoID to its space. known=false means missing, ambiguous or unknown;
	// space=="" is the unscoped/main case.
	TodoSpace func(ctx context.Context, todoID string) (space string, known bool)
	// DeniedElsewhere reports whether another space that denies main-read binds this project. A nil function fails
	// closed.
	DeniedElsewhere func(ctx context.Context, project string) bool
	// CurrentDenyMainRead keeps unscoped/main todos out of a denying space.
	CurrentDenyMainRead bool
}

// ContextRequest is one turn's resolved space identity and catalog.
type ContextRequest struct {
	Slug         string
	ContextSpace string
	Spaces       []Space
	Store        any
	Engines      EngineSource
	Knowledge    Knowledge
	TodoSpace    func(ctx context.Context, todoID string) (space string, known bool)
	Logf         func(format string, args ...any)
}
