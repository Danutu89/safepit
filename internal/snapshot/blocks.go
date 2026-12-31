package snapshot

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Block lists on S3.
//
// A file kept as blocks is cut into BlockSize pieces. The list (key ending in
// BlocksSuffix) has the file's size and, for each block that is not all
// zeros, its index and the SHA-256 of its bytes; a block not listed is zeros
// and comes back as a hole. A block is stored once per sandbox space, under
// its hash:
//
//	sandboxes/<id>/hibernate/rootfs.blocks   the list
//	sandboxes/<id>/blocks/<sha256>[.z]       the blocks of every list of <id>
//	bases/<image id>/index.blocks            a template's image, as a list
//	bases/<image id>/blocks/<sha256>[.z]     and its blocks
//	bases/<image id>/used                    when a node last used it (bases_prune.go)
//
// A block whose deflated bytes (level 1) are at least an eighth smaller is
// stored so, under <sha256>.z, and its entry says so; the hash is always of
// the bytes of the file.
//
// A sandbox's lists name only its own blocks and those of one image, which
// is the same for every sandbox of the template: nothing tells one sandbox
// what another holds. The image id is the hash of the image's own list, so
// two nodes with the same image bytes find the same blocks, whatever they
// call the template.
//
// The space of a key is "sandboxes/<id>/" under sandboxes/, else the
// directory of the key.
//
// Since format 2 of the list the blocks of a sandbox are stored in packs
// (packs.go). Lists of format 1 are read as before, and an image's list, whose
// hash is its id, is still one.

// The versions of the list. A reader refuses others.
const (
	blockIndexFormat = 1
	packIndexFormat  = 2
)

const (
	// DefaultBlockSize is the size of a block unless S3Config says otherwise.
	DefaultBlockSize = 1 << 20
	minBlockSize     = 4 << 10
	maxBlockSize     = 64 << 20
	// maxBlockIndex bounds what a reader takes in for a list: 64 MiB is
	// about 700,000 blocks, 700 GiB of data at 1 MiB.
	maxBlockIndex = 64 << 20
	// maxBlockFileSize bounds the size a list may claim (16 TiB).
	maxBlockFileSize = 1 << 44
	// maxPackBytes bounds where a frame may start: a pack is at most
	// maxPackSize or one frame.
	maxPackBytes = 2 * maxPackSize
)

type blockIndex struct {
	Format    int          `json:"format"`
	Size      int64        `json:"size"`
	BlockSize int64        `json:"block_size"`
	Base      string       `json:"base,omitempty"`
	Packs     []string     `json:"packs,omitempty"`
	Blocks    []blockEntry `json:"blocks"`
}

type blockEntry struct {
	I    int64  `json:"i"`
	Hash string `json:"h"`
	// Base: the block is one of the image's, under bases/<Base>/blocks/.
	Base bool `json:"b,omitempty"`
	// Z: the block is stored deflated, under <hash>.z, or its frame is.
	Z bool `json:"z,omitempty"`
	// P: the block is a frame in Packs[P-1], N bytes from O. 0: it is an
	// object of its own.
	P int   `json:"p,omitempty"`
	O int64 `json:"o,omitempty"`
	N int64 `json:"n,omitempty"`
}

// length is the size of block i: BlockSize except at the end of the file.
func (x *blockIndex) length(i int64) int64 {
	return min(x.BlockSize, x.Size-i*x.BlockSize)
}

func parseBlockIndex(b []byte) (*blockIndex, error) {
	if _, _, _, sealed, _ := parseListNames(b); sealed {
		return nil, ErrNeedsKey
	}
	return parseIndex(b, false)
}

