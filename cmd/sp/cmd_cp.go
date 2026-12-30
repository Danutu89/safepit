package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"

	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

var cpRemoteIDPattern = regexp.MustCompile(`^sb[a-z0-9_-]+$`)

type cpSide struct {
	remote     bool
	id         string
	remotePath string
	local      string // "-" for stdin/stdout, otherwise a local path
}

func parseCPSide(s string) (cpSide, error) {
	if s == "-" {
		return cpSide{local: "-"}, nil
	}
	if i := strings.IndexByte(s, ':'); i > 0 {
		prefix, rest := s[:i], s[i+1:]
		if !strings.ContainsAny(prefix, `/\\. `) && (strings.HasPrefix(rest, "/") || cpRemoteIDPattern.MatchString(prefix)) {
			if rest == "" {
				return cpSide{}, fmt.Errorf("remote path is empty in %q (want <id>:/path)", s)
			}
			return cpSide{remote: true, id: prefix, remotePath: rest}, nil
		}
	}
	return cpSide{local: s}, nil
}

func cmdCp(args []string) error {
	fs := cliFlagSet("cp")
	urlFlag := fs.String("url", "", "gateway URL (default: $SAFEPIT_URL, saved URL, or http://localhost:8080)")
	recursive := fs.Bool("r", false, "copy directories recursively")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, "usage: sp cp [-r] <src> <dst>")
		fmt.Fprintln(cliErr, "One side must be <id>:/path; the other is a local path or - for stdin/stdout.")
		fmt.Fprintln(cliErr, "Files are limited to 64 MiB each by the server.")
		cliPrintDefaults(fs)
	}
	if done, err := cliParse(fs, args); done || err != nil {
		return err
	}
	if fs.NArg() != 2 {
		return errors.New("usage: sp cp [-r] <src> <dst>")
	}
	// A flag after the first path is not parsed. Taking --url=... for the
	// destination would copy from another gateway than the one it names.
	if first := len(args) - fs.NArg(); first == 0 || args[first-1] != "--" {
		for _, a := range fs.Args() {
			if strings.HasPrefix(a, "-") && a != "-" {
				return fmt.Errorf("flags go before the paths; for a file named %s write ./%s", sanitizeCell(a), sanitizeCell(a))
			}
		}
	}
	src, err := parseCPSide(fs.Arg(0))
	if err != nil {
		return err
	}
	dst, err := parseCPSide(fs.Arg(1))
	if err != nil {
		return err
	}
	if src.remote == dst.remote {
		return errors.New("sp cp needs exactly one side of the form <id>:/path")
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	ctx := context.Background()
	// Local errors carry file names chosen by the sandbox.
	if src.remote {
		return sanitizeError(cpFromSandbox(ctx, base, c, src, dst, *recursive))
	}
	return sanitizeError(cpToSandbox(ctx, base, c, src, dst, *recursive))
}

func isDirAPIError(err error) bool {
	var ae *client.APIError
	return errors.As(err, &ae) && ae.StatusCode == http.StatusBadRequest &&
		strings.Contains(strings.ToLower(ae.Message), "is a directory")
}

// remoteIsDir says whether rpath is a directory in the sandbox. An answer
// that doesn't tell is an error: the copy would land in the wrong place.
func remoteIsDir(ctx context.Context, base string, c *client.Client, id, rpath string) (bool, error) {
	_, err := c.ListFiles(ctx, id, rpath)
	if err == nil {
		return true, nil
	}
	var ae *client.APIError
	if errors.As(err, &ae) && (ae.StatusCode == http.StatusNotFound || strings.Contains(ae.Message, "not a directory")) {
		return false, nil
	}
	return false, fmt.Errorf("cannot tell whether %s is a directory in the sandbox: %w", rpath, cliError(base, err))
}

func remoteBaseName(rpath string) (string, error) {
	trimmed := strings.TrimRight(rpath, "/")
	if trimmed == "" {
		return "", fmt.Errorf("cannot use %q as a file name", rpath)
	}
	base := path.Base(trimmed)
	if err := validateEntryName(base); err != nil {
		return "", fmt.Errorf("cannot use %q as a file name", rpath)
	}
	return base, nil
}

