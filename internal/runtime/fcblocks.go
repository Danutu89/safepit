package runtime

import (
	"bytes"
	"os"
)

// What memory and disks that come in blocks have in common.

// The states of a block.
const (
	blockMissing = iota
	blockArriving
	blockThere
)

type dataRun struct{ from, to int }

// dataRuns lists the pages of b that are not all zero, neighbours together, and
// says how many bytes they are.
func dataRuns(b []byte) (runs []dataRun, data int) {
	page := os.Getpagesize()
	for from := 0; from < len(b); from += page {
		to := min(from+page, len(b))
		if allZero(b[from:to]) {
			continue
		}
		data += to - from
		if n := len(runs); n > 0 && runs[n-1].to == from {
			runs[n-1].to = to
		} else {
			runs = append(runs, dataRun{from, to})
		}
	}
	return runs, data
}

var zeroes [64 << 10]byte

func allZero(b []byte) bool {
	for len(b) > 0 {
		n := min(len(b), len(zeroes))
		if !bytes.Equal(b[:n], zeroes[:n]) {
			return false
		}
		b = b[n:]
	}
	return true
}
