package model

import "fmt"

// Relation is the kind of a directed edge between two notes. The stored values
// are the smallints in note_edges.relation, so existing rows pin them: add new
// relations at the end and never renumber.
type Relation int16

const (
	// RelatesTo is the catch-all association, used when nothing more specific
	// fits. Read it as undirected even though it is stored with a direction.
	RelatesTo Relation = 0
	// Supersedes means the source replaces the destination. This is the one
	// relation search treats as meaningful on its own: a superseded note is
	// still searchable but is stale by definition.
	Supersedes Relation = 1
	// DependsOn means the source is only true or only works given the
	// destination.
	DependsOn Relation = 2
	// PartOf means the source is a detail of the larger destination, which is
	// how a cluster of notes gets an entry point.
	PartOf Relation = 3
	// Contradicts marks two notes that cannot both be true. Kept as an edge
	// rather than resolved on write, because which one is wrong is usually not
	// knowable at the time the conflict is noticed.
	Contradicts Relation = 4
	// CausedBy points from a symptom to its cause.
	CausedBy Relation = 5
)

var relationNames = map[Relation]string{
	RelatesTo:   "relates_to",
	Supersedes:  "supersedes",
	DependsOn:   "depends_on",
	PartOf:      "part_of",
	Contradicts: "contradicts",
	CausedBy:    "caused_by",
}

func (r Relation) String() string {
	if name, ok := relationNames[r]; ok {
		return name
	}
	return fmt.Sprintf("relation(%d)", int16(r))
}

func (r Relation) Valid() bool {
	_, ok := relationNames[r]
	return ok
}

func ParseRelation(name string) (Relation, error) {
	for relation, candidate := range relationNames {
		if candidate == name {
			return relation, nil
		}
	}
	return RelatesTo, fmt.Errorf("unknown relation %q, want one of %s", name, RelationNames())
}

// RelationNames lists every valid relation, for error messages and the
// discovery endpoint. Ordered by value so the output is stable.
func RelationNames() []string {
	names := make([]string, 0, len(relationNames))
	for relation := RelatesTo; relation <= CausedBy; relation++ {
		if name, ok := relationNames[relation]; ok {
			names = append(names, name)
		}
	}
	return names
}

func (r Relation) MarshalJSON() ([]byte, error) {
	return []byte(fmt.Sprintf("%q", r.String())), nil
}

func (r *Relation) UnmarshalJSON(data []byte) error {
	var name string
	if len(data) < 2 || data[0] != '"' || data[len(data)-1] != '"' {
		return fmt.Errorf("relation must be a JSON string, got %s", data)
	}
	name = string(data[1 : len(data)-1])
	parsed, err := ParseRelation(name)
	if err != nil {
		return err
	}
	*r = parsed
	return nil
}
