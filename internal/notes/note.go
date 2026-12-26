package notes

import (
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/WadeCappa/notes/internal/httpx"
	"github.com/WadeCappa/notes/internal/model"
)

type Note struct {
	NoteId model.NoteId `json:"note_id"`
	// Namespace is reported by name rather than id because that is what a
	// caller passes back in, and what it can read without a second lookup.
	Namespace   string            `json:"namespace"`
	NamespaceId model.NamespaceId `json:"namespace_id"`
	// Title and Body are immutable once written. A correction arrives as an
	// Addendum so that what was believed when stays on the record.
	Title  string   `json:"title"`
	Body   string   `json:"body"`
	Tags   []string `json:"tags"`
	Source string   `json:"source"`
	// CreatedTime is when the note was written; LastActivityTime is when its
	// knowledge last changed, i.e. its newest addendum, or its creation if it
	// has none. Read the pair together: a note written long ago but corrected
	// recently is current knowledge, which CreatedTime alone would hide.
	CreatedTime      time.Time `json:"created_time"`
	LastActivityTime time.Time `json:"last_activity_time"`
	// UpdatedTime moves only when tags or the archive flag change. It is not a
	// signal about the note's content.
	UpdatedTime time.Time `json:"updated_time"`
	Archived    bool      `json:"archived"`
	// Addendums are ordered oldest first, so the note reads as a dated thread.
	// Always populated on a read, because a caller acting on the body without
	// its corrections is acting on information the store knows is outdated.
	Addendums []Addendum `json:"addendums"`
}

// Addendum is an append-only correction or addition to a note.
type Addendum struct {
	AddendumId  model.AddendumId `json:"addendum_id"`
	Content     string           `json:"content"`
	CreatedTime time.Time        `json:"created_time"`
}

// SearchView controls how much content search returns per result.
type SearchView string

const (
	// ViewFull returns full body and addendums on every result.
	ViewFull SearchView = "full"
	// ViewSummary returns compact metadata (omitting body and addendums) plus
	// addendum_count, body_bytes, and snippet when a query string is given.
	ViewSummary SearchView = "summary"
	// ViewCompact returns full body and addendums for direct matches (depth 0)
	// and summary stubs for graph-expanded neighbors (depth > 0).
	ViewCompact SearchView = "compact"
)

func ParseSearchView(raw string) (SearchView, error) {
	switch SearchView(strings.TrimSpace(raw)) {
	case "", ViewFull:
		return ViewFull, nil
	case ViewSummary:
		return ViewSummary, nil
	case ViewCompact:
		return ViewCompact, nil
	default:
		return "", httpx.BadRequest("unknown view %q", raw).
			WithHint("valid values for view are full, summary, compact")
	}
}

// SearchResult is a note plus why it was returned. Depth 0 means the note
// matched the query text itself; anything higher means it was reached by
// following that many edges from a note that did.
type SearchResult struct {
	Note
	AddendumCount int             `json:"addendum_count"`
	BodyBytes     int             `json:"body_bytes"`
	Snippet       string          `json:"snippet,omitempty"`
	SupersededBy  []model.NoteId  `json:"superseded_by,omitempty"`
	ViaNoteId     *model.NoteId   `json:"via_note_id,omitempty"`
	ViaRelation   *model.Relation `json:"via_relation,omitempty"`
	Score         float64         `json:"score"`
	Depth         int             `json:"depth"`
	omitContent   bool
}

type fullSearchResult struct {
	NoteId           model.NoteId      `json:"note_id"`
	Namespace        string            `json:"namespace"`
	NamespaceId      model.NamespaceId `json:"namespace_id"`
	Title            string            `json:"title"`
	Body             string            `json:"body"`
	Tags             []string          `json:"tags"`
	Source           string            `json:"source"`
	CreatedTime      time.Time         `json:"created_time"`
	LastActivityTime time.Time         `json:"last_activity_time"`
	UpdatedTime      time.Time         `json:"updated_time"`
	Archived         bool              `json:"archived"`
	Addendums        []Addendum        `json:"addendums"`
	AddendumCount    int               `json:"addendum_count"`
	BodyBytes        int               `json:"body_bytes"`
	Snippet          string            `json:"snippet,omitempty"`
	SupersededBy     []model.NoteId    `json:"superseded_by,omitempty"`
	ViaNoteId        *model.NoteId     `json:"via_note_id,omitempty"`
	ViaRelation      *model.Relation   `json:"via_relation,omitempty"`
	Score            float64           `json:"score"`
	Depth            int               `json:"depth"`
}

