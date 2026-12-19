// Package spaceanchor validates, persists, derives and renders the bounded business anchor of a space discussion.
// It has no Service field or root-package dependency: the assistant root supplies the current space and todo
// resolution through small function values.
//
//persona:layer application
package spaceanchor

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/nwverse/persona/server/internal/kbwire"
)

const (
	MaxCards            = 8
	MaxCardBytes        = 2048
	MaxTitleBytes       = 80
	MaxGoalBytes        = 240
	MaxProjects         = 5
	MaxRelations        = 8
	MaxBoundaries       = 6
	MaxBoundaryBytes    = 240
	MaxOpen             = 5
	MaxOpenBytes        = 200
	MaxOtherTitles      = 3
	MaxRelationTop      = 8
	ProjectSourcePinned = "pinned"
)

var (
	ErrInvalid  = errors.New("invalid discussion anchor")
	ErrTooLarge = errors.New("discussion anchor exceeds 2048 bytes")
	ErrConflict = errors.New("discussion anchor revision conflict")
	ErrNotFound = errors.New("discussion anchor not found")
	ErrLimit    = errors.New("a space can hold at most eight discussion anchors")
)

var (
	spaceSlugPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)
	anchorIDPattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
)

// Relation is one directed knowledge edge on a card. From and To use the KB's entity references; FromName, ToName
// and Basis are optional display text and evidence. The fields mirror kbwire.Relation's endpoint vocabulary.
type Relation struct {
	From     string `json:"from"`
	Kind     string `json:"kind"`
	To       string `json:"to"`
	FromName string `json:"from_name,omitempty"`
	ToName   string `json:"to_name,omitempty"`
	Basis    string `json:"basis,omitempty"`
}

// Boundary is a confirmed constraint and its provenance. Source is user, decision/<id>, chats/<id>, todo/<id>, or,
// only on an ephemeral derived card, projects/<slug>#pinned.
type Boundary struct {
	Text   string `json:"text"`
	Source string `json:"source"`
}

// OpenQuestion is an unresolved question. Derivation never creates one.
type OpenQuestion struct {
	Text string `json:"text"`
}

// UnmarshalJSON also accepts a bare string for older or hand-written cards; the canonical stored form is an object.
func (q *OpenQuestion) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		return json.Unmarshal(data, &q.Text)
	}
	type plain OpenQuestion
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	*q = OpenQuestion(p)
	return nil
}

// Payload is the JSONB part of a stored card.
type Payload struct {
	Projects   []string       `json:"projects"`
	Relations  []Relation     `json:"relations"`
	Boundaries []Boundary     `json:"boundaries"`
	Open       []OpenQuestion `json:"open"`
}

// Card is the complete user-editable card plus read metadata. Payload's fields are flattened in JSON; a nested
// "payload" object is also accepted when decoding.
type Card struct {
	SpaceSlug string `json:"space_slug,omitempty"`
	ID        string `json:"id"`
	Title     string `json:"title"`
	Active    bool   `json:"active"`
	Goal      string `json:"goal"`
	Payload
	Revision  int64  `json:"revision,omitempty"`
	UpdatedAt string `json:"updated_at,omitempty"`
	UpdatedBy string `json:"updated_by,omitempty"`
	Derived   bool   `json:"derived,omitempty"`
}

// UnmarshalJSON accepts both the flattened card and the persistence-shaped {"payload": {...}} form.
func (c *Card) UnmarshalJSON(data []byte) error {
	type plain Card
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	var nested struct {
		Payload *Payload `json:"payload"`
	}
	if err := json.Unmarshal(data, &nested); err != nil {
		return err
	}
	*c = Card(p)
	if nested.Payload != nil {
		c.Payload = *nested.Payload
	}
	return nil
}

// Content is the canonical "whole card" whose serialized size is bounded. Server metadata is excluded so a row that
// was valid when written stays readable as its timestamp and actor change.
type Content struct {
	ID         string         `json:"id"`
	Title      string         `json:"title"`
	Active     bool           `json:"active"`
	Goal       string         `json:"goal"`
	Projects   []string       `json:"projects"`
	Relations  []Relation     `json:"relations"`
	Boundaries []Boundary     `json:"boundaries"`
	Open       []OpenQuestion `json:"open"`
}

func (c Card) content() Content {
	if c.Projects == nil {
		c.Projects = []string{}
	}
	if c.Relations == nil {
		c.Relations = []Relation{}
	}
	if c.Boundaries == nil {
		c.Boundaries = []Boundary{}
	}
	if c.Open == nil {
		c.Open = []OpenQuestion{}
	}
	return Content{ID: c.ID, Title: c.Title, Active: c.Active, Goal: c.Goal, Projects: c.Projects,
		Relations: c.Relations, Boundaries: c.Boundaries, Open: c.Open}
}

