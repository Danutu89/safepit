package main

import (
	"errors"
	"flag"

	"github.com/Danutu89/safepit/internal/proto"
)

// restartFlag adds --restart to fs; "" when it is not given.
func restartFlag(fs *flag.FlagSet) *string {
	policy := new(string)
	fs.Func("restart", "always: when its server restarts or its machine ends, boot it again on its disk, without what was in memory, and never pause it for being idle (Firecracker only); no: don't", func(s string) error {
		if s != proto.RestartNo && s != proto.RestartAlways {
			return errors.New("want no or always")
		}
		*policy = s
		return nil
	})
	return policy
}
