package gateway

import (
	"slices"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func TestEgressRate(t *testing.T) {
	s, n := guardServer(t, store.NewMemory(), nil)
	for _, l := range []string{`{}`, `{"burst_bytes":1}`, `{"bytes_per_sec":1023,"burst_bytes":1}`, `{"bytes_per_sec":1024,"burst_bytes":-1}`,
		`{"bytes_per_sec":9000000000000000000,"burst_bytes":1}`, `{"bytes_per_sec":6250000,"burst_bytes":9000000000000000000}`, `{"bytes_per_sec":6250000,"other":1}`} {
		s.admCode(400, "invalid_request", "PATCH", "/admin/v1/owners/a", `{"limits":{"egress_rate":`+l+`}}`)
	}
	want := proto.EgressRate{BytesPerSec: 6250000, BurstBytes: 536870912}
	const limits = `{"limits":{"egress_rate":{"bytes_per_sec":6250000,"burst_bytes":536870912}}}`
	if o := s.setOwner("a", limits); *o.Limits.EgressRate != want {
		t.Errorf("%+v", o.Limits.EgressRate)
	}
	id, other := s.make("a", `{}`), s.make("b", `{}`)
	until(t, "the node told", func() bool { r := n.guard(id).Egress; return r != nil && *r == want })
	if g := n.guard(other); g.Egress != nil {
		t.Errorf("a sandbox of somebody else: %+v", g)
	}
	s.setOwner("a", `{"limits":{}}`)
	until(t, "the node told that it is gone", func() bool { return n.guard(id).Egress == nil })

	// Who has a rate gets no sandbox where nobody sees to it.
	s.setOwner("a", limits)
	s.features(slices.DeleteFunc(slices.Clone(proto.NodeFeatures), func(f string) bool { return f == proto.NodeFeatureGuardEgress })...)
	s.refused(409, proto.CodeNodeTooOld, "a", "POST", "/v1/sandboxes", `{}`)
	s.make("b", `{}`)
	s.features(proto.NodeFeatures...)
	s.make("a", `{}`)
}
