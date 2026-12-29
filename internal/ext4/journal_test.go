package ext4

import (
	"strings"
	"testing"
)

// journalMade is a made image with a journal that was not replayed. put writes
// the blocks of the journal one after the other.
type journalMade struct {
	made
	pos int
	seq uint32
}

func newJournal(incompat uint32) *journalMade {
	m := newMade()
	le.PutUint32(m.block(1)[0x60:], incompatFiletype|incompatRecover)
	at := make([]uint32, journalLen)
	for i := range at {
		at[i] = uint32(journalAt + i)
	}
	m.inode(journalIno, typeReg, journalLen*madeBlock, at...)
	sb := m.block(journalAt)
	for off, v := range map[int]uint32{0: jbdMagic, 4: jbdSuper2, 0xc: madeBlock, 0x10: journalLen, 0x14: 1, 0x18: 5, 0x1c: 1, 0x28: incompat} {
		be.PutUint32(sb[off:], v)
	}
	return &journalMade{made: m, pos: 1, seq: 5}
}

// from makes the journal start at a block, as after a few rounds.
func (j *journalMade) from(start int) *journalMade {
	be.PutUint32(j.block(journalAt)[0x1c:], uint32(start))
	j.pos = start
	return j
}

func (j *journalMade) next() []byte {
	b := j.block(journalAt + j.pos)
	if j.pos++; j.pos == journalLen {
		j.pos = 1
	}
	return b
}

func (j *journalMade) head(kind uint32) []byte {
	b := j.next()
	be.PutUint32(b, jbdMagic)
	be.PutUint32(b[4:], kind)
	be.PutUint32(b[8:], j.seq)
	return b
}

// log is a descriptor with a tag of 8 bytes for one block, and its new data.
func (j *journalMade) log(block uint32, flags uint16, data string) *journalMade {
	d := j.head(jbdDescriptor)
	be.PutUint32(d[12:], block)
	be.PutUint16(d[12+6:], flags)
	copy(j.next(), data)
	return j
}

func (j *journalMade) revoke(blocks ...uint32) *journalMade {
	b := j.head(jbdRevoke)
	be.PutUint32(b[12:], uint32(16+4*len(blocks)))
	for i, n := range blocks {
		be.PutUint32(b[16+4*i:], n)
	}
	return j
}

func (j *journalMade) commit() *journalMade {
	j.head(jbdCommit)
	j.seq++
	return j
}

const lastTag = tagLast | tagSameUUID

func TestJournalReplay(t *testing.T) {
	for name, tc := range map[string]struct {
		j    *journalMade
		want string
	}{
		"nothing":             {newJournal(0), "old"},
		"committed":           {newJournal(0).log(6, lastTag, "new").commit(), "new"},
		"not committed":       {newJournal(0).log(6, lastTag, "new"), "old"},
		"the last one counts": {newJournal(0).log(6, lastTag, "1st").commit().log(6, lastTag, "2nd").commit().log(6, lastTag, "3rd"), "2nd"},
		"revoked later":       {newJournal(jbdIncompatRevoke).log(6, lastTag, "new").commit().revoke(9, 6).commit(), "old"},
		"revoked with it":     {newJournal(jbdIncompatRevoke).log(6, lastTag, "new").revoke(6).commit(), "old"},
		"revoked before":      {newJournal(jbdIncompatRevoke).revoke(6).commit().log(6, lastTag, "new").commit(), "new"},
		"revoked in vain":     {newJournal(jbdIncompatRevoke).log(6, lastTag, "new").commit().revoke(6), "new"},
		"around the end":      {newJournal(0).from(journalLen-1).log(6, lastTag, "new").commit(), "new"},
		"with a UUID":         {newJournal(0).log(6, tagLast, "new").commit(), "new"},
	} {
		if got, err := tc.j.read(t, "f"); err != nil || got != tc.want {
			t.Errorf("%s: %q, %v; want %q", name, got, err, tc.want)
		}
	}
	// A sequence that is not the next one is left from an earlier round.
	j := newJournal(0).log(6, lastTag, "1st").commit()
	j.seq = 4
	j.log(6, lastTag, "old round").commit()
	if got, err := j.read(t, "f"); err != nil || got != "1st" {
		t.Errorf("an earlier round: %q, %v", got, err)
	}
	// Version 1 of the superblock has no features where version 2 has them.
	j = newJournal(0xffff).log(6, lastTag, "new").commit()
	be.PutUint32(j.block(journalAt)[4:], jbdSuper1)
	if got, err := j.read(t, "f"); err != nil || got != "new" {
		t.Errorf("version 1: %q, %v", got, err)
	}
	// start 0 is a journal with nothing to replay.
	j = newJournal(0).log(6, lastTag, "new").commit()
	be.PutUint32(j.block(journalAt)[0x1c:], 0)
	if got, err := j.read(t, "f"); err != nil || got != "old" {
		t.Errorf("a clean journal: %q, %v", got, err)
	}
}

// Data that begins like a block of the journal has its first bytes taken out,
// and given back when it is read.
func TestJournalEscape(t *testing.T) {
	j := newJournal(0).log(6, lastTag|tagEscape, "\x00\x00\x00\x00 data").commit()
	j.inode(fileIno, typeReg|0o644, 9, 6)
	if got, err := j.read(t, "f"); err != nil || got != "\xc0\x3b\x39\x98 data" {
		t.Errorf("%q, %v", got, err)
	}
}

