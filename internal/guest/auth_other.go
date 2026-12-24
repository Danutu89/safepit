//go:build !linux

package guest

import "errors"

func authMount(string) error { return errors.New("agent sessions need Linux") }
