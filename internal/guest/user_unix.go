//go:build unix

package guest

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"syscall"
)

// runAs makes c run as u, with all of u's groups.
func runAs(c *exec.Cmd, u *user.User) error {
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return err
	}
	gid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		return err
	}
	ids, err := u.GroupIds()
	if err != nil {
		return err
	}
	cred := &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}
	for _, id := range ids {
		g, err := strconv.ParseUint(id, 10, 32)
		if err != nil {
			return err
		}
		cred.Groups = append(cred.Groups, uint32(g))
	}
	c.SysProcAttr.Credential = cred
	return nil
}

// startError adds to the refusal of a command that runs as another user what
// the kernel leaves out: it may be about the directory, not the command.
func startError(c *exec.Cmd, err error) error {
	if c.SysProcAttr.Credential != nil && errors.Is(err, syscall.EACCES) {
		return fmt.Errorf("%w (the user must be able to run it, and to enter %s)", err, c.Dir)
	}
	return err
}

// ownLog gives f, the output of c, to the user of c.
func ownLog(c *exec.Cmd, f *os.File) error {
	if a := c.SysProcAttr; a != nil && a.Credential != nil {
		cred := a.Credential
		return f.Chown(int(cred.Uid), int(cred.Gid))
	}
	return nil
}

// giveTo makes the owner of of that of f too, where this process may.
func giveTo(f *os.File, of os.FileInfo) error {
	st, ok := of.Sys().(*syscall.Stat_t)
	if !ok || os.Geteuid() != 0 {
		return nil
	}
	return f.Chown(int(st.Uid), int(st.Gid))
}
