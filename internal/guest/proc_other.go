//go:build !unix

package guest

import (
	"errors"
	"os"
	"os/exec"
	"os/user"
)

func configureProc(c *exec.Cmd, withCancel bool) {}

func runAs(c *exec.Cmd, u *user.User) error { return errors.ErrUnsupported }

func startError(c *exec.Cmd, err error) error { return err }

func ownLog(c *exec.Cmd, f *os.File) error { return nil }

type cmdPipes struct{}

// newPipes: here the command keeps the pipes of os/exec.
func newPipes(c *exec.Cmd) (*cmdPipes, error) { return &cmdPipes{}, nil }

func (p *cmdPipes) started() {}

func (p *cmdPipes) wait(err error) error { return err }

func (p *cmdPipes) drop() {}

func killTree(pid int) {
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
}

// groupAlive: there are no process groups here, only the child that exited.
func groupAlive(pid int) bool { return false }

func holdGroup(pid int) (*exec.Cmd, error) { return nil, errors.ErrUnsupported }

func fileUsage(fi os.FileInfo) int64 { return fi.Size() }
