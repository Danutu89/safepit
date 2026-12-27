//go:build !linux

package guest

import "os"

// openElsewhere isn't known here. A sandbox is always Linux; only the local
// runtime runs elsewhere.
func openElsewhere(f *os.File) bool { return false }
