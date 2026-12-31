package proto

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// The names that a label of a node can have.
const (
	LabelProvider = "provider" // whose machine it is
	LabelZone     = "zone"     // which of them fail together
	LabelKind     = "kind"     // KindMetal or KindVM
	LabelPool     = "pool"     // whatever else the operator tells apart
)

// The values of LabelKind.
const (
	KindMetal = "metal"
	KindVM    = "vm"
)

// LabelNames are all of them, in the order they are shown in.
var LabelNames = []string{LabelProvider, LabelZone, LabelKind, LabelPool}

const (
	maxLabel = 63
	// MaxPools bounds each list of an OwnerPools.
	MaxPools = 16
)

// NodeLabels is what an operator says of a node, or which nodes are meant: those
// that have all of these. nil is one of which nothing was ever said, and an empty
// one is one whose labels were taken away.
type NodeLabels map[string]string

// Check refuses names and values that a label can't have.
func (l NodeLabels) Check() error {
	for _, name := range slices.Sorted(maps.Keys(l)) {
		value := l[name]
		if !slices.Contains(LabelNames, name) {
			return fmt.Errorf("unknown label %q: want %s", name, strings.Join(LabelNames, ", "))
		}
		if name == LabelKind && value != KindMetal && value != KindVM {
			return fmt.Errorf("the label kind must be %s or %s, not %q", KindMetal, KindVM, value)
		}
		if !validLabel(value) {
			return fmt.Errorf("the label %s must be 1 to %d of a-z, 0-9, '.', '_' and '-', beginning and ending with a letter or a digit, not %q", name, maxLabel, value)
		}
	}
	return nil
}

func validLabel(v string) bool {
	alnum := func(c byte) bool { return 'a' <= c && c <= 'z' || '0' <= c && c <= '9' }
	if v == "" || len(v) > maxLabel || !alnum(v[0]) || !alnum(v[len(v)-1]) {
		return false
	}
	for i := range len(v) {
		if c := v[i]; !alnum(c) && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// Match reports whether a node with the labels l is one of those that want means.
// An empty want means none: whoever names no label did not mean every node.
func (l NodeLabels) Match(want NodeLabels) bool {
	for name, value := range want {
		if l[name] != value {
			return false
		}
	}
	return len(want) > 0
}

// String is how the commands write them: provider=hetzner,kind=metal.
func (l NodeLabels) String() string {
	var parts []string
	for _, name := range LabelNames {
		if v, ok := l[name]; ok {
			parts = append(parts, name+"="+v)
		}
	}
	return strings.Join(parts, ",")
}

// Set adds labels written as String does. It makes *l a flag.Value.
func (l *NodeLabels) Set(s string) error {
	add := NodeLabels{}
	for part := range strings.SplitSeq(s, ",") {
		name, value, ok := strings.Cut(part, "=")
		if !ok {
			return fmt.Errorf("want NAME=VALUE, not %q", part)
		}
		if old, twice := add[name]; twice || (*l)[name] != "" {
			return fmt.Errorf("the label %s is there twice: %q and %q", name, old+(*l)[name], value)
		}
		add[name] = value
	}
	if err := add.Check(); err != nil {
		return err
	}
	if *l == nil {
		*l = NodeLabels{}
	}
	maps.Copy(*l, add)
	return nil
}

// OwnerPools says which nodes of the installation the sandboxes of an owner go to.
// The nodes of the owner itself are in no pool.
type OwnerPools struct {
	Allow  []NodeLabels `json:"allow,omitempty" doc:"Only nodes with all the labels of one of these, and never another. Left out: every node"`
	Prefer []NodeLabels `json:"prefer,omitempty" doc:"Nodes with the labels of the first of these come first, then those of the second, and the others only when none of these has room"`
}

// Check refuses a rule that says nothing where it seems to.
func (p OwnerPools) Check() error {
	for _, list := range []struct {
		name string
		of   []NodeLabels
	}{{"allow", p.Allow}, {"prefer", p.Prefer}} {
		if list.of != nil && len(list.of) == 0 || len(list.of) > MaxPools {
			return fmt.Errorf("%s must have 1 to %d entries, or be left out", list.name, MaxPools)
		}
		for i, l := range list.of {
			if len(l) == 0 {
				return fmt.Errorf("%s[%d] names no label", list.name, i)
			}
			if err := l.Check(); err != nil {
				return fmt.Errorf("%s[%d]: %w", list.name, i, err)
			}
		}
	}
	return nil
}

// Allows reports whether a node with these labels may be used. Without a rule any
// may be.
func (p *OwnerPools) Allows(l NodeLabels) bool {
	return p == nil || len(p.Allow) == 0 || slices.ContainsFunc(p.Allow, l.Match)
}

// Rank is the place of a node with these labels in Prefer, the least first.
func (p *OwnerPools) Rank(l NodeLabels) int {
	if p == nil {
		return 0
	}
	if i := slices.IndexFunc(p.Prefer, l.Match); i >= 0 {
		return i
	}
	return len(p.Prefer)
}
