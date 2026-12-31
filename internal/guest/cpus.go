package guest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/Danutu89/safepit/internal/proto"
)

// The VM of a sandbox that can grow has more CPUs than the sandbox. The kernel
// boots with the others offline, and the node says how many to use.

const cpuDir = "/sys/devices/system/cpu"

func (s *Server) handleSystemCPUs(w http.ResponseWriter, r *http.Request) {
	var req proto.CPUsRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.VCPUs < 1 {
		writeErr(w, http.StatusBadRequest, "vcpus must be at least 1")
		return
	}
	if !s.cfg.System {
		// They are those of the machine this runs on, not a sandbox's.
		writeErr(w, http.StatusConflict, "this sandbox has no CPUs of its own")
		return
	}
	s.cpuMu.Lock()
	defer s.cpuMu.Unlock()
	st, err := setCPUs(s.cpuDir, req.VCPUs)
	if errors.Is(err, errFewCPUs) {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

var errFewCPUs = errors.New("the VM has fewer CPUs")

// setCPUs brings the first want CPUs in dir online and takes the others offline.
// The first one always stays: x86 has no way to stop it.
func setCPUs(dir string, want int) (st proto.CPUsStatus, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return st, err
	}
	var cpus []int
	for _, e := range entries {
		if n, err := strconv.Atoi(strings.TrimPrefix(e.Name(), "cpu")); err == nil && strings.HasPrefix(e.Name(), "cpu") && n >= 0 {
			cpus = append(cpus, n)
		}
	}
	slices.Sort(cpus)
	st.Present = len(cpus)
	if want > len(cpus) {
		return st, fmt.Errorf("%w than %d: it has %d", errFewCPUs, want, len(cpus))
	}
	var errs []error
	for i, n := range cpus {
		on, err := switchCPU(filepath.Join(dir, "cpu"+strconv.Itoa(n), "online"), i == 0, i < want)
		if err != nil {
			errs = append(errs, fmt.Errorf("CPU %d: %w", n, err))
		}
		if on {
			st.Online++
		}
	}
	return st, errors.Join(errs...)
}

// switchCPU writes the file only when it says something else: that is much work
// for the kernel. It returns whether the CPU is online now.
func switchCPU(path string, first, want bool) (on bool, err error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		// It can't be switched: the first one of most machines, or all of them in a
		// kernel without CPU hotplug.
		if first || want {
			return true, nil
		}
		return true, errors.New("this kernel can't take it offline")
	}
	if err != nil {
		return false, err
	}
	on = string(bytes.TrimSpace(b)) == "1"
	if on == want || first && on {
		return on, nil
	}
	to := "0"
	if want {
		to = "1"
	}
	fh, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return on, err
	}
	_, err = fh.WriteString(to)
	if err := errors.Join(err, fh.Close()); err != nil {
		return on, err
	}
	return want, nil
}

// SetCPUs has the guest use this many CPUs.
func (c *Client) SetCPUs(ctx context.Context, req proto.CPUsRequest) (st proto.CPUsStatus, err error) {
	b, _ := json.Marshal(req)
	err = c.do(ctx, http.MethodPost, "/v1/system/cpus", nil, bytes.NewReader(b), &st)
	return st, err
}
