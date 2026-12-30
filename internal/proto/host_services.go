package proto

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// VsockServicePort is where the guest reaches the host's end of its services
// (internal/servicelink). The node has it open only for a sandbox with services.
const VsockServicePort uint32 = 10003

// SandboxService is a service of the host in a sandbox.
type SandboxService struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	TCPPort int    `json:"tcp_port,omitempty"`
}

// MaxServices is how many services a sandbox may have.
const MaxServices = 16

// maxSocketPath leaves room in the 108 bytes that an address of a Unix socket has.
const maxSocketPath = 100

// AllOwners, among the owners of a HostService, is every owner.
const AllOwners = "*"

// HostService is a Unix socket of the servers that sandboxes may use.
type HostService struct {
	Name   string   `json:"name"`
	Socket string   `json:"socket" doc:"On the server that a sandbox runs on"`
	Owners []string `json:"owners" doc:"Who may use it. *: every owner"`
	// 0: no limit.
	MaxConnections         int       `json:"max_connections" doc:"Open ones at once on each server, of all sandboxes together. 0: no limit"`
	MaxConnectionsPerOwner int       `json:"max_connections_per_owner" doc:"The same for the sandboxes of one owner. 0: no limit"`
	CreatedAt              time.Time `json:"created_at"`
	UpdatedAt              time.Time `json:"updated_at"`
}

// PutHostServiceRequest is the body of PUT /admin/v1/host-services/{service}.
type PutHostServiceRequest struct {
	Socket string   `json:"socket" doc:"Absolute path of the socket on each server. The node connects as the user nobody"`
	Owners []string `json:"owners" doc:"Ids of the owners who may use it. *: every owner. Empty: nobody"`
	// Nil: the defaults.
	MaxConnections         *int `json:"max_connections,omitempty" doc:"Open ones at once on each server, of all sandboxes together. Default: 100. 0: no limit"`
	MaxConnectionsPerOwner *int `json:"max_connections_per_owner,omitempty" doc:"The same for the sandboxes of one owner. Default: 50. 0: no limit"`
}

// What a service gets whose request names no limits: less than the 151
// connections that MySQL has for everybody, and room for a second owner.
const (
	DefaultServiceConns      = 100
	DefaultServiceOwnerConns = 50
	MaxServiceConnLimit      = 100_000
)

// NodeServices are the services of a sandbox, for its node.
type NodeServices struct {
	Owner    string           `json:"owner"`
	Services []SandboxService `json:"services"`
	// Table are the services of the server as they are now, only in a request.
	Table *HostServiceTable `json:"table,omitempty"`
}

// HostServiceTable is what a node knows about all services. Of two, the one with
// the higher Rev is the newer.
type HostServiceTable struct {
	Rev      int64        `json:"rev"`
	Services []HostSocket `json:"services"`
}

// HostSocket is a HostService for a node.
type HostSocket struct {
	Name   string   `json:"name"`
	Socket string   `json:"socket"`
	Owners []string `json:"owners"`
	// As in HostService.
	MaxConnections         int `json:"max_connections,omitempty"`
	MaxConnectionsPerOwner int `json:"max_connections_per_owner,omitempty"`
}

// Socket returns where the service name is for owner, "" when they may not use it.
func (t HostServiceTable) Socket(owner, name string) string {
	return t.For(owner, name).Socket
}

// For returns the service name if owner may use it, else the zero value.
func (t HostServiceTable) For(owner, name string) HostSocket {
	for _, s := range t.Services {
		if s.Name != name {
			continue
		}
		for _, o := range s.Owners {
			if o == owner || o == AllOwners {
				return s
			}
		}
	}
	return HostSocket{}
}

// GuestServicesRequest is the body of the guest's PUT /v1/services: all of the
// services it has from now on.
type GuestServicesRequest struct {
	// Upstream is where the node listens, as internal/transport writes it.
	Upstream string           `json:"upstream"`
	Services []SandboxService `json:"services"`
}

var serviceName = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,62}$`)

// CheckServiceName refuses what can't be the name of a service.
func CheckServiceName(name string) error {
	if !serviceName.MatchString(name) {
		return errors.New("the name of a service has 1 to 63 lowercase letters, digits, '.', '_' and '-', and begins with a letter or a digit")
	}
	return nil
}

// CheckSocketPath refuses what can't be the path of a Unix socket.
func CheckSocketPath(p string) error {
	switch {
	case !path.IsAbs(p) || path.Clean(p) != p || p == "/":
		return errors.New("want an absolute path without '..', '//' or '/' at its end")
	case len(p) > maxSocketPath:
		return fmt.Errorf("the path of a socket has at most %d bytes", maxSocketPath)
	case !utf8.ValidString(p) || strings.ContainsFunc(p, func(r rune) bool { return r < ' ' || r == 0x7f }):
		return errors.New("want text without control characters")
	}
	return nil
}

// CheckServices refuses services that no sandbox can have.
func CheckServices(list []SandboxService) error {
	if len(list) > MaxServices {
		return fmt.Errorf("at most %d services", MaxServices)
	}
	names, paths, ports := map[string]bool{}, map[string]bool{}, map[int]bool{}
	for _, s := range list {
		if err := CheckServiceName(s.Name); err != nil {
			return fmt.Errorf("%.80q: %w", s.Name, err)
		}
		if err := CheckSocketPath(s.Path); err != nil {
			return fmt.Errorf("%s: path: %w", s.Name, err)
		}
		for _, no := range []string{"/proc", "/sys", "/dev", "/run/safepit", "/run/safepit-auth", "/etc/safepit"} {
			if s.Path == no || strings.HasPrefix(s.Path, no+"/") {
				return fmt.Errorf("%s: path: it can't be in %s", s.Name, no)
			}
		}
		if s.TCPPort < 0 || s.TCPPort > 65535 {
			return fmt.Errorf("%s: tcp_port must be from 1 to 65535", s.Name)
		}
		if s.TCPPort == 3128 {
			return fmt.Errorf("%s: tcp_port: 3128 is the sandbox's proxy", s.Name)
		}
		if names[s.Name] || paths[s.Path] || s.TCPPort != 0 && ports[s.TCPPort] {
			return fmt.Errorf("%s: another service has the same name, path or tcp_port", s.Name)
		}
		names[s.Name], paths[s.Path], ports[s.TCPPort] = true, true, true
	}
	return nil
}