func remoteModeForFile(ctx context.Context, c *client.Client, id, rpath string) os.FileMode {
	entries, err := c.ListFiles(ctx, id, path.Dir(rpath))
	if err != nil {
		return 0o644
	}
	name := path.Base(rpath)
	for _, e := range entries {
		if e.Name == name && !e.IsDir {
			return modeOr(e.Mode, 0o644)
		}
	}
	return 0o644
}

// modeOr returns the permission bits of a listed mode, or def if the listing
// has none. A symlink's mode is its own (0777), not its target's.
func modeOr(s string, def os.FileMode) os.FileMode {
	if len(s) < 9 || isSymlinkMode(s) {
		return def
	}
	return parseModeString(s)
}

// parseModeString recovers the rwx permission bits from the symbolic mode
// the file API returns (e.g. "-rwxr-xr-x").
func parseModeString(s string) os.FileMode {
	if len(s) < 9 {
		return 0
	}
	p := s[len(s)-9:]
	permBits := [9]os.FileMode{0o400, 0o200, 0o100, 0o040, 0o020, 0o010, 0o004, 0o002, 0o001}
	var m os.FileMode
	for i := 0; i < 9; i++ {
		c := p[i]
		switch i % 3 {
		case 0:
			if c == 'r' {
				m |= permBits[i]
			}
		case 1:
			if c == 'w' {
				m |= permBits[i]
			}
		case 2:
			if c == 'x' || c == 's' || c == 't' {
				m |= permBits[i]
			}
		}
	}
	return m
}

func validateEntryName(name string) error {
	if name == "" || name == "." || name == ".." {
		return errors.New("empty or dot name")
	}
	if strings.ContainsAny(name, "/\\\x00") {
		return errors.New("contains a path separator or NUL")
	}
	if filepath.IsAbs(name) || filepath.Base(name) != name {
		return errors.New("not a single path component")
	}
	return nil
}

func isSymlinkMode(mode string) bool {
	return strings.HasPrefix(mode, "L")
}

func writeLocalFileAtomic(target string, data []byte, mode os.FileMode) error {
	// Write into a pipe or a device (/dev/stdout, /dev/null), never replace it.
	if st, err := os.Stat(target); err == nil && !st.Mode().IsRegular() && !st.IsDir() {
		f, err := os.OpenFile(target, os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		if _, err := f.Write(data); err != nil {
			f.Close()
			return err
		}
		return f.Close()
	}
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".safepit-cp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(mode.Perm()); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// stageRootFile writes what is to become rel into a temporary file next to it,
// has flush make it durable, and returns its name. c is nil, or this file.
func stageRootFile(root *os.Root, rel string, data io.Reader, mode os.FileMode, flush *diskFlush, c *comingFile) (string, error) {
	parent := filepath.Dir(rel)
	if parent != "." {
		if err := rootMkdirAll(root, parent, 0o755); err != nil {
			return "", err
		}
	}
	var (
		f    *os.File
		tmp  string
		last error
	)
	for i := 0; i < 10; i++ {
		var rnd [8]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			return "", err
		}
		tmp = filepath.Join(parent, ".safepit-cp-"+hex.EncodeToString(rnd[:]))
		f, last = root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if last == nil {
			break
		}
		if !errors.Is(last, fs.ErrExist) {
			return "", last
		}
		f = nil
	}
	if f == nil {
		return "", fmt.Errorf("could not create a temporary file next to %s: %v", rel, last)
	}
	cleanup := true
	defer func() {
		if cleanup {
			root.Remove(tmp)
		}
	}()
	if _, err := io.Copy(f, data); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Chmod(mode.Perm()); err != nil {
		f.Close()
		return "", err
	}
	if err := flush.sync(f, c); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	cleanup = false
	return tmp, nil
}

// rootMkdirAll creates rel under root one component at a time and refuses to
// traverse a symlink or a non-directory already present in the destination.
func rootMkdirAll(root *os.Root, rel string, perm os.FileMode) error {
	rel = filepath.Clean(rel)
	if rel == "." || rel == "" {
		return nil
	}
	if err := ensureSafeRel(rel); err != nil {
		return err
	}
	// Each directory is opened from the one above it: from root, every look at a
	// deep one would open all of those above again.
	in := root
	defer func() {
		if in != root {
			in.Close()
		}
	}()
	parts := strings.Split(rel, string(filepath.Separator))
	for i, part := range parts {
		info, err := in.Lstat(part)
		switch {
		case err == nil:
			if !info.IsDir() { // nor a symlink
				return fmt.Errorf("destination path %s is not a directory", sanitizeCell(filepath.Join(parts[:i+1]...)))
			}
		case !errors.Is(err, fs.ErrNotExist):
			return err
		default:
			if err := in.Mkdir(part, perm); err != nil && !errors.Is(err, fs.ErrExist) {
				return err
			}
		}
		if i == len(parts)-1 {
			break
		}
		next, err := in.OpenRoot(part)
		if err != nil {
			return err
		}
		if in != root {
			in.Close()
		}
		in = next
	}
	return nil
}

// rootChmod changes a directory's mode. It opens rel for reading.
func rootChmod(root *os.Root, rel string, mode os.FileMode) error {
	f, err := root.Open(rel)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Chmod(mode)
}

func ensureSafeRel(rel string) error {
	if rel == "" || filepath.IsAbs(rel) {
		return fmt.Errorf("unsafe path %q", rel)
	}
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == ".." {
			return fmt.Errorf("unsafe path %q", rel)
		}
	}
	return nil
}

