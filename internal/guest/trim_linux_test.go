//go:build linux

package guest

import (
	"context"
	"math"
	"slices"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/Danutu89/safepit/internal/proto"
)

func TestTrimPieces(t *testing.T) {
	const gib = 1 << 30
	for name, c := range map[string]struct {
		size   uint64
		answer map[int]error // of the n-th call; else nil
		stop   int           // ctx ends during this call
		starts []uint64
		want   proto.TrimResponse
		fails  bool
	}{
		"small":            {size: 100 << 20, starts: []uint64{0}, want: proto.TrimResponse{Supported: true, Done: true, Bytes: 10}},
		"a whole piece":    {size: gib, starts: []uint64{0}, want: proto.TrimResponse{Supported: true, Done: true, Bytes: 10}},
		"pieces":           {size: 2*gib + 1, starts: []uint64{0, gib, 2 * gib}, want: proto.TrimResponse{Supported: true, Done: true, Bytes: 30}},
		"interrupted":      {size: 2 * gib, answer: map[int]error{1: unix.EINTR}, starts: []uint64{0, 0, gib}, want: proto.TrimResponse{Supported: true, Done: true, Bytes: 20}},
		"out of time":      {size: 9 * gib, stop: 2, starts: []uint64{0, gib}, want: proto.TrimResponse{Supported: true, Bytes: 20}},
		"no discards":      {size: gib, answer: map[int]error{1: unix.EOPNOTSUPP}, starts: []uint64{0}},
		"no such ioctl":    {size: gib, answer: map[int]error{1: unix.ENOTTY}, starts: []uint64{0}},
		"the disk refuses": {size: 3 * gib, answer: map[int]error{2: unix.EIO}, starts: []uint64{0, gib}, want: proto.TrimResponse{Supported: true, Bytes: 10}, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var starts []uint64
			got, err := trimPieces(ctx, c.size, func(r *fstrimRange) error {
				starts = append(starts, r.start)
				if last := r.start+gib >= c.size; last && r.len != math.MaxUint64-r.start || !last && r.len != gib {
					t.Errorf("the piece at %d has %d bytes", r.start, r.len)
				}
				if len(starts) == c.stop {
					cancel()
				}
				r.len = 10
				return c.answer[len(starts)]
			})
			if got != c.want || (err != nil) != c.fails {
				t.Errorf("%+v %v, want %+v", got, err, c.want)
			}
			if !slices.Equal(starts, c.starts) {
				t.Errorf("trimmed at %v, want %v", starts, c.starts)
			}
		})
	}
}
