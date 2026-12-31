package main

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// idlePauseFlag is --idle-pause of one sandbox (IdleLimits.IdlePauseSec).
func idlePauseFlag(fs *flag.FlagSet, set func(sec int)) {
	fs.Func("idle-pause", "pause it after so long without a call, e.g. 30m; never; or default: the time of the server", func(s string) error {
		switch s {
		case "never":
			set(proto.NeverPause)
		case "default":
			set(0)
		default:
			sec, err := seconds(s)
			if err != nil {
				return errors.New("want a time of at least 1s, like 30m, or never or default")
			}
			set(sec)
		}
		return nil
	})
}

func seconds(s string) (int, error) {
	d, err := time.ParseDuration(s)
	if err != nil || d < time.Second || d%time.Second != 0 {
		return 0, errors.New("want whole seconds, at least 1s, like 90s or 2h")
	}
	return int(d / time.Second), nil
}

// ---- the limits of an owner that are two times ----

// ownerTimeFlags adds those of sp owner set. Each change is made once the limits
// of the owner are read.
func ownerTimeFlags(fs *flag.FlagSet, changes *[]func(*store.OwnerLimits)) {
	pair := func(s string) (from, to string) {
		if from, to, ok := strings.Cut(s, ".."); ok {
			return from, to
		}
		return s, s
	}
	fs.Func("idle-pause", "after how long an idle sandbox is paused: a time like 30m, LEAST..MOST, or LEAST..never when a sandbox may do without; unset = as it asks", func(s string) error {
		var p *proto.IdlePause
		if s != "unset" {
			least, most := pair(s)
			p = &proto.IdlePause{CanDisable: most == "never"}
			var err, err2 error
			if least != "0" {
				p.MinSec, err = seconds(least)
			}
			if !p.CanDisable {
				p.MaxSec, err2 = seconds(most)
			}
			if err := cmp.Or(err, err2); err != nil {
				return err
			}
		}
		*changes = append(*changes, func(l *store.OwnerLimits) { l.IdlePause = p })
		return nil
	})
	fs.Func("max-run", "how long a sandbox runs until it is paused: a time like 8h, or 2h..8h for 2h from the start and from each call, 8h at most; unset = no limit", func(s string) error {
		var m *proto.MaxRun
		if s != "unset" {
			start, most := pair(s)
			from, err := seconds(start)
			to, err2 := seconds(most)
			if err := cmp.Or(err, err2); err != nil {
				return err
			}
			m = &proto.MaxRun{StartSec: from, MostSec: to}
		}
		*changes = append(*changes, func(l *store.OwnerLimits) { l.MaxRun = m })
		return nil
	})
}

// ownerCPUFlag adds --cpu of sp owner set, as ownerTimeFlags does.
func ownerCPUFlag(fs *flag.FlagSet, changes *[]func(*store.OwnerLimits)) {
	fs.Func("cpu", "shared = a sandbox that uses too much gets fewer vCPUs for a while; unset = each keeps its own, also one that has fewer now", func(s string) error {
		switch s {
		case "unset":
			s = ""
		case proto.CPUShared:
		default:
			return errors.New("want shared or unset")
		}
		*changes = append(*changes, func(l *store.OwnerLimits) { l.CPU = s })
		return nil
	})
}

// ownerEgressFlag adds --egress-rate and --own-nodes-rate of sp owner set, as
// ownerTimeFlags does.
func ownerEgressFlag(fs *flag.FlagSet, changes *[]func(*store.OwnerLimits)) {
	rate := func(name, about string, field func(*store.OwnerLimits) **proto.EgressRate) {
		fs.Func(name, about+", in MB a second, and after a comma how many MiB pass at full speed before that, like 6.25,512; unset = no limit", func(s string) error {
			var r *proto.EgressRate
			if s != "unset" {
				rate, burst, _ := strings.Cut(s, ",")
				mb, err := strconv.ParseFloat(rate, 64)
				mib, err2 := strconv.ParseInt(cmp.Or(burst, "0"), 10, 32)
				if err != nil || err2 != nil || !(mb*1e6 >= proto.MinEgressRate && mb*1e6 <= proto.MaxEgressBytes) || mib < 0 {
					return errors.New("want MB a second and MiB, like 6.25,512, or unset")
				}
				r = &proto.EgressRate{BytesPerSec: int64(math.Round(mb * 1e6)), BurstBytes: mib << 20}
			}
			*changes = append(*changes, func(l *store.OwnerLimits) { *field(l) = r })
			return nil
		})
	}
	rate("egress-rate", "how fast data leaves a sandbox", func(l *store.OwnerLimits) **proto.EgressRate { return &l.EgressRate })
	rate("own-nodes-rate", "how fast data passes through this server to and from the owner's own nodes, all together", func(l *store.OwnerLimits) **proto.EgressRate { return &l.OwnNodesRate })
}

func ownerTimes(l store.OwnerLimits) (out []string) {
	span := func(sec int) string {
		s := (time.Duration(sec) * time.Second).String()
		if strings.HasSuffix(s, "m0s") {
			s = strings.TrimSuffix(s, "0s")
		}
		if strings.HasSuffix(s, "h0m") {
			s = strings.TrimSuffix(s, "0m")
		}
		return s
	}
	if p := l.IdlePause; p != nil {
		most := "never"
		if !p.CanDisable || p.MaxSec > 0 {
			most = span(p.MaxSec)
		}
		out = append(out, fmt.Sprintf("idle-pause=%s..%s", span(p.MinSec), most))
	}
	if m := l.MaxRun; m != nil {
		out = append(out, fmt.Sprintf("max-run=%s..%s", span(m.StartSec), span(m.MostSec)))
	}
	if l.CPU != "" {
		out = append(out, "cpu="+l.CPU)
	}
	for _, r := range []struct {
		flag string
		rate *proto.EgressRate
	}{{"egress-rate", l.EgressRate}, {"own-nodes-rate", l.OwnNodesRate}} {
		if r.rate != nil {
			f := func(n float64) string { return strconv.FormatFloat(n, 'f', -1, 64) }
			out = append(out, r.flag+"="+f(float64(r.rate.BytesPerSec)/1e6)+","+f(float64(r.rate.BurstBytes)/(1<<20)))
		}
	}
	return out
}