func rootRename(root *os.Root, oldRel, newRel string) error {
	if err := ensureSafeRel(oldRel); err != nil {
		return err
	}
	if err := ensureSafeRel(newRel); err != nil {
		return err
	}
	return os.Rename(filepath.Join(root.Name(), oldRel), filepath.Join(root.Name(), newRel))
}

func cpFromSandbox(ctx context.Context, base string, c *client.Client, src, dst cpSide, recursive bool) error {
	id, rpath := src.id, src.remotePath
	copyFile := func(data []byte) error {
		target := dst.local
		if st, err := os.Stat(target); err == nil && st.IsDir() {
			baseName, err := remoteBaseName(rpath)
			if err != nil {
				return err
			}
			target = filepath.Join(target, baseName)
		} else if errors.Is(err, fs.ErrNotExist) && strings.HasSuffix(target, string(os.PathSeparator)) {
			return fmt.Errorf("destination directory %s does not exist", target)
		}
		return writeLocalFileAtomic(target, data, remoteModeForFile(ctx, c, id, rpath))
	}
	if dst.local == "-" {
		data, err := c.ReadFile(ctx, id, rpath)
		if err != nil {
			if isDirAPIError(err) {
				return errors.New("source is a directory: cannot copy a directory to stdout")
			}
			return cliError(base, err)
		}
		_, err = cliOut.Write(data)
		return err
	}
	if !recursive {
		data, err := c.ReadFile(ctx, id, rpath)
		if err != nil {
			if isDirAPIError(err) {
				return errors.New("source is a directory: use -r to copy directories recursively")
			}
			return cliError(base, err)
		}
		return copyFile(data)
	}

	// Recursive mode: a directory is listed; anything else is copied as a file.
	entries, lerr := c.ListTree(ctx, id, rpath)
	if lerr != nil {
		data, ferr := c.ReadFile(ctx, id, rpath)
		if ferr != nil {
			if isDirAPIError(ferr) {
				return cliError(base, lerr)
			}
			return cliError(base, ferr)
		}
		return copyFile(data)
	}
	target, err := localTreeTarget(dst.local, rpath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(target)
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Stat(".")
	if err != nil {
		return err
	}
	return stoppable(ctx, func(ctx context.Context) error {
		t := newTreeDownload(newCpRequests(ctx, c), base, c, id, root, newDiskFlush(info))
		t.stop(t.dir(rpath, "", entries, 0))
		return t.wait()
	})
}

// localTreeTarget picks where a remote directory tree is written locally.
// A trailing slash on the remote path or a root path copies its contents
// into dst. An existing local directory receives the tree under its remote
// base name; a non-existing destination becomes the copy itself.
func localTreeTarget(dstLocal, rpath string) (string, error) {
	contents := strings.HasSuffix(rpath, "/")
	baseName := ""
	if !contents {
		trimmed := strings.TrimRight(rpath, "/")
		base := path.Base(trimmed)
		if trimmed != "" && base != "." && base != "/" && base != ".." {
			baseName = base
		} else {
			contents = true
		}
	}
	st, err := os.Stat(dstLocal)
	switch {
	case err == nil:
		if !st.IsDir() {
			return "", fmt.Errorf("destination %s exists and is not a directory", dstLocal)
		}
		if contents || baseName == "" {
			return dstLocal, nil
		}
		if err := validateEntryName(baseName); err != nil {
			return "", fmt.Errorf("cannot use %q as a directory name", baseName)
		}
		return filepath.Join(dstLocal, baseName), nil
	case errors.Is(err, os.ErrNotExist):
		return dstLocal, nil
	default:
		return "", err
	}
}

// treeDownload copies a directory of the sandbox under root. Files are fetched
// side by side, and put in their place in the order of the listing: which of two
// names that are one file here comes first doesn't depend on the network.
type treeDownload struct {
	*cpRequests
	base  string
	c     *client.Client
	id    string
	root  *os.Root
	flush *diskFlush
	spare chan struct{} // what directories copied beside their parent take

	// See cp_pack.go.
	queue        sync.Mutex // for what follows
	small, alone []*wanted  // to be fetched together, and each by itself
	workers      int        // that look for more in the queue
	packs        int        // requests under way for small files
	noPacks      bool

	writers chan struct{}
}

func newTreeDownload(r *cpRequests, base string, c *client.Client, id string, root *os.Root, flush *diskFlush) *treeDownload {
	return &treeDownload{cpRequests: r, base: base, c: c, id: id, root: root, flush: flush,
		spare: make(chan struct{}, cpAheadDirs), writers: make(chan struct{}, cpWriters)}
}

// How many files of one directory may be on their way or wait for their turn,
// and how many directories are copied beside their parent. More of either would
// only be more temporary files and listings to keep.
const (
	cpAhead     = 1024
	cpAheadDirs = 1024
)

// fetched is a file that waits for its turn in the temporary file tmp. Without
// one there is nothing to put.
type fetched struct {
	tmp string
	err error
}

// dir copies remoteDir, which has entries, or is to be listed if that is nil,
// into rel, which exists. It returns when all below is done.
func (t *treeDownload) dir(remoteDir, rel string, entries []proto.TreeEntry, depth int) error {
	if depth > 512 {
		return errors.New("directory tree is too deep")
	}
	if entries == nil {
		t.take(0)
		err := t.request(func(ctx context.Context) (err error) {
			entries, err = t.c.ListTree(ctx, t.id, remoteDir)
			return err
		})
		t.give(0)
		if err != nil {
			return cliError(t.base, err)
		}
	}
	files := make(chan chan fetched, min(cpAhead, len(entries)))
	go t.fetchAll(remoteDir, rel, entries, files)
	var below sync.WaitGroup
	err := t.place(remoteDir, rel, entries, files, &below, depth)
	t.stop(err)
	for f := range files { // left after an error
		if got := <-f; got.tmp != "" {
			t.root.Remove(got.tmp)
		}
	}
	below.Wait()
	if err == nil {
		err = context.Cause(t.ctx)
	}
	return err
}

// skipEntry: links are never created from an untrusted listing, and sockets,
// devices and other special files are left out.
func skipEntry(e proto.FileEntry) bool {
	return isSymlinkMode(e.Mode) || !e.IsDir && e.Mode != "" && !strings.HasPrefix(e.Mode, "-")
}

// fetchAll starts to fetch the files among entries, and sends in their order
// where each arrives.
func (t *treeDownload) fetchAll(remoteDir, rel string, entries []proto.TreeEntry, files chan<- chan fetched) {
	defer close(files)
	var more []*wanted
	defer func() { t.want(more...) }()
	for _, e := range entries {
		if validateEntryName(e.Name) != nil {
			return // place says so
		}
		if e.IsDir || skipEntry(e.FileEntry) {
			continue
		}
		f := &wanted{path.Join(remoteDir, e.Name), filepath.Join(rel, e.Name), modeOr(e.Mode, 0o644), e.Size, make(chan fetched, 1)}
		select {
		case files <- f.done:
		default: // no room until some of these arrive
			t.want(more...)
			more = nil
			select {
			case files <- f.done:
			case <-t.ctx.Done():
				return
			}
		}
		more = append(more, f)
	}
}

func (t *treeDownload) fetch(remote, rel string, mode os.FileMode) (tmp string, err error) {
	err = t.request(func(ctx context.Context) error {
		data, err := t.c.OpenFile(ctx, t.id, remote)
		if err != nil {
			return err
		}
		defer data.Close()
		tmp, err = stageRootFile(t.root, rel, data, mode, t.flush, nil)
		return err
	})
	if isDirAPIError(err) {
		return "", nil // e.g. a symlink to a directory was not marked as one
	}
	return tmp, cliError(t.base, err)
}

// place puts the entries of one listing where they belong, one after the other.
func (t *treeDownload) place(remoteDir, rel string, entries []proto.TreeEntry, files <-chan chan fetched, below *sync.WaitGroup, depth int) error {
	var done writtenFiles
	for _, e := range entries {
		if t.ctx.Err() != nil {
			return context.Cause(t.ctx)
		}
		if err := validateEntryName(e.Name); err != nil {
			return fmt.Errorf("refusing unsafe file name %q from sandbox: %v", sanitizeCell(e.Name), err)
		}
		if skipEntry(e.FileEntry) {
			continue
		}
		childRel := filepath.Join(rel, e.Name)
		remoteChild := path.Join(remoteDir, e.Name)
		if other, ok := done.find(t.root, childRel); ok {
			return fmt.Errorf("%s and %s are one file on this disk; not overwriting the first with the second", sanitizeCell(path.Join(remoteDir, other)), sanitizeCell(remoteChild))
		}
		if e.IsDir {
			mode := modeOr(e.Mode, 0o755)
			if err := rootMkdirAll(t.root, childRel, mode|0o700); err != nil {
				return err
			}
			done.add(t.root, childRel)
			copyBelow := func() error {
				if err := t.dir(remoteChild, childRel, e.Entries, depth+1); err != nil {
					return err
				}
				return rootChmod(t.root, childRel, mode)
			}
			select {
			case t.spare <- struct{}{}:
				below.Add(1)
				go func() {
					defer below.Done()
					t.stop(copyBelow())
					<-t.spare
				}()
			default: // enough of them: this one goes first
				if err := copyBelow(); err != nil {
					return err
				}
			}
			continue
		}
		f, ok := <-files
		if !ok {
			return context.Cause(t.ctx)
		}
		got := <-f
		if got.err != nil {
			return got.err
		}
		if got.tmp == "" {
			continue
		}
		if err := rootRename(t.root, got.tmp, childRel); err != nil {
			t.root.Remove(got.tmp)
			return err
		}
		done.add(t.root, childRel)
	}
	return nil
}

// writtenFiles are the entries of one listing already written. Names that
// differ in the sandbox may be one file here: the disks of a Mac ignore the
// case and the Unicode form of names. Grouped by inode, so that a big directory
// isn't compared entry by entry.
type writtenFiles map[uint64][]os.FileInfo

func inode(info os.FileInfo) uint64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return st.Ino
	}
	return 0
}