type summarySearchResult struct {
	NoteId           model.NoteId      `json:"note_id"`
	Namespace        string            `json:"namespace"`
	NamespaceId      model.NamespaceId `json:"namespace_id"`
	Title            string            `json:"title"`
	Tags             []string          `json:"tags"`
	Source           string            `json:"source"`
	CreatedTime      time.Time         `json:"created_time"`
	LastActivityTime time.Time         `json:"last_activity_time"`
	UpdatedTime      time.Time         `json:"updated_time"`
	Archived         bool              `json:"archived"`
	AddendumCount    int               `json:"addendum_count"`
	BodyBytes        int               `json:"body_bytes"`
	Snippet          string            `json:"snippet,omitempty"`
	SupersededBy     []model.NoteId    `json:"superseded_by,omitempty"`
	ViaNoteId        *model.NoteId     `json:"via_note_id,omitempty"`
	ViaRelation      *model.Relation   `json:"via_relation,omitempty"`
	Score            float64           `json:"score"`
	Depth            int               `json:"depth"`
}

func (r SearchResult) MarshalJSON() ([]byte, error) {
	tags := r.Tags
	if tags == nil {
		tags = []string{}
	}
	if r.omitContent {
		return json.Marshal(summarySearchResult{
			NoteId:           r.NoteId,
			Namespace:        r.Namespace,
			NamespaceId:      r.NamespaceId,
			Title:            r.Title,
			Tags:             tags,
			Source:           r.Source,
			CreatedTime:      r.CreatedTime,
			LastActivityTime: r.LastActivityTime,
			UpdatedTime:      r.UpdatedTime,
			Archived:         r.Archived,
			AddendumCount:    r.AddendumCount,
			BodyBytes:        r.BodyBytes,
			Snippet:          r.Snippet,
			SupersededBy:     r.SupersededBy,
			ViaNoteId:        r.ViaNoteId,
			ViaRelation:      r.ViaRelation,
			Score:            r.Score,
			Depth:            r.Depth,
		})
	}
	addendums := r.Addendums
	if addendums == nil {
		addendums = []Addendum{}
	}
	return json.Marshal(fullSearchResult{
		NoteId:           r.NoteId,
		Namespace:        r.Namespace,
		NamespaceId:      r.NamespaceId,
		Title:            r.Title,
		Body:             r.Body,
		Tags:             tags,
		Source:           r.Source,
		CreatedTime:      r.CreatedTime,
		LastActivityTime: r.LastActivityTime,
		UpdatedTime:      r.UpdatedTime,
		Archived:         r.Archived,
		Addendums:        addendums,
		AddendumCount:    r.AddendumCount,
		BodyBytes:        r.BodyBytes,
		Snippet:          r.Snippet,
		SupersededBy:     r.SupersededBy,
		ViaNoteId:        r.ViaNoteId,
		ViaRelation:      r.ViaRelation,
		Score:            r.Score,
		Depth:            r.Depth,
	})
}

const (
	MaxTitleBytes    = 512
	MaxBodyBytes     = 256 << 10 // 256KiB
	MaxAddendumBytes = 256 << 10
	MaxTags          = 32
	MaxTagBytes      = 64
)

// normalizeTags lowercases, trims, dedupes and sorts tags, and collapses inner
// whitespace to a dash. The schema indexes tags with array_to_tsvector, which
// takes each element as a verbatim lexeme with no case folding or tokenizing,
// so "Deploy" and "deploy" would otherwise be different tags and a tag with a
// space in it would be unmatchable by a normal word query.
func normalizeTags(tags []string) []string {
	if len(tags) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(tags))
	normalized := make([]string, 0, len(tags))
	for _, tag := range tags {
		tag = strings.ToLower(strings.TrimSpace(tag))
		if tag == "" {
			continue
		}
		tag = strings.Join(strings.Fields(tag), "-")
		if _, duplicate := seen[tag]; duplicate {
			continue
		}
		seen[tag] = struct{}{}
		normalized = append(normalized, tag)
	}
	sort.Strings(normalized)
	return normalized
}
