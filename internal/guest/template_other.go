//go:build !linux

package guest

import "context"

// TemplateBoot is always false: only Linux guests are microVMs.
func TemplateBoot() bool { return false }

func prepareTemplate(context.Context) error { return errSystemSyncUnsupported }

func setHostname(string) error { return errSystemSyncUnsupported }
