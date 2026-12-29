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

	"github.com/Danutu89/safepit/internal/client"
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

func writeRootFileAtomic(root *os.Root, rel string, data []byte, mode os.FileMode) error {
	parent := filepath.Dir(rel)
	if parent != "." {
		if err := rootMkdirAll(root, parent, 0o755); err != nil {
			return err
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
			return err
		}
		tmp = filepath.Join(parent, ".safepit-cp-"+hex.EncodeToString(rnd[:]))
		f, last = root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if last == nil {
			break
		}
		if !errors.Is(last, fs.ErrExist) {
			return last
		}
		f = nil
	}
	if f == nil {
		return fmt.Errorf("could not create a temporary file next to %s: %v", rel, last)
	}
	cleanup := true
	defer func() {
		if cleanup {
			root.Remove(tmp)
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
	if err := rootRename(root, tmp, rel); err != nil {
		return err
	}
	cleanup = false
	return nil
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
	_, lerr := c.ListFiles(ctx, id, rpath)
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
	return downloadTree(ctx, base, c, id, rpath, "", root, 0)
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

func downloadTree(ctx context.Context, base string, c *client.Client, id, remoteDir, rel string, root *os.Root, depth int) error {
	if depth > 512 {
		return errors.New("directory tree is too deep")
	}
	entries, err := c.ListFiles(ctx, id, remoteDir)
	if err != nil {
		return cliError(base, err)
	}
	var done writtenFiles
	for _, e := range entries {
		if err := validateEntryName(e.Name); err != nil {
			return fmt.Errorf("refusing unsafe file name %q from sandbox: %v", sanitizeCell(e.Name), err)
		}
		if isSymlinkMode(e.Mode) {
			continue // never create links from untrusted listings
		}
		if !e.IsDir && e.Mode != "" && !strings.HasPrefix(e.Mode, "-") {
			continue // sockets, devices and other special files are skipped
		}
		childRel := e.Name
		if rel != "" {
			childRel = filepath.Join(rel, e.Name)
		}
		remoteChild := path.Join(remoteDir, e.Name)
		if other, ok := done.find(root, childRel); ok {
			return fmt.Errorf("%s and %s are one file on this disk; not overwriting the first with the second", sanitizeCell(path.Join(remoteDir, other)), sanitizeCell(remoteChild))
		}
		if e.IsDir {
			mode := modeOr(e.Mode, 0o755)
			if err := rootMkdirAll(root, childRel, mode|0o700); err != nil {
				return err
			}
			if err := downloadTree(ctx, base, c, id, remoteChild, childRel, root, depth+1); err != nil {
				return err
			}
			if err := rootChmod(root, childRel, mode); err != nil {
				return err
			}
			done.add(root, childRel)
			continue
		}
		data, err := c.ReadFile(ctx, id, remoteChild)
		if err != nil {
			if isDirAPIError(err) {
				continue // e.g. a symlink to a directory was not marked as one
			}
			return cliError(base, err)
		}
		if err := writeRootFileAtomic(root, childRel, data, modeOr(e.Mode, 0o644)); err != nil {
			return err
		}
		done.add(root, childRel)
	}
	return nil
}

// writtenFiles are the entries of one listing already written. Names that
// differ in the sandbox may be one file here: the disks of a Mac ignore the
// case and the Unicode form of names. Grouped by modification time, so that
// a big directory isn't compared entry by entry.
type writtenFiles map[int64][]os.FileInfo

func (w *writtenFiles) add(root *os.Root, rel string) {
	info, err := root.Lstat(rel)
	if err != nil {
		return
	}
	if *w == nil {
		*w = writtenFiles{}
	}
	t := info.ModTime().UnixNano()
	(*w)[t] = append((*w)[t], info)
}

// find returns the entry that writing rel would overwrite.
func (w writtenFiles) find(root *os.Root, rel string) (string, bool) {
	info, err := root.Lstat(rel)
	if err != nil {
		return "", false
	}
	for _, other := range w[info.ModTime().UnixNano()] {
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
	return filepath.WalkDir(walkRoot, func(p string, d fs.DirEntry, err error) error {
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
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		remotePath := path.Join(target, filepath.ToSlash(rel))
		if err := c.WriteFile(ctx, id, remotePath, data, info.Mode().Perm()); err != nil {
			return cliError(base, err)
		}
		return nil
	})
}
