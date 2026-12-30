package runtime

import (
	"fmt"
	"net"
	"os"
	"path/filepath"

	"github.com/Danutu89/safepit/internal/proto"
)

// The host's end of the services of a sandbox (internal/servicelink). It is
// opened once the sandbox exists, unlike the socket for egress: until the node
// told the guest about services, the guest dials nothing there, and a guest that
// woke tries again for a moment.

// ServiceListen implements ServiceBinder: the guest's vsock connections to
// proto.VsockServicePort arrive on <uds_path>_<port>.
func (f *Firecracker) ServiceListen(id string) (net.Listener, string, error) {
	if err := checkID(id); err != nil {
		return nil, "", fmt.Errorf("runtime/firecracker: %w", err)
	}
	f.mu.Lock()
	_, ok := f.insts[id]
	f.mu.Unlock()
	if !ok {
		return nil, "", ErrNotFound
	}
	l, name := f.layout(id), fmt.Sprintf("v.sock_%d", proto.VsockServicePort)
	ln, err := listenAgain(l.hostPath(name))
	if err == nil {
		if err = f.giveToVMM(l, id, name); err != nil {
			ln.Close()
		}
	}
	if err != nil {
		return nil, "", fmt.Errorf("runtime/firecracker: service socket: %w", err)
	}
	return ln, fmt.Sprintf("vsock:2:%d", proto.VsockServicePort), nil
}

const gvServiceSock = "services.sock"

// ServiceListen implements ServiceBinder with a socket in the directory that the
// sandbox has at /run/safepit.
func (g *GVisor) ServiceListen(id string) (net.Listener, string, error) {
	in, err := g.get(id)
	if err != nil {
		return nil, "", err
	}
	ln, err := listenAgain(filepath.Join(in.sockDir, gvServiceSock))
	if err != nil {
		return nil, "", fmt.Errorf("runtime/gvisor: service socket: %w", err)
	}
	return ln, "unix:" + gvSockDir + "/" + gvServiceSock, nil
}

// ServiceListen implements ServiceBinder with a socket beside those of the agent.
func (l *Local) ServiceListen(id string) (net.Listener, string, error) {
	in, err := l.get(id)
	if err != nil {
		return nil, "", err
	}
	path := filepath.Join(in.dir, "s.sock")
	ln, err := listenAgain(path)
	if err != nil {
		return nil, "", fmt.Errorf("runtime/local: service socket: %w", err)
	}
	return ln, "unix:" + path, nil
}

// listenAgain listens at path in the place of an earlier listener. The sandbox
// may be able to write to the directory: bind follows no link at path.
func listenAgain(path string) (net.Listener, error) {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	return net.Listen("unix", path)
}

var (
	_ ServiceBinder = (*Firecracker)(nil)
	_ ServiceBinder = (*GVisor)(nil)
	_ ServiceBinder = (*Local)(nil)
)
