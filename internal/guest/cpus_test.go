package guest

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

// fakeCPUs is a /sys/devices/system/cpu with these states; "" has no file online.
func fakeCPUs(t *testing.T, states ...string) (dir string, now func() string) {
	t.Helper()
	dir = t.TempDir()
	for i, s := range states {
		cpu := filepath.Join(dir, "cpu"+strconv.Itoa(i))
		if err := os.Mkdir(cpu, 0o755); err != nil {
			t.Fatal(err)
		}
		if s != "" {
			if err := os.WriteFile(filepath.Join(cpu, "online"), []byte(s+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, other := range []string{"cpufreq", "cpuidle", "power"} { // are there too
		if err := os.Mkdir(filepath.Join(dir, other), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir, func() string {
		var out []string
		for i := range states {
			b, err := os.ReadFile(filepath.Join(dir, "cpu"+strconv.Itoa(i), "online"))
			if err != nil {
				b = []byte("-")
			}
			out = append(out, strings.TrimSpace(string(b))[:1])
		}
		return strings.Join(out, "")
	}
}

func TestCPUsGoOnlineAndOffline(t *testing.T) {
	// The first CPU has a file on arm64 and none on x86.
	for _, first := range []string{"", "1"} {
		dir, now := fakeCPUs(t, first, "1", "0", "0")
		one := map[string]string{"": "-", "1": "1"}[first]
		for _, step := range []struct {
			want int
			is   string
		}{{4, "111"}, {3, "110"}, {1, "000"}, {1, "000"}, {2, "100"}} {
			st, err := setCPUs(dir, step.want)
			if err != nil || st != (proto.CPUsStatus{Online: step.want, Present: 4}) || now() != one+step.is {
				t.Fatalf("%d: %+v, %v, the files say %s", step.want, st, err, now())
			}
		}
		if _, err := setCPUs(dir, 5); !errors.Is(err, errFewCPUs) || now() != one+"100" {
			t.Fatalf("5 of 4: %v, %s", err, now())
		}
	}
}

func TestCPUsOfAKernelWithoutHotplug(t *testing.T) {
	dir, _ := fakeCPUs(t, "", "", "")
	if st, err := setCPUs(dir, 3); err != nil || st.Online != 3 {
		t.Fatalf("all of them: %+v, %v", st, err)
	}
	if st, err := setCPUs(dir, 1); err == nil || st.Online != 3 {
		t.Fatalf("it says %+v, %v", st, err)
	}
}

func TestCPUsOverTheAPI(t *testing.T) {
	s, c := newTestGuest(t)
	code := func(n int) int {
		_, err := c.SetCPUs(t.Context(), proto.CPUsRequest{VCPUs: n})
		var se *StatusError
		if !errors.As(err, &se) {
			t.Fatalf("%d: %v", n, err)
		}
		return se.Code
	}
	// An agent that runs on somebody's machine leaves its CPUs alone.
	if got := code(1); got != http.StatusConflict {
		t.Errorf("not in a VM: %d", got)
	}
	s.cfg.System = true
	var now func() string
	s.cpuDir, now = fakeCPUs(t, "", "0")
	before := s.lastActivity.Load()
	for n, want := range map[int]int{0: http.StatusBadRequest, -1: http.StatusBadRequest, 3: http.StatusConflict} {
		if got := code(n); got != want {
			t.Errorf("%d CPUs: %d, want %d", n, got, want)
		}
	}
	if st, err := c.SetCPUs(t.Context(), proto.CPUsRequest{VCPUs: 2}); err != nil || st.Online != 2 || now() != "-1" {
		t.Fatalf("%+v, %v, %s", st, err, now())
	}
	if s.lastActivity.Load() != before {
		t.Error("it counts as activity: it would keep the sandbox awake")
	}
}
