package templates

import "golang.org/x/sys/unix"

// For the tests: a server with these runtimes is a Linux one.

func exchange(a, b string) error { return unix.RenamexNp(a, b, unix.RENAME_SWAP) }

func flush(string) error { return nil }
