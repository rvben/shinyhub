package process

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// packageTrees are the directories of a version that uv installs packages into.
var packageTrees = []string{".venv", ".uv-cache"}

// maxSeparatedPath bounds the names the walk visits. An app can make a tree
// deeper than the system can name a file in, which only makes the walk slower.
const maxSeparatedPath = 4096

// separations holds one *separation per version directory this process has
// started code in.
var separations sync.Map

type separation struct {
	mu   sync.Mutex
	done bool
}

// SeparatePackageFiles gives the version in dir its own copy of each package
// file that is also linked from outside dir. Releases up to 0.27.5 hardlinked
// the packages of a requirements.txt app from the service user's uv cache, so
// versions they installed share files with that cache and with other apps. The
// sandbox checks paths, not files: a write to such a file in the app's own
// .venv would change it for all of them.
//
// Call it before running app code under the sandbox. The first call for a
// directory walks its packages and concurrent callers wait for it; later calls
// return at once, since nothing installs such links anymore. A failure is
// logged and tried again on the next call, and does not stop the app.
func SeparatePackageFiles(dir string) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		slog.Warn("cannot check an app version for shared package files", "dir", dir, "err", err)
		return
	}
	v, _ := separations.LoadOrStore(abs, &separation{})
	s := v.(*separation)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return
	}
	copied, err := separateFiles(abs, packageTrees...)
	if err != nil {
		slog.Warn("an app version may still share package files with other apps; redeploy the app to separate them",
			"dir", abs, "err", err)
		return
	}
	if copied > 0 {
		slog.Info("gave an app version its own copy of package files it shared with other apps",
			"dir", abs, "files", copied)
	}
	s.done = true
}

// SeparateFiles gives the version in dir its own copy of every file, package or
// not, that is also linked from outside dir. Call it after a command that can
// write outside dir and may have linked files from there, whatever the link
// mode in its environment.
func SeparateFiles(dir string) error {
	_, err := separateFiles(dir, ".")
	return err
}

// separateFiles gives the version in dir its own copy of each file in trees
// that is also linked from outside them, and reports how many it copied. It
// carries on after a file it cannot copy, and returns the first such error. The
// app can write to dir, so every access goes through an os.Root, which a
// symlink cannot lead out of dir.
func separateFiles(dir string, trees ...string) (copied int, err error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return 0, err
	}
	defer root.Close()

	type fileID struct{ dev, ino uint64 }
	type linkedFile struct {
		name  string
		info  fs.FileInfo
		links uint64
	}
	// The names of each linked file that are inside trees. uv links the files
	// of .venv to the version's own .uv-cache, which is no reason to copy them.
	var ids []fileID
	groups := map[fileID][]linkedFile{}

	var firstErr error
	keep := func(err error) {
		if firstErr == nil && !errors.Is(err, fs.ErrNotExist) {
			firstErr = err
		}
	}
	for _, tree := range trees {
		if info, err := root.Lstat(tree); err != nil || !info.IsDir() {
			if err != nil {
				keep(err)
			}
			continue
		}
		_ = fs.WalkDir(root.FS(), tree, func(name string, entry fs.DirEntry, err error) error {
			if err != nil {
				keep(err)
				return nil
			}
			if len(name) > maxSeparatedPath {
				keep(fmt.Errorf("path too long: %d bytes", len(name)))
				if entry.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if !entry.Type().IsRegular() {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				keep(err)
				return nil
			}
			stat, ok := info.Sys().(*syscall.Stat_t)
			if !ok || stat.Nlink < 2 {
				return nil
			}
			id := fileID{dev: uint64(stat.Dev), ino: stat.Ino}
			if _, ok := groups[id]; !ok {
				ids = append(ids, id)
			}
			groups[id] = append(groups[id], linkedFile{name: name, info: info, links: uint64(stat.Nlink)})
			return nil
		})
	}
	for _, id := range ids {
		files := groups[id]
		if uint64(len(files)) >= files[0].links {
			continue
		}
		var copyName string
		for _, f := range files {
			if copyName == "" {
				if err := replaceByCopy(root, f.name, f.info); err != nil {
					keep(fmt.Errorf("copy %s: %w", f.name, err))
					continue
				}
				copyName = f.name
				copied++
				continue
			}
			if err := replaceByLink(root, copyName, f.name, f.info); err != nil {
				if err := replaceByCopy(root, f.name, f.info); err != nil {
					keep(fmt.Errorf("copy %s: %w", f.name, err))
					continue
				}
			}
			copied++
		}
	}
	return copied, firstErr
}

