package proto

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"
)

func TestNodeLabelsAsAFlag(t *testing.T) {
	var l NodeLabels
	for _, s := range []string{"kind=metal", "zone=fsn1-dc14,provider=hetzner"} {
		if err := l.Set(s); err != nil {
			t.Fatal(err)
		}
	}
	if got := l.String(); got != "provider=hetzner,zone=fsn1-dc14,kind=metal" {
		t.Error(got)
	}
	var back NodeLabels
	if err := back.Set(l.String()); err != nil || !maps.Equal(l, back) {
		t.Error(back, err)
	}
	for _, s := range []string{"", "pool", "pool=", "=x", "Pool=x", "region=eu", "kind=container", "kind=VM", "pool=Free", "pool=a b", "pool=-a", "pool=a.", "pool=ă",
		"pool=a,", "pool=a,pool=b", "kind=vm", "pool=" + strings.Repeat("a", 64)} { // l has a kind
		before := maps.Clone(l)
		if err := l.Set(s); err == nil {
			t.Errorf("%q was taken: %v", s, l)
		}
		if !maps.Equal(l, before) {
			t.Errorf("%q changed them, though it was refused: %v", s, l)
		}
	}
}

func TestOwnerPools(t *testing.T) {
	vm, metal := NodeLabels{"kind": "vm", "provider": "a"}, NodeLabels{"kind": "metal", "provider": "b"}
	for body, want := range map[string]struct {
		vm, metal, none    bool
		first, then, other int // ranks of vm, metal and a node without labels
	}{
		`{}`:                         {true, true, true, 0, 0, 0},
		`{"prefer":[{"kind":"vm"}]}`: {true, true, true, 0, 1, 1},
		`{"prefer":[{"kind":"metal","provider":"a"},{"kind":"metal"},{"kind":"vm"}]}`: {true, true, true, 2, 1, 3},
		`{"allow":[{"kind":"vm"}]}`:                                 {true, false, false, 0, 0, 0},
		`{"allow":[{"kind":"vm","provider":"b"},{"provider":"b"}]}`: {false, true, false, 0, 0, 0},
	} {
		var p OwnerPools
		if err := json.Unmarshal([]byte(body), &p); err != nil {
			t.Fatal(err)
		}
		if err := p.Check(); err != nil {
			t.Errorf("%s: %v", body, err)
		}
		if got := [3]bool{p.Allows(vm), p.Allows(metal), p.Allows(nil)}; got != [3]bool{want.vm, want.metal, want.none} {
			t.Errorf("%s allows %v", body, got)
		}
		if got := [3]int{p.Rank(vm), p.Rank(metal), p.Rank(nil)}; got != [3]int{want.first, want.then, want.other} {
			t.Errorf("%s: ranks %v", body, got)
		}
	}
	var none *OwnerPools
	if !none.Allows(nil) || none.Rank(vm) != 0 {
		t.Error("no rule is any node")
	}
	for _, body := range []string{`{"allow":[]}`, `{"prefer":[]}`, `{"allow":[{}]}`, `{"prefer":[{"kind":"vm"},null]}`, `{"allow":[{"kind":"big"}]}`, `{"allow":[{"region":"eu"}]}`,
		`{"allow":[` + strings.Repeat(`{"kind":"vm"},`, MaxPools) + `{"kind":"vm"}]}`} {
		var p OwnerPools
		if err := json.Unmarshal([]byte(body), &p); err != nil {
			t.Fatal(err)
		}
		if p.Check() == nil {
			t.Errorf("%s was taken", body)
		}
	}
	if (NodeLabels{}).Match(nil) || vm.Match(NodeLabels{}) {
		t.Error("no label means no node")
	}
}
