//go:build !linux

package guest

import "errors"

var errNoVolumes = errors.New("volumes need Linux")

func mountVolume(string) error   { return errNoVolumes }
func unmountVolume(string) error { return errNoVolumes }
func syncVolume(string) error    { return errNoVolumes }
