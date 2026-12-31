package runtime

import (
	"fmt"
	"io"
	"io/fs"
	"strings"

	"github.com/Danutu89/safepit/internal/oci"
)

const guestAgentPath = "/sbin/guest-agent"

// completeSystem adds to the files of an image, in dir, what a sandbox needs to
// start: the agent, from the node's template, the init of a VM if that is not nil,
// and the places that the system expects.
func completeSystem(dir string, agent, init io.Reader) error {
	t, err := oci.NewTree(dir)
	if err != nil {
		return err
	}
	defer t.Close()
	for _, d := range []struct {
		path string
		mode fs.FileMode
	}{{"/proc", 0o555}, {"/sys", 0o555}, {"/dev", 0o755}, {"/run", 0o755}, {"/etc", 0o755}, {"/sbin", 0o755}, {"/root", 0o700},
		{"/tmp", 0o777 | fs.ModeSticky}, {"/workspace", 0o755}} {
		if err := t.Mkdir(d.path, d.mode); err != nil {
			return fmt.Errorf("runtime: %s: %w", d.path, err)
		}
	}
	for _, f := range []struct {
		path, text string
		always     bool
	}{
		// Names are resolved by the proxy: a server here would only cost time.
		{"/etc/resolv.conf", "", true},
		{"/etc/hosts", "127.0.0.1 localhost\n::1 localhost\n", false},
		{"/etc/passwd", "root:x:0:0:root:/root:/bin/sh\n", false},
		{"/etc/group", "root:x:0:\n", false},
	} {
		if !f.always && t.Exists(f.path) {
			continue
		}
		if err := t.WriteFile(f.path, strings.NewReader(f.text), 0o644); err != nil {
			return fmt.Errorf("runtime: %s: %w", f.path, err)
		}
	}
	if err := t.WriteFile(guestAgentPath, agent, 0o755); err != nil {
		return fmt.Errorf("runtime: the guest-agent: %w", err)
	}
	if init == nil {
		return nil
	}
	if err := t.WriteFile(guestInitPath, init, 0o755); err != nil {
		return fmt.Errorf("runtime: the init: %w", err)
	}
	return nil
}
