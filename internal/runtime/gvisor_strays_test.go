package runtime

import (
	"strings"
	"testing"
)

func TestGVisorStraysAreThisNodes(t *testing.T) {
	s := gvStrays{dataDir: "/data/containers", runsc: "/opt/gv/runsc"}
	g := &GVisor{DataDir: "/data/containers"}
	line := func(args ...string) string { return strings.Join(args, "\x00") + "\x00" }
	for want, lines := range map[string][]string{
		"sb1": {
			line(append([]string{"runsc-sandbox"}, g.newInst(Spec{ID: "sb1"}).args("boot", "sb1")...)...),
			line("runsc", "create", "--overlay2=root:dir=/data/containers/sb1/overlay,size=1m"),
		},
		"": {
			"",
			line("runsc", "create", "--bundle", "/data/containers/sb1/bundle", "sb1"),
			line("runsc", "--overlay2=root:dir=/data/containers2/sb1/overlay,size=1m"),
			line("runsc", "--overlay2=root:dir=/other/data/containers/sb1/overlay,size=1m"),
			line("runsc", "--overlay2=root:dir=/data/containers/sb1/more/overlay,size=1m"),
			line("runsc", "--overlay2=root:dir=/data/containers/../x/overlay,size=1m"),
			line("runsc", "--overlay2=root:dir=/data/containers/overlay,size=1m"),
			line("runsc", "--overlay2=root:dir=/data/containers/sb1/overlay2,size=1m"),
			line("sh", "-c", "runsc --overlay2=root:dir=/data/containers/sb1/overlay,size=1m"),
		},
	} {
		for _, l := range lines {
			if got := s.owner(l); got != want {
				t.Errorf("%q is of %q, want %q", l, got, want)
			}
		}
	}
	for exe, want := range map[string]bool{
		"/opt/gv/runsc":                              true,
		"/opt/gv/runsc (deleted)":                    true,
		"/opt/gv/gvisor-bin/gvisor_sentry":           true,
		"/opt/gv/gvisor-bin/gvisor_sentry (deleted)": true,
		"":                                      false,
		"/usr/bin/runsc":                        false,
		"/opt/gv/runsc2":                        false,
		"/opt/gv/sp":                            false,
		"/opt/other/gvisor-bin/gvisor_sentry":   false,
		"/opt/gv/gvisor-bin/more/gvisor_sentry": false,
	} {
		if got := s.runs(exe); got != want {
			t.Errorf("%q is runsc: %v", exe, got)
		}
	}
}
