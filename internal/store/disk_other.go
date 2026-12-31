//go:build !linux && !darwin

package store

import "math"

// freeDisk: not known here. A copy that doesn't fit fails by itself.
var freeDisk = func(string) (uint64, error) { return math.MaxUint64, nil }
