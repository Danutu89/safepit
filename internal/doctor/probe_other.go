//go:build !linux && !darwin

package doctor

import (
	"os"
	goruntime "runtime"
)

// NewProbe returns a minimal probe on platforms other than unix; Safepit does
// not target them, but the package still builds.
func NewProbe() Probe { return stubProbe{} }

type stubProbe struct{}

func (stubProbe) Platform() PlatformInfo {
	return PlatformInfo{GOOS: goruntime.GOOS, GOARCH: goruntime.GOARCH}
}
func (stubProbe) KVM() KVMState { return KVMState{} }
func (stubProbe) LookPath(name string) (string, error) {
	return "", os.ErrNotExist
}
func (stubProbe) Version(bin string) (string, error)        { return "", os.ErrNotExist }
func (stubProbe) Device(path string) DeviceState            { return DeviceState{} }
func (stubProbe) Stat(path string) FileState                { return FileState{} }
func (stubProbe) Dir(path string) DirState                  { return DirState{} }
func (stubProbe) Reflink(dir string) ReflinkState           { return ReflinkState{} }
func (stubProbe) Cgroups() CgroupState                      { return CgroupState{} }
func (stubProbe) CPUPressure() error                        { return os.ErrNotExist }
func (stubProbe) Writeback(dir string) WritebackState       { return WritebackState{} }
func (stubProbe) User() UserState                           { return UserState{} }
func (stubProbe) SelectRuntime(pref string) (string, error) { return selectRuntime(pref) }
