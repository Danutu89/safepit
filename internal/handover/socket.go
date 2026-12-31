package handover

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const dirName = "handover"

// maxSocketPath is the longest path a Unix socket can have here.
const maxSocketPath = len(syscall.RawSockaddrUnix{}.Path) - 1

// SocketPath is where the server with this name listens for its successor.
func SocketPath(dataDir, instance string) (string, error) {
	if instance == "" || filepath.Base(instance) != instance || instance[0] == '.' {
		return "", fmt.Errorf("handover: %q can't name a server", instance)
	}
	path, err := filepath.Abs(filepath.Join(dataDir, dirName, instance+".sock"))
	if err != nil {
		return "", err
	}
	if len(path) > maxSocketPath {
		return "", fmt.Errorf("handover: the path of the socket %s is too long (%d bytes, at most %d): use a shorter --data-dir", path, len(path), maxSocketPath)
	}
	return path, nil
}

// Instances lists the servers that have a socket on dataDir, by name. One may
// have died and left it.
func Instances(dataDir string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(dataDir, dirName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("handover: %w", err)
	}
	var names []string
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".sock")
		if ok && !isDoor(name) && name[0] != '.' {
			names = append(names, name)
		}
	}
	return names, nil
}

// DoorPath is the private socket of the process that takes over from instance.
func DoorPath(dataDir, instance string) (string, error) {
	return SocketPath(dataDir, instance+doorMark+strconv.Itoa(os.Getpid()))
}

const doorMark = "@" // in no name of a server

func isDoor(name string) bool { return strings.Contains(name, doorMark) }

// CleanDoors removes the private sockets of processes that are gone.
func CleanDoors(dataDir string) {
	paths, _ := filepath.Glob(filepath.Join(dataDir, dirName, "*"+doorMark+"*.sock"))
	for _, p := range paths {
		if c, err := net.DialTimeout("unix", p, 100*time.Millisecond); err == nil {
			c.Close()
			continue
		}
		os.Remove(p)
	}
}

// ErrInUse is a socket on which another process answers.
var ErrInUse = errors.New("handover: another server with this name runs on the data directory")

// Listen opens a Unix socket that only this user can reach. One that nobody
// answers on is replaced.
func Listen(path string) (*net.UnixListener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("handover: %w", err)
	}
	if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
		c.Close()
		return nil, ErrInUse
	}
	return listenOver(path)
}

// listenOver opens the socket under another name and then puts it at path, in
// place of what is there. So there is no moment without one, and none in which
// others may connect.
func listenOver(path string) (*net.UnixListener, error) {
	tmp := fmt.Sprintf("%s.%d", path[:len(path)-len(".sock")], os.Getpid())
	if len(tmp) > maxSocketPath {
		tmp = filepath.Join(filepath.Dir(path), fmt.Sprintf(".%d", os.Getpid()))
	}
	_ = os.Remove(tmp)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: tmp, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("handover: %w", err)
	}
	// The path that it would remove is another one's by then.
	ln.SetUnlinkOnClose(false)
	if err := errors.Join(os.Chmod(tmp, 0o600), os.Rename(tmp, path)); err != nil {
		ln.Close()
		_ = os.Remove(tmp)
		return nil, fmt.Errorf("handover: %w", err)
	}
	return ln, nil
}

// Replace is Listen for a process that takes over: the socket of the one before
// it goes, and connections made from now on come here.
func Replace(path string) (*net.UnixListener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("handover: %w", err)
	}
	return listenOver(path)
}

// ErrNoServer is a socket that nobody listens on.
var ErrNoServer = errors.New("no running server answers there")

// Dial connects to the server that listens on path.
func Dial(ctx context.Context, path string) (*net.UnixConn, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", path)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
		return nil, fmt.Errorf("handover: %s: %w", path, ErrNoServer)
	}
	if err != nil {
		return nil, fmt.Errorf("handover: %w", err)
	}
	return c.(*net.UnixConn), nil
}

// allowed refuses the processes of other users.
func allowed(uid int) error {
	if uid != 0 && uid != os.Geteuid() {
		return fmt.Errorf("handover: the process on the other end runs as user %d", uid)
	}
	return nil
}
