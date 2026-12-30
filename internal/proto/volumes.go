package proto

import (
	"errors"
	"fmt"
	"path"
	"strings"
	"time"
)

// Volume is a disk that outlives the sandboxes it is attached to. It lives on
// one node, and one sandbox at a time has it.
type Volume struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	State   string `json:"state" enum:"creating,ready,deleting" doc:"deleting: a delete did not get through to its node, so delete it again"`
	SizeMiB int    `json:"size_mib"`
	NodeID  string `json:"node_id" doc:"The node that has it. Its sandboxes start there"`
	// SandboxID is the sandbox that has it now.
	SandboxID string    `json:"sandbox_id,omitempty" doc:"The sandbox that has it now. Not there: none"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// The states of a Volume.
const (
	VolumeCreating = "creating"
	VolumeReady    = "ready"
	VolumeDeleting = "deleting"
)

// The sizes that a volume may have, and how many a sandbox may.
const (
	MinVolumeMiB      = 64
	MaxVolumeMiB      = MaxDiskMiB
	MaxSandboxVolumes = 1
)

// CreateVolumeRequest is the body of POST /v1/volumes.
type CreateVolumeRequest struct {
	Name    string `json:"name"`
	SizeMiB int    `json:"size_mib"`
}

// UpdateVolumeRequest is the body of PATCH /v1/volumes/{id}.
type UpdateVolumeRequest struct {
	SizeMiB int `json:"size_mib"`
}

// VolumeMount puts a volume in a sandbox.
type VolumeMount struct {
	Volume string `json:"volume" doc:"Id of the volume"`
	Path   string `json:"path"`
}

// volumeOff are the places of the system, where a volume would hide what the
// sandbox needs to start or to be reached.
var volumeOff = []string{"/bin", "/boot", "/dev", "/etc", "/lib", "/lib32", "/lib64", "/libx32", "/proc", "/run", "/sbin", "/sys", "/usr"}

// CheckVolumePath refuses a path where no volume can be mounted.
func CheckVolumePath(p string) error {
	switch {
	case !strings.HasPrefix(p, "/"):
		return errors.New("want an absolute path, such as /data")
	case p == "/" || path.Clean(p) != p:
		return errors.New("want the path of a directory below /, without '..' or a '/' at its end")
	case len(p) > 255 || strings.ContainsFunc(p, func(r rune) bool { return r < ' ' || r == 0x7f || r == '\uFFFD' }):
		return errors.New("want at most 255 bytes, without control characters")
	}
	for _, dir := range volumeOff {
		if p == dir || strings.HasPrefix(p, dir+"/") {
			return fmt.Errorf("%s belongs to the system of the sandbox", dir)
		}
	}
	return nil
}

// ---- gateway -> node ----

// NodeVolumeRequest is POST /internal/v1/volumes on a node, which makes the
// volume, and PATCH /internal/v1/volumes/{id}, which makes it bigger.
type NodeVolumeRequest struct {
	ID      string `json:"id,omitempty"`
	SizeMiB int    `json:"size_mib"`
}

// ---- node -> guest ----

// GuestVolumeRequest is the body of the guest's POST /v1/system/volume/mount,
// unmount and sync: the disk of the VM that isn't its root, at Path.
type GuestVolumeRequest struct {
	Path string `json:"path"`
}
