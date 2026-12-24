package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"text/tabwriter"
)

// verdicts of a comparison.
const (
	vBetter  = "better"
	vWorse   = "WORSE"
	vSame    = "same"
	vUnclear = "unclear" // the rounds overlap: noise or a small change
	vFew     = "too few rounds"
)

// comparison of one metric of one scenario. The gain is how many times better
// NEW is: 10 means ten times faster, fewer or smaller, 0.5 twice as bad.
type comparison struct {
	Old, New float64 // medians
	Gain     float64 // of the medians
	// Sure is the gain between the closest rounds of the two sides: the best
	// of OLD against the worst of NEW. A target of 10x is met for sure when
	// Sure is at least 10.
	Sure    float64
	P       float64 // two-sided Mann-Whitney
	Verdict string
}

// alpha is the largest p that counts as a difference. With 5 rounds a side
// and no overlap p is 0.008; 4 a side are the fewest that can get under 0.05.
const alpha = 0.05

func compareRounds(old, new []float64, higher bool, tolerance float64) comparison {
	c := comparison{Old: median(old), New: median(new)}
	gain := func(o, n float64) float64 {
		if higher {
			o, n = n, o
		}
		if o == n {
			return 1
		}
		if n == 0 {
			return math.Inf(1)
		}
		return o / n
	}
	c.Gain = gain(c.Old, c.New)
	if higher {
		c.Sure = gain(slices.Max(old), slices.Min(new))
	} else {
		c.Sure = gain(slices.Min(old), slices.Max(new))
	}
	c.P = mannWhitney(old, new)
	switch small := c.Gain < 1+tolerance && c.Gain > 1/(1+tolerance); {
	case c.P > alpha && mannWhitneyFloor(len(old), len(new)) > alpha:
		c.Verdict = vFew
	case small:
		c.Verdict = vSame
	case c.P > alpha:
		c.Verdict = vUnclear
	case c.Gain > 1:
		c.Verdict = vBetter
	default:
		c.Verdict = vWorse
	}
	return c
}

// mannWhitney is the exact two-sided p-value: the share of the ways to split
// the pooled values in two groups of these sizes that differ at least as much.
// Ties count half, which keeps it exact as a permutation test.
func mannWhitney(a, b []float64) float64 {
	pool := slices.Concat(a, b)
	// Twice the rank of each value, so that ties stay whole numbers.
	rank := make([]int, len(pool))
	for i, x := range pool {
		for _, y := range pool {
			switch {
			case y < x:
				rank[i] += 2
			case y == x:
				rank[i]++
			}
		}
	}
	mid, sum := 0, 0
	for i, r := range rank {
		mid += r * len(a)
		if i < len(a) {
			sum += r
		}
	}
	// ways[k][s]: subsets of k values whose ranks add up to s.
	ways := make([]map[int]float64, len(a)+1)
	for k := range ways {
		ways[k] = map[int]float64{}
	}
	ways[0][0] = 1
	for _, r := range rank {
		for k := len(a); k > 0; k-- {
			for s, n := range ways[k-1] {
				ways[k][s+r] += n
			}
		}
	}
	dist := func(s int) int { return max(s*len(pool)-mid, mid-s*len(pool)) }
	var extreme, all float64
	for s, n := range ways[len(a)] {
		all += n
		if dist(s) >= dist(sum) {
			extreme += n
		}
	}
	return extreme / all
}

// mannWhitneyFloor is the smallest p that groups of these sizes can give.
func mannWhitneyFloor(n, m int) float64 {
	a, b := make([]float64, n), make([]float64, m)
	for i := range a {
		a[i] = float64(i)
	}
	for i := range b {
		b[i] = float64(n + i)
	}
	return mannWhitney(a, b)
}

func cmdCompare(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("compare", flag.ExitOnError)
	tolerance := fs.Float64("tolerance", 5, "percent of change of a median that never counts")
	only := fs.String("metrics", "p50_ms,p99_ms,ops_s,mb_s,cpu_us_op,allocs_op,disk_kb_op,mem_kb", "metrics to compare")
	all := fs.Bool("all", false, "also print what did not change")
	strict := fs.Bool("fail", false, "exit with an error when something is worse")
	fs.Parse(args)
	if fs.NArg() != 2 {
		return errors.New("compare: two reports expected: OLD NEW")
	}
	old, err := loadPooled(fs.Arg(0))
	if err != nil {
		return err
	}
	new, err := loadPooled(fs.Arg(1))
	if err != nil {
		return err
	}
	worse := compareReports(old, new, strings.Split(*only, ","), *tolerance/100, *all, out)
	if *strict && worse > 0 {
		return fmt.Errorf("%d metrics are worse", worse)
	}
	return nil
}

func compareReports(old, new *report, only []string, tolerance float64, all bool, out io.Writer) (worse int) {
	if old.Runtime != new.Runtime || old.Store != new.Store || old.Machine != new.Machine {
		fmt.Fprintf(out, "WARNING: different setups: %s/%s on %+v, then %s/%s on %+v\n",
			old.Runtime, old.Store, old.Machine, new.Runtime, new.Store, new.Machine)
	}
	fmt.Fprintf(out, "old %s, new %s; gain = times better (medians), sure = best old round against worst new round\n", old.Commit, new.Commit)
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "scenario\tmetric\told\tnew\tgain\tsure\tp\tverdict")
	hidden := 0
	for _, o := range old.Results {
		i := slices.IndexFunc(new.Results, func(n *result) bool { return n.Name == o.Name })
		if i < 0 {
			fmt.Fprintf(w, "%s\t\t\t\t\t\t\tonly in old\n", o.Name)
			continue
		}
		n := new.Results[i]
		if n.Errors > o.Errors {
			worse++
			fmt.Fprintf(w, "%s\terrors\t%d\t%d\t\t\t\t%s\n", o.Name, o.Errors, n.Errors, vWorse)
		}
		for _, m := range metrics {
			a, b := o.values(m.name), n.values(m.name)
			if !slices.Contains(only, m.name) || len(a) == 0 || len(b) == 0 {
				continue
			}
			c := compareRounds(a, b, m.higher, tolerance)
			// These run the same code on both sides: they tell the machines
			// apart, not the versions.
			machine := strings.HasPrefix(o.Name, "machine/")
			if machine && (c.Verdict == vWorse || c.Verdict == vBetter) {
				c.Verdict = "the machine itself differs"
			}
			if c.Verdict == vWorse {
				worse++
			}
			if !all && (c.Verdict == vSame || c.Verdict == vUnclear) {
				hidden++
				continue
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%sx\t%sx\t%.3f\t%s\n", o.Name, m.name, num(c.Old), num(c.New), num(c.Gain), num(c.Sure), c.P, c.Verdict)
		}
	}
	w.Flush()
	if hidden > 0 {
		fmt.Fprintf(out, "%d metrics are the same or within the noise (-all prints them)\n", hidden)
	}
	return worse
}
