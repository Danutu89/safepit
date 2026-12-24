//go:build !linux && !darwin

package guest

// listProcs: this system's processes aren't looked at.
func listProcs() []procStat { return nil }

func listGroups(map[int]bool) []procStat { return nil }
