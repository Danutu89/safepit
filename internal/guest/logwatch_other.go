//go:build !linux

package guest

// newLogWatch: a sandbox is always Linux; only the local runtime runs elsewhere.
func newLogWatch(func()) logWatch { return nil }