// ContentBytes is the canonical serialized card size.
func (c Card) ContentBytes() int {
	raw, err := json.Marshal(c.content())
	if err != nil {
		return 1 << 30
	}
	return len(raw)
}

// Validate checks a stored or incoming card against the write contract. boundProjects is the space's effective
// project list; nil allows no project references. Individual field errors are 400s and an oversized whole card is
// ErrTooLarge (413).
func Validate(c Card, boundProjects []string) error {
	if !anchorIDPattern.MatchString(c.ID) {
		return invalid("id", "must match ^[a-z0-9][a-z0-9-]{0,63}$")
	}
	if strings.TrimSpace(c.Title) == "" {
		return invalid("title", "is required")
	}
	if len(c.Title) > MaxTitleBytes {
		return invalid("title", "is longer than 80 bytes")
	}
	if strings.TrimSpace(c.Goal) == "" {
		return invalid("goal", "is required")
	}
	if len(c.Goal) > MaxGoalBytes {
		return invalid("goal", "is longer than 240 bytes")
	}
	if len(c.Projects) > MaxProjects {
		return invalid("projects", "at most five")
	}
	bound := make(map[string]bool, len(boundProjects))
	for _, p := range boundProjects {
		bound[p] = true
	}
	for _, p := range c.Projects {
		if !bound[p] {
			return invalid("projects", fmt.Sprintf("%q is not bound to this space", p))
		}
	}
	if len(c.Relations) > MaxRelations {
		return invalid("relations", "at most eight")
	}
	for i, r := range c.Relations {
		if !validRelationKind(r.Kind) {
			return invalid(fmt.Sprintf("relations[%d].kind", i), "unknown kind")
		}
		if strings.TrimSpace(r.From) == "" || strings.TrimSpace(r.To) == "" {
			return invalid(fmt.Sprintf("relations[%d]", i), "both endpoints are required")
		}
		if r.From == r.To {
			return invalid(fmt.Sprintf("relations[%d]", i), "self-loop")
		}
	}
	if len(c.Boundaries) > MaxBoundaries {
		return invalid("boundaries", "at most six")
	}
	for i, b := range c.Boundaries {
		if strings.TrimSpace(b.Text) == "" {
			return invalid(fmt.Sprintf("boundaries[%d].text", i), "is required")
		}
		if len(b.Text) > MaxBoundaryBytes {
			return invalid(fmt.Sprintf("boundaries[%d].text", i), "is longer than 240 bytes")
		}
		if !ValidStoredSource(b.Source) {
			return invalid(fmt.Sprintf("boundaries[%d].source", i), "must be user, decision/<id>, chats/<id> or todo/<id>")
		}
	}
	if len(c.Open) > MaxOpen {
		return invalid("open", "at most five")
	}
	for i, q := range c.Open {
		if strings.TrimSpace(q.Text) == "" {
			return invalid(fmt.Sprintf("open[%d].text", i), "is required")
		}
		if len(q.Text) > MaxOpenBytes {
			return invalid(fmt.Sprintf("open[%d].text", i), "is longer than 200 bytes")
		}
	}
	if c.ContentBytes() > MaxCardBytes {
		return fmt.Errorf("%w: %w (%d bytes)", ErrInvalid, ErrTooLarge, c.ContentBytes())
	}
	return nil
}

func invalid(field, why string) error {
	return fmt.Errorf("%w: %s %s", ErrInvalid, field, why)
}

func validRelationKind(kind string) bool {
	switch kind {
	case kbwire.RelationOwns, kbwire.RelationReportsTo, kbwire.RelationDependsOn,
		kbwire.RelationConsumesFrom, kbwire.RelationOverlapsWith, kbwire.RelationDecidesFor:
		return true
	}
	return false
}

// ValidStoredSource reports whether source is one of the four write-side provenance forms.
func ValidStoredSource(source string) bool {
	if source == "user" {
		return true
	}
	for _, prefix := range []string{"decision/", "chats/", "todo/"} {
		id, ok := strings.CutPrefix(source, prefix)
		if ok && id != "" && !strings.ContainsAny(id, " \t\r\n\x00") {
			return true
		}
	}
	return false
}

// ValidDerivedSource additionally accepts the pinned-project provenance used by ephemeral cards.
func ValidDerivedSource(source string) bool {
	if ValidStoredSource(source) {
		return true
	}
	slug, ok := strings.CutPrefix(source, "projects/")
	if !ok {
		return false
	}
	slug, ok = strings.CutSuffix(slug, "#pinned")
	return ok && spaceSlugPattern.MatchString(slug)
}

// ValidSpaceSlug reports whether slug satisfies the table's space constraint.
func ValidSpaceSlug(slug string) bool { return spaceSlugPattern.MatchString(slug) }

// ValidID reports whether id satisfies the table's id constraint.
func ValidID(id string) bool { return anchorIDPattern.MatchString(id) }
