//go:build linux

package guest

import (
	"encoding/binary"
	"fmt"
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/Danutu89/safepit/internal/proto"
)

// applySystemSync sets the wall clock and reseeds the kernel CRNG. The caller
// checks Server cfg.System first, so this only runs inside a VM running the
// agent in init mode.
func applySystemSync(req proto.SyncRequest) (proto.SyncResponse, error) {
	var res proto.SyncResponse
	tv := unix.NsecToTimeval(req.UnixNano)
	if err := unix.Settimeofday(&tv); err != nil {
		return res, fmt.Errorf("settimeofday: %w", err)
	}
	res.ClockSet = true
	if len(req.Entropy) == 0 {
		return res, nil
	}
	if err := addEntropy(req.Entropy); err != nil {
		return res, err
	}
	res.Reseeded = true
	return res, nil
}

// addEntropy feeds data into the kernel entropy pool with full credit
// (len*8 bits) and then tells the kernel to reseed its CRNG. RNDADDENTROPY
// takes a buffer: two native int32s (credited bits, byte count) followed by
// the entropy bytes.
func addEntropy(data []byte) error {
	f, err := os.OpenFile("/dev/urandom", os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open /dev/urandom: %w", err)
	}
	defer f.Close()

	buf := make([]byte, 8+len(data))
	binary.NativeEndian.PutUint32(buf[0:4], uint32(len(data)*8))
	binary.NativeEndian.PutUint32(buf[4:8], uint32(len(data)))
	copy(buf[8:], data)

	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), unix.RNDADDENTROPY, uintptr(unsafe.Pointer(&buf[0]))); errno != 0 {
		return fmt.Errorf("RNDADDENTROPY: %w", errno)
	}
	runtime.KeepAlive(buf)
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), unix.RNDRESEEDCRNG, 0); errno != 0 {
		return fmt.Errorf("RNDRESEEDCRNG: %w", errno)
	}
	return nil
}
