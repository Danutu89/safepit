package runtime

import (
	"os"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/ext4"
)

// guestInitPath is PID 1 of a VM (cmd/guest-init). An image made before it has
// only the agent, which is its own init then (guest.RunInit).
const guestInitPath = "/sbin/safepit-init"

// fcInits remembers the init of each template's image: every create asks for the
// name of a snapshot, which has it.
type fcInits struct {
	mu     sync.Mutex
	images map[string]fcInit // by path
}

type fcInit struct {
	size     int64
	modified time.Time
	inode    uint64
	init     string
}

// of is imageInit of the image at path, which is read again once it is another.
func (c *fcInits) of(path string) string {
	fh, err := os.Open(path)
	if err != nil {
		return guestAgentPath
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil {
		return guestAgentPath
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if i, ok := c.images[path]; ok && i.size == st.Size() && i.modified.Equal(st.ModTime()) && i.inode == inode(st) {
		return i.init
	}
	if c.images == nil {
		c.images = map[string]fcInit{}
	}
	init := imageInit(fh, st.Size())
	c.images[path] = fcInit{size: st.Size(), modified: st.ModTime(), inode: inode(st), init: init}
	return init
}

// diskInit is imageInit of the disk that a VM is about to boot from. It may be of
// a snapshot, and older or newer than the template.
func diskInit(path string) (string, error) {
	fh, err := openRegular(path)
	if err != nil {
		return "", err
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil {
		return "", err
	}
	return imageInit(fh, st.Size()), nil
}

// imageInit is the program that the kernel runs as PID 1 from an image. One that
// can't be read gets the agent, as every image did.
func imageInit(image *os.File, size int64) string {
	img, err := ext4.Open(image, size)
	if err != nil {
		return guestAgentPath
	}
	if i, err := img.Stat(guestInitPath); err != nil || !i.Mode.IsRegular() || i.Mode&0o111 == 0 {
		return guestAgentPath
	}
	return guestInitPath
}
