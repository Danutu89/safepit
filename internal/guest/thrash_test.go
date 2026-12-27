package guest

import (
	"slices"
	"testing"
	"time"
)

func TestThrash(t *testing.T) {
	type window struct {
		after     time.Duration
		available uint64 // of 1000
	}
	low, w := uint64(10), thrashWindow
	for name, c := range map[string]struct {
		windows []window
		want    []bool
	}{
		"a hang":            {[]window{{0, low}, {w, low}, {w, low}}, []bool{false, false, true}},
		"goes on":           {[]window{{0, low}, {w, low}, {w, low}, {w, low}, {w, low}, {w, low}}, []bool{false, false, true, false, false, true}},
		"busy moments":      {[]window{{0, low}, {w, low}, {time.Minute, low}, {w, low}}, []bool{false, false, false, false}},
		"memory left":       {[]window{{0, 51}, {w, 51}, {w, 51}, {w, 51}}, []bool{false, false, false, false}},
		"some came back":    {[]window{{0, low}, {w, low}, {w, 500}, {w, low}}, []bool{false, false, false, false}},
		"exactly the limit": {[]window{{0, 50}, {w, 50}, {w, 50}}, []bool{false, false, true}},
	} {
		t.Run(name, func(t *testing.T) {
			var th thrash
			var got []bool
			now := time.Now()
			for _, win := range c.windows {
				now = now.Add(win.after)
				got = append(got, th.stalled(now, win.available, 1000))
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}