// parseIndex reads a list that is not sealed, or no longer.
func parseIndex(b []byte, sealed bool) (*blockIndex, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var x blockIndex
	if err := dec.Decode(&x); err != nil {
		return nil, fmt.Errorf("block list: %w", err)
	}
	if dec.More() {
		return nil, errors.New("block list: data after the list")
	}
	if sealed && x.Format != sealedListFormat {
		return nil, fmt.Errorf("block list: format %d in a sealed one", x.Format)
	}
	if !sealed && x.Format != blockIndexFormat && x.Format != packIndexFormat {
		return nil, fmt.Errorf("block list: format %d, this node reads up to %d", x.Format, packIndexFormat)
	}
	if x.BlockSize < minBlockSize || x.BlockSize > maxBlockSize || x.BlockSize%minBlockSize != 0 {
		return nil, fmt.Errorf("block list: bad block size %d", x.BlockSize)
	}
	if x.Size < 0 || x.Size > maxBlockFileSize {
		return nil, fmt.Errorf("block list: bad size %d", x.Size)
	}
	if x.Base != "" && !isHash(x.Base) {
		return nil, errors.New("block list: bad image id")
	}
	if x.Format == blockIndexFormat && len(x.Packs) > 0 {
		return nil, errors.New("block list: packs in a list of format 1")
	}
	for _, id := range x.Packs {
		if !isHash(id) {
			return nil, errors.New("block list: bad pack id")
		}
	}
	extra := int64(0)
	if sealed {
		extra = sealExtra
	}
	count := (x.Size + x.BlockSize - 1) / x.BlockSize
	last := int64(-1)
	for _, e := range x.Blocks {
		if e.I <= last || e.I >= count {
			return nil, fmt.Errorf("block list: block %d out of order or past the end", e.I)
		}
		if !isHash(e.Hash) {
			return nil, fmt.Errorf("block list: bad hash for block %d", e.I)
		}
		if e.Base && x.Base == "" {
			return nil, fmt.Errorf("block list: block %d is from an image it does not name", e.I)
		}
		switch {
		case e.P == 0 && e.O == 0 && e.N == 0 && (e.Base || !sealed):
		case e.P < 1 || e.P > len(x.Packs) || e.Base:
			return nil, fmt.Errorf("block list: block %d is in no pack of the list", e.I)
		case e.O < 0 || e.O > maxPackBytes || e.N < 1+extra || e.N > maxFrame(x.length(e.I))+extra:
			return nil, fmt.Errorf("block list: bad place in a pack for block %d", e.I)
		}
		last = e.I
	}
	return &x, nil
}

func (x *blockIndex) encode() ([]byte, error) {
	if x.Blocks == nil {
		x.Blocks = []blockEntry{}
	}
	return json.Marshal(x)
}

func isHash(s string) bool {
	if len(s) != 2*sha256.Size {
		return false
	}
	for _, c := range []byte(s) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func blockHash(p []byte) string {
	h := sha256.Sum256(p)
	return hex.EncodeToString(h[:])
}

// spaceOf returns the block space of a key or prefix, "" when it has none.
func spaceOf(key string) string {
	if rest, ok := strings.CutPrefix(key, "sandboxes/"); ok {
		id, _, ok := strings.Cut(rest, "/")
		if !ok || id == "" || id == "." || id == ".." {
			return ""
		}
		return "sandboxes/" + id + "/"
	}
	i := strings.LastIndexByte(key, '/')
	if i <= 0 {
		return ""
	}
	return key[:i+1]
}

func blockKey(space, hash string, z bool) string {
	if z {
		return space + "blocks/" + hash + deflatedSuffix
	}
	return space + "blocks/" + hash
}

const deflatedSuffix = ".z"

// blockName parses the name of a block object.
func blockName(name string) (hash string, z, ok bool) {
	hash, z = strings.CutSuffix(name, deflatedSuffix)
	return hash, z, isHash(hash)
}

func baseSpace(id string) string { return "bases/" + id + "/" }

func baseIndexKey(id string) string { return baseSpace(id) + "index" + BlocksSuffix }

func isBlocksKey(key string) bool { return strings.HasSuffix(key, BlocksSuffix) }
