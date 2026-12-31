package node

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
)

// CPUPressureFile is where Linux says how long programs wait for a CPU.
const CPUPressureFile = "/proc/pressure/cpu"

// procLoad reads the load of this machine from /proc, which is that of the
// whole machine in a container too.
type procLoad struct {
	pressure, stat string // files

	at         time.Time
	idle, all  float64 // of the CPUs since the machine started
	free       float64 // of the last minute, once known
	freeKnown  bool
	sinceStart bool
}

func newProcLoad() *procLoad { return &procLoad{pressure: CPUPressureFile, stat: "/proc/stat"} }

// overAMinute is how much of what was before is still in the average after d.
func overAMinute(d time.Duration) float64 { return math.Exp(-d.Seconds() / 60) }

func (p *procLoad) look(now time.Time) (l cpuLoad, err error) {
	b, err := os.ReadFile(p.pressure)
	if err != nil {
		return l, err
	}
	if l.pressure, err = ParseCPUPressure(b); err != nil {
		return l, err
	}
	if b, err = os.ReadFile(p.stat); err != nil {
		return l, err
	}
	idle, all, cpus, err := cpuTimes(b)
	if err != nil {
		return l, err
	}
	if p.sinceStart && all > p.all {
		free, old := 100*max(0, idle-p.idle)/(all-p.all), overAMinute(now.Sub(p.at))
		if !p.freeKnown {
			old = 0
		}
		p.free, p.freeKnown = p.free*old+free*(1-old), true
	}
	p.at, p.idle, p.all, p.sinceStart = now, idle, all, true
	if l.free, l.cpus = p.free, cpus; !p.freeKnown {
		l.free = 100
	}
	return l, nil
}

// ParseCPUPressure is the avg60 of the line "some" of CPUPressureFile.
func ParseCPUPressure(b []byte) (float64, error) {
	for line := range bytes.Lines(b) {
		f := strings.Fields(string(line))
		if len(f) == 0 || f[0] != "some" {
			continue
		}
		for _, v := range f[1:] {
			if avg, ok := strings.CutPrefix(v, "avg60="); ok {
				return strconv.ParseFloat(avg, 64)
			}
		}
	}
	return 0, fmt.Errorf("%s has no avg60", CPUPressureFile)
}

// cpuTimes are the idle time and all the time of the CPUs in /proc/stat, and how
// many there are.
func cpuTimes(b []byte) (idle, all float64, cpus int, err error) {
	for line := range bytes.Lines(b) {
		f := strings.Fields(string(line))
		if len(f) == 0 || !strings.HasPrefix(f[0], "cpu") {
			continue
		}
		if f[0] != "cpu" {
			cpus++
			continue
		}
		// user nice system idle iowait irq softirq steal; those of guests are in
		// user already.
		for i, v := range f[1:min(len(f), 9)] {
			t, err := strconv.ParseFloat(v, 64)
			if err != nil {
				return 0, 0, 0, err
			}
			if all += t; i == 3 || i == 4 {
				idle += t
			}
		}
	}
	if all == 0 || cpus == 0 {
		return 0, 0, 0, errors.New("/proc/stat has no times of the CPUs")
	}
	return idle, all, cpus, nil
}