func (w *writtenFiles) add(root *os.Root, rel string) {
	info, err := root.Lstat(rel)
	if err != nil {
		return
	}
	if *w == nil {
		*w = writtenFiles{}
	}
	(*w)[inode(info)] = append((*w)[inode(info)], info)
}

// find returns the entry that writing rel would overwrite.
func (w writtenFiles) find(root *os.Root, rel string) (string, bool) {
	info, err := root.Lstat(rel)
	if err != nil {
		return "", false
	}
	for _, other := range w[inode(info)] {
		if os.SameFile(info, other) {
			return other.Name(), true
		}
	}
	return "", false
}

func cpToSandbox(ctx context.Context, base string, c *client.Client, src, dst cpSide, recursive bool) error {
	id, rpath := dst.id, dst.remotePath
	wakeAhead(c, id) // while what it copies is read
	if src.local == "-" {
		data, err := io.ReadAll(io.LimitReader(cliIn, client.MaxFileSize+1))
		if err != nil {
			return err
		}
		if len(data) > client.MaxFileSize {
			return cliError(base, &client.TooLargeError{What: "file", Size: int64(len(data)), Limit: client.MaxFileSize})
		}
		if isDir, err := remoteIsDir(ctx, base, c, id, rpath); err != nil {
			return err
		} else if isDir {
			return errors.New("destination is a directory: give a file path when copying from stdin")
		}
		if err := c.WriteFile(ctx, id, rpath, data, 0o644); err != nil {
			return cliError(base, err)
		}
		return nil
	}
	info, err := os.Stat(src.local)
	if err != nil {
		return err
	}
	if info.IsDir() {
		if !recursive {
			return errors.New("source is a directory: use -r to copy directories recursively")
		}
		return uploadDir(ctx, base, c, id, src.local, rpath)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", src.local)
	}
	if info.Size() > client.MaxFileSize {
		return cliError(base, &client.TooLargeError{What: "file", Size: info.Size(), Limit: client.MaxFileSize})
	}
	data, err := os.ReadFile(src.local)
	if err != nil {
		return err
	}
	target := rpath
	if isDir, err := remoteIsDir(ctx, base, c, id, rpath); err != nil {
		return err
	} else if isDir {
		target = path.Join(rpath, filepath.Base(src.local))
	} else if strings.HasSuffix(rpath, "/") {
		return fmt.Errorf("destination directory %s does not exist in the sandbox", rpath)
	}
	if err := c.WriteFile(ctx, id, target, data, info.Mode().Perm()); err != nil {
		return cliError(base, err)
	}
	return nil
}

