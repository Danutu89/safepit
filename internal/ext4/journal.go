package ext4

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// The journal (jbd2) is big endian.
var be = binary.BigEndian

const (
	jbdMagic      = 0xC03B3998
	jbdDescriptor = 1
	jbdCommit     = 2
	jbdSuper1     = 3
	jbdSuper2     = 4
	jbdRevoke     = 5

	jbdIncompatRevoke = 0x1
	jbdIncompat64bit  = 0x2
	jbdIncompatAsync  = 0x4
	jbdIncompatCsum2  = 0x8
	jbdIncompatCsum3  = 0x10

	tagEscape   = 1
	tagSameUUID = 2
	tagLast     = 8
)

type logged struct {
	block, at int64
	escaped   bool
	seq       uint32
}

// readJournal finds the blocks that a mount would copy from the journal: those
// of every whole transaction, without what a later one revoked.
func (f *FS) readJournal(num uint32) error {
	j, err := f.inode(num)
	if err != nil {
		return fmt.Errorf("ext4: journal: %w", err)
	}
	broken := errors.New("ext4: the journal is broken")
	block := func(n uint32) (int64, []byte, error) {
		at, err := f.blockOf(j, int64(n))
		if err != nil {
			return 0, nil, err
		}
		if at == 0 {
			return 0, nil, broken
		}
		b, err := f.readBlock(at)
		return at, b, err
	}
	_, sb, err := block(0)
	if err != nil {
		return err
	}
	kind := be.Uint32(sb[4:])
	if be.Uint32(sb) != jbdMagic || kind != jbdSuper1 && kind != jbdSuper2 || int64(be.Uint32(sb[0xc:])) != f.block {
		return broken
	}
	length, first, seq, start := be.Uint32(sb[0x10:]), be.Uint32(sb[0x14:]), be.Uint32(sb[0x18:]), be.Uint32(sb[0x1c:])
	if start == 0 {
		return nil // nothing in it
	}
	if int64(length) > j.size/f.block || first == 0 || first >= length || start < first || start >= length {
		return broken
	}
	var incompat uint32
	if kind == jbdSuper2 {
		incompat = be.Uint32(sb[0x28:])
	}
	if incompat&^(jbdIncompatRevoke|jbdIncompat64bit|jbdIncompatAsync|jbdIncompatCsum2|jbdIncompatCsum3) != 0 {
		return fmt.Errorf("ext4: unsupported journal features %#x", incompat)
	}
	wide := incompat&jbdIncompat64bit != 0
	csum := incompat&(jbdIncompatCsum2|jbdIncompatCsum3) != 0
	tail := 0
	if csum {
		tail = 4
	}

	var all []logged
	revoked := map[int64]uint32{}
	pos := start
	used := uint32(0)
	next := func() (int64, []byte, error) {
		if used++; used > length {
			return 0, nil, broken // round and round
		}
		at, b, err := block(pos)
		if pos++; pos == length {
			pos = first
		}
		return at, b, err
	}
	var pending []logged
	pendingRevoked := []int64{}
	for {
		_, b, err := next()
		if errors.Is(err, broken) && used > length {
			break
		}
		if err != nil {
			return err
		}
		if be.Uint32(b) != jbdMagic || be.Uint32(b[8:]) != seq {
			break // the end of what was written; pending has no commit
		}
		switch be.Uint32(b[4:]) {
		case jbdDescriptor:
			for off := 12; ; {
				t, size, ok := parseTag(b[:len(b)-tail], off, incompat, wide)
				if !ok {
					break
				}
				off += size
				at, _, err := next()
				if err != nil {
					return err
				}
				pending = append(pending, logged{t.block, at, t.flags&tagEscape != 0, seq})
				if t.flags&tagLast != 0 {
					break
				}
			}
		case jbdRevoke:
			end, size := int(be.Uint32(b[12:])), 4
			if wide {
				size = 8
			}
			if end > len(b) {
				return broken
			}
			for off := 16; off+size <= end; off += size {
				if wide {
					pendingRevoked = append(pendingRevoked, int64(be.Uint64(b[off:])))
				} else {
					pendingRevoked = append(pendingRevoked, int64(be.Uint32(b[off:])))
				}
			}
		case jbdCommit:
			all = append(all, pending...)
			for _, n := range pendingRevoked {
				revoked[n] = seq
			}
			pending, pendingRevoked = nil, nil
			seq++
		default:
			return broken
		}
	}
	journal := map[int64]int64{}
	escaped := map[int64]bool{}
	for _, l := range all {
		if r, ok := revoked[l.block]; ok && int32(r-l.seq) >= 0 {
			continue
		}
		journal[l.block], escaped[l.at] = l.at, l.escaped
	}
	f.journal, f.escaped = journal, escaped
	return nil
}

type tag struct {
	block int64
	flags uint32
}

func parseTag(b []byte, off int, incompat uint32, wide bool) (t tag, size int, ok bool) {
	size = 8
	switch {
	case incompat&jbdIncompatCsum3 != 0:
		size = 16
	case wide:
		size = 12
	}
	if incompat&jbdIncompatCsum2 != 0 {
		size += 2
	}
	if off+size > len(b) {
		return t, 0, false
	}
	t.block = int64(be.Uint32(b[off:]))
	if incompat&jbdIncompatCsum3 != 0 {
		t.flags = be.Uint32(b[off+4:])
	} else {
		t.flags = uint32(be.Uint16(b[off+6:]))
	}
	if wide {
		t.block |= int64(be.Uint32(b[off+8:])) << 32
	}
	if t.flags&tagSameUUID == 0 {
		size += 16
	}
	return t, size, true
}
