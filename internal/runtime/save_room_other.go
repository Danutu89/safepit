//go:build !linux

package runtime

import "os"

func dropCache(*os.File) {}