func uploadDir(ctx context.Context, base string, c *client.Client, id, srcDir, remoteDest string) error {
	walkRoot, err := filepath.EvalSymlinks(srcDir)
	if err != nil {
		return err
	}
	clean := filepath.Clean(srcDir)
	contents := strings.HasSuffix(srcDir, string(os.PathSeparator)) || filepath.Base(clean) == string(os.PathSeparator) || filepath.Base(clean) == "."
	target := remoteDest
	up := &treeUpload{cpRequests: newCpRequests(ctx, c), base: base, c: c, id: id}
	probed := make(chan struct{})
	go func() { defer close(probed); up.probe(ctx) }()
	if isDir, err := remoteIsDir(ctx, base, c, id, remoteDest); err != nil {
		return err
	} else if isDir {
		if !contents {
			baseName := filepath.Base(clean)
			if err := validateEntryName(baseName); err != nil {
				return fmt.Errorf("unsafe source directory name %q: %v", baseName, err)
			}
			target = path.Join(remoteDest, baseName)
		}
	} else if strings.HasSuffix(remoteDest, "/") {
		target = strings.TrimRight(remoteDest, "/")
		if target == "" {
			target = "/"
		}
	}
	<-probed
	up.stop(filepath.WalkDir(walkRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == walkRoot {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil // symlinks inside a tree are skipped
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil // parents are created by PUT /files; empty dirs are not representable
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(walkRoot, p)
		if err != nil {
			return err
		}
		if rel == "" || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("refusing to upload path outside source tree: %q", p)
		}
		if info.Size() > client.MaxFileSize {
			return cliError(base, &client.TooLargeError{What: "file", Size: info.Size(), Limit: client.MaxFileSize})
		}
		remotePath := path.Join(target, filepath.ToSlash(rel))
		up.add(upFile{p, remotePath, info.Size(), info.Mode().Perm()})
		return context.Cause(up.ctx)
	}))
	up.flush()
	return up.wait()
}
