//go:build !linux

package main

import "os"

// dropFromCache does nothing here: only Linux runs nodes.
func dropFromCache(*os.File) {}