// The tag of a block has four sizes; two blocks in one descriptor show that the
// second is found.
func TestJournalTagSizes(t *testing.T) {
	for name, tc := range map[string]struct {
		incompat uint32
		size     int
		flagsAt  int // where the 16 bits are that matter
	}{
		"plain":           {0, 8, 6},
		"64 bits":         {jbdIncompat64bit, 12, 6},
		"checksums":       {jbdIncompatCsum2, 10, 6},
		"both":            {jbdIncompatCsum2 | jbdIncompat64bit, 14, 6},
		"checksums of v3": {jbdIncompatCsum3, 16, 6},
	} {
		j := newJournal(tc.incompat)
		j.inode(fileIno, typeReg|0o644, 2*madeBlock, 6, 7)
		d := j.head(jbdDescriptor)
		for i, block := range []uint32{6, 7} {
			be.PutUint32(d[12+i*tc.size:], block)
			be.PutUint16(d[12+i*tc.size+tc.flagsAt:], uint16([]int{tagSameUUID, lastTag}[i]))
		}
		copy(j.next(), "one")
		copy(j.next(), "two")
		j.commit()
		got, err := j.read(t, "f")
		if err != nil || !strings.HasPrefix(got, "one") || got[madeBlock:][:3] != "two" {
			t.Errorf("%s: %q, %v", name, strings.ReplaceAll(got, "\x00", ""), err)
		}
	}
	// A descriptor may end without a last tag: at the end of its block.
	j := newJournal(0)
	d := j.head(jbdDescriptor)
	clear(d[12:])
	be.PutUint32(d[12:], 6)
	be.PutUint16(d[12+6:], tagSameUUID)
	for off := 20; off+8 <= len(d); off += 8 {
		be.PutUint32(d[off:], 9)
		be.PutUint16(d[off+6:], tagSameUUID)
	}
	if _, err := j.read(t, "f"); err == nil {
		t.Error("a descriptor of more blocks than the journal has")
	}
	// Revoked blocks of 64 bits.
	j = newJournal(jbdIncompatRevoke | jbdIncompat64bit)
	d = j.head(jbdDescriptor)
	be.PutUint32(d[12:], 6)
	be.PutUint16(d[12+6:], lastTag)
	copy(j.next(), "new")
	j.commit()
	r := j.head(jbdRevoke)
	be.PutUint32(r[12:], 16+8)
	be.PutUint64(r[16:], 6)
	j.commit()
	if got, err := j.read(t, "f"); err != nil || got != "old" {
		t.Errorf("revoked with 64 bits: %q, %v", got, err)
	}
}

func TestJournalRefused(t *testing.T) {
	sb := func(off int, v uint32) *journalMade {
		j := newJournal(0).log(6, lastTag, "new").commit()
		be.PutUint32(j.block(journalAt)[off:], v)
		return j
	}
	inode := func(change func(j *journalMade)) *journalMade {
		j := newJournal(0).log(6, lastTag, "new").commit()
		change(j)
		return j
	}
	far := newJournal(jbdIncompatRevoke).revoke(6)
	be.PutUint32(far.block(journalAt + 1)[12:], madeBlock+1)
	odd := newJournal(0)
	odd.head(9)
	for name, tc := range map[string]struct {
		j    *journalMade
		want string
	}{
		"no magic":            {sb(0, 1), "journal is broken"},
		"not a superblock":    {sb(4, jbdCommit), "journal is broken"},
		"another block size":  {sb(0xc, 4096), "journal is broken"},
		"longer than it is":   {sb(0x10, journalLen+1), "journal is broken"},
		"no first block":      {sb(0x14, 0), "journal is broken"},
		"starts past the end": {sb(0x1c, journalLen), "journal is broken"},
		"starts too early":    {sb(0x14, 2), "journal is broken"},
		"an unknown feature":  {sb(0x28, 0x20), "unsupported journal features 0x20"},
		"revokes too much":    {far, "journal is broken"},
		"an unknown block":    {odd, "journal is broken"},
		"no journal":          {inode(func(j *journalMade) { le.PutUint32(j.block(1)[0xe0:], 0) }), "journal: ext4: inode 0 is outside"},
		"a hole at its start": {inode(func(j *journalMade) { j.inode(journalIno, typeReg, journalLen*madeBlock) }), "journal is broken"},
		"a hole inside":       {inode(func(j *journalMade) { j.inode(journalIno, typeReg, journalLen*madeBlock, journalAt) }), "journal is broken"},
		"a hole for its data": {inode(func(j *journalMade) { j.inode(journalIno, typeReg, journalLen*madeBlock, journalAt, journalAt+1) }), "journal is broken"},
		"blocks elsewhere":    {inode(func(j *journalMade) { j.inode(journalIno, typeReg, journalLen*madeBlock, 999) }), "block 999 is outside"},
		"no block map": {inode(func(j *journalMade) {
			le.PutUint32(j.inode(journalIno, typeReg, journalLen*madeBlock)[0x20:], flagExtents)
		}), "broken extent tree"},
	} {
		if _, err := tc.j.open(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}

// A journal whose blocks all look valid is read once, not for ever.
func TestJournalEnds(t *testing.T) {
	j := newJournal(jbdIncompatRevoke)
	for range journalLen - 1 {
		j.revoke(6)
	}
	f, err := j.open()
	if err != nil {
		t.Fatal(err)
	}
	if len(f.journal) != 0 {
		t.Errorf("replayed %v without a commit", f.journal)
	}
	if _, err := f.Open("f"); err != nil {
		t.Error(err)
	}
}
