package guest

import (
	"bufio"
	"cmp"
	"os"
	"strconv"
	"strings"
)

// memory is what the kernel of the guest has, in MiB, and what is used of it: not
// its caches, which it gives back to who asks. 0 and 0 when it is the kernel of
// somebody's machine, or doesn't say.
func (s *Server) memory() (total, used int) {
	if !s.cfg.System {
		return 0, 0
	}
	f, err := os.Open(cmp.Or(s.memInfo, "/proc/meminfo"))
	if err != nil {
		return 0, 0
	}
	defer f.Close()
	has := map[string]int{"MemTotal:": -1, "MemAvailable:": -1}
	for lines := bufio.NewScanner(f); lines.Scan(); {
		w := strings.Fields(lines.Text())
		if len(w) != 3 || w[2] != "kB" || has[w[0]] != -1 {
			continue
		}
		if kb, err := strconv.ParseInt(w[1], 10, 64); err == nil && kb >= 0 {
			has[w[0]] = int(kb >> 10)
		}
	}
	total, left := has["MemTotal:"], has["MemAvailable:"]
	if total <= 0 || left < 0 || left > total {
		return 0, 0
	}
	return total, total - left
}