// replaceByLink gives name the already separated copy at copyName. Copying each
// name of a file with many links would take as many copies of it as the app
// made links, which cost the app nothing.
func replaceByLink(root *os.Root, copyName, name string, info fs.FileInfo) (err error) {
	// Check that name still is the file the walk found before replacing it.
	current, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	opened, statErr := current.Stat()
	closeErr := current.Close()
	if statErr != nil {
		return statErr
	}
	if closeErr != nil {
		return closeErr
	}
	if !os.SameFile(opened, info) {
		return errors.New("the file was replaced in the meantime")
	}
	tmp := name + ".shinyhub-copy"
	if err := root.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := root.Link(copyName, tmp); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = root.Remove(tmp)
		}
	}()
	return root.Rename(tmp, name)
}

// replaceByCopy replaces the file name by a copy of it with the same
// permissions and modification time, which Python compares with the time
// recorded in the compiled module.
func replaceByCopy(root *os.Root, name string, info fs.FileInfo) (err error) {
	// The app can put a FIFO here after the walk, which O_NONBLOCK opens without
	// waiting for a writer.
	src, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer src.Close()
	opened, err := src.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(opened, info) {
		return errors.New("the file was replaced in the meantime")
	}
	tmp := name + ".shinyhub-copy"
	// Left behind when the server stopped in the middle of a copy.
	if err := root.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	dst, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = root.Remove(tmp)
		}
	}()
	err = copyData(dst, src, opened.Size())
	if err == nil {
		err = dst.Chmod(info.Mode().Perm())
	}
	if closeErr := dst.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = root.Chtimes(tmp, info.ModTime(), info.ModTime()); err != nil {
		return err
	}
	return root.Rename(tmp, name)
}

// copyData copies the data ranges of src to dst and keeps its holes and size.
// A file that looks huge and takes little space must not take its size on disk
// once copied: a running app can plant such a file in its version, and writing
// out its holes could fill the server's disk.
func copyData(dst, src *os.File, size int64) error {
	err := copySparse(dst, src, size)
	if err != nil && (errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.ENOSYS)) {
		return copyWholesale(dst, src, size)
	}
	return err
}

// copySparse copies the ranges that hold data, as the filesystem reports them.
func copySparse(dst, src *os.File, size int64) error {
	var pos int64
	for pos < size {
		data, err := unix.Seek(int(src.Fd()), pos, unix.SEEK_DATA)
		if err != nil {
			if errors.Is(err, unix.ENXIO) {
				break
			}
			return err
		}
		if data >= size {
			break
		}
		hole, err := unix.Seek(int(src.Fd()), data, unix.SEEK_HOLE)
		if err != nil {
			return err
		}
		if hole > size {
			hole = size
		}
		if hole <= data {
			return fmt.Errorf("data at %d has no end after it", data)
		}
		if _, err := src.Seek(data, io.SeekStart); err != nil {
			return err
		}
		if _, err := dst.Seek(data, io.SeekStart); err != nil {
			return err
		}
		if _, err := io.CopyN(dst, src, hole-data); err != nil {
			return err
		}
		pos = hole
	}
	return dst.Truncate(size)
}

// copyWholesale copies size bytes for a filesystem that does not report holes.
func copyWholesale(dst, src *os.File, size int64) error {
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if _, err := dst.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if _, err := io.CopyN(dst, src, size); err != nil {
		return err
	}
	return dst.Truncate(size)
}
