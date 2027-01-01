//go:build linux || darwin

package doctor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	sprt "github.com/Danutu89/safepit/internal/runtime"
)

// unixProbe is the real Probe for Linux and macOS.
type unixProbe struct{}

// Linux constants that golang.org/x/sys/unix does not have on macOS.
const (
	capSysAdmin = 21 // CAP_SYS_ADMIN
	readOnlyFS  = 1  // ST_RDONLY
)

// NewProbe returns the real host probe.
func NewProbe() Probe { return unixProbe{} }

func (unixProbe) Platform() PlatformInfo {
	var uts unix.Utsname
	var kernel string
	if err := unix.Uname(&uts); err == nil {
		kernel = strings.TrimRight(string(uts.Release[:]), "\x00")
	}
	return PlatformInfo{GOOS: goruntime.GOOS, GOARCH: goruntime.GOARCH, Kernel: kernel}
}

func (unixProbe) KVM() KVMState {
	if _, err := os.Stat("/dev/kvm"); err != nil {
		return KVMState{Present: false}
	}
	return KVMState{Present: true, Err: sprt.KVMAvailable()}
}

func (unixProbe) LookPath(name string) (string, error) {
	return exec.LookPath(name)
}

func (unixProbe) Version(bin string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--version").CombinedOutput()
	msg := strings.TrimSpace(string(out))
	if err != nil {
		if msg != "" {
			return "", fmt.Errorf("%w: %s", err, msg)
		}
		return "", err
	}
	return msg, nil
}

func (unixProbe) Device(path string) DeviceState {
	if _, err := os.Stat(path); err != nil {
		return DeviceState{Present: false}
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return DeviceState{Present: true, Err: err}
	}
	_ = f.Close()
	return DeviceState{Present: true}
}

func (unixProbe) Stat(path string) FileState {
	fi, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return FileState{Exists: false}
		}
		return FileState{Err: err}
	}
	return FileState{Exists: true, IsDir: fi.IsDir(), Size: fi.Size()}
}

func (unixProbe) Dir(path string) DirState {
	st := DirState{}
	fi, err := os.Stat(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			st.Err = err
		}
		if nearest := nearestExisting(path); nearest != "" {
			if free, fs, ferr := statFS(nearest); ferr == nil {
				st.FreeBytes, st.Filesystem = free, fs
			}
		}
		return st
	}
	if !fi.IsDir() {
		st.Exists = true
		st.Err = errors.New("not a directory")
		return st
	}
	st.Exists = true
	if err := unix.Access(path, unix.W_OK); err != nil {
		st.Err = err
	} else {
		st.Writable = true
	}
	if free, fs, err := statFS(path); err != nil {
		if st.Err == nil {
			st.Err = err
		}
	} else {
		st.FreeBytes, st.Filesystem = free, fs
	}
	return st
}

func (unixProbe) Reflink(dir string) ReflinkState {
	target := nearestExisting(dir)
	if target == "" {
		return ReflinkState{}
	}
	_, fs, err := statFS(target)
	if err != nil {
		return ReflinkState{}
	}
	return reflinkForFS(fs)
}

func (unixProbe) Cgroups() CgroupState {
	b, err := os.ReadFile("/sys/fs/cgroup/cgroup.controllers")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return CgroupState{V2: false}
		}
		return CgroupState{V2: false, Err: err}
	}
	var st unix.Statfs_t
	readOnly := unix.Statfs("/sys/fs/cgroup", &st) == nil && uint64(st.Flags)&readOnlyFS != 0
	return CgroupState{V2: true, ReadOnly: readOnly, Controllers: strings.Fields(string(b))}
}

func (unixProbe) User() UserState {
	u := UserState{Root: os.Geteuid() == 0}
	status, _ := os.ReadFile("/proc/self/status")
	for line := range strings.Lines(string(status)) {
		if caps, ok := strings.CutPrefix(line, "CapEff:"); ok {
			bits, err := strconv.ParseUint(strings.TrimSpace(caps), 16, 64)
			u.Mount = err == nil && bits&(1<<capSysAdmin) != 0
		}
	}
	return u
}

func (unixProbe) CPUPressure() error {
	b, err := os.ReadFile("/proc/pressure/cpu") // it can be there and fail, with psi=0
	if err == nil && !strings.Contains(string(b), "avg60=") {
		err = errors.New("/proc/pressure/cpu has no avg60")
	}
	return err
}

func (unixProbe) Writeback(dir string) WritebackState { return writeback(nearestExisting(dir)) }

func (unixProbe) SelectRuntime(pref string) (string, error) { return selectRuntime(pref) }

func nearestExisting(path string) string {
	if path == "" {
		return ""
	}
	for {
		if _, err := os.Stat(path); err == nil {
			return path
		}
		parent := filepath.Dir(path)
		if parent == path {
			return ""
		}
		path = parent
	}
}
