package data

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rvben/shinyhub/internal/fsx"
)

// FileInfo describes a single entry returned by Put or List.
type FileInfo struct {
	Path       string `json:"path"`
	Size       int64  `json:"size"`
	SHA256     string `json:"sha256,omitempty"`
	ModifiedAt int64  `json:"modified_at,omitempty"`
}

// Put streams body into <dataDir>/<rel> via an atomic rename. It computes
// SHA-256 in the same pass and returns the resulting FileInfo.
//
// dataDir MUST already point at the per-app data dir (caller resolves via
// AppDataDir). rel is sanitized through SanitizeRelPath.
//
// The size parameter is accepted for API symmetry with quota-aware callers;
// quota enforcement happens at the HTTP boundary before Put is called.
func Put(dataDir, rel string, body io.Reader, size int64) (FileInfo, error) {
	u, err := BeginUpload(dataDir, rel)
	if err != nil {
		return FileInfo{}, err
	}
	defer u.Discard()
	if err := u.Receive(body); err != nil {
		return FileInfo{}, err
	}
	return u.Commit()
}

// Upload is a file on its way into an app's data directory, in the three
// steps Put takes at once: BeginUpload creates it in the directory's
// UploadTempDir, Receive streams the body into it, and Commit renames it into
// place. A caller that must keep the app from being deleted while files land
// in its directory can then hold that exclusion for Begin and Commit, which
// are quick, and not while a client sends the body.
type Upload struct {
	dataDir string
	rel     string
	tmpPath string
	f       *os.File
	size    int64
	sum     string
	done    bool
}

// BeginUpload creates dataDir and an empty temp file for an upload into it
// at rel, which is sanitized through SanitizeRelPath. It also creates rel's
// parent directories, so a destination that cannot hold the file (a parent
// that is a regular file, say) is refused before the body is received.
// The caller must Commit or Discard the upload.
func BeginUpload(dataDir, rel string) (*Upload, error) {
	clean, err := SanitizeRelPath(rel)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return nil, fmt.Errorf("mkdir data dir: %w", err)
	}
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return nil, fmt.Errorf("open data dir: %w", err)
	}
	defer root.Close()
	if err := mkdirParent(root, dataDir, clean); err != nil {
		return nil, err
	}
	// The app can write to its data directory, so the temp directory is
	// reached through root: a link in its place must not make the server
	// create the file elsewhere.
	temp, err := fsx.EnsureDirIn(root, UploadTempDir, 0o750)
	if err != nil {
		return nil, fmt.Errorf("mkdir temp: %w", err)
	}
	defer temp.Close()
	name := uuid.NewString()
	f, err := temp.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return nil, fmt.Errorf("open temp: %w", err)
	}
	return &Upload{dataDir: dataDir, rel: clean, tmpPath: filepath.Join(dataDir, UploadTempDir, name), f: f}, nil
}

// mkdirParent creates the parent directories of the sanitized path clean
// inside dataDir, which root holds open.
func mkdirParent(root *os.Root, dataDir, clean string) error {
	if _, err := SafeJoin(dataDir, clean); err != nil {
		return err
	}
	if err := root.MkdirAll(filepath.Dir(clean), 0o750); err != nil {
		return fmt.Errorf("mkdir parent: %w", err)
	}
	return nil
}

// Receive writes body to the upload's temp file and syncs it, computing its
// size and SHA-256 in the same pass. The file stays open from BeginUpload, so
// the write completes even if the directory is removed meanwhile; Commit then
// has nothing to rename.
func (u *Upload) Receive(body io.Reader) error {
	f := u.f
	u.f = nil
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), body)
	if err != nil {
		f.Close()
		return fmt.Errorf("copy: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("fsync: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close: %w", err)
	}
	u.size, u.sum = n, hex.EncodeToString(h.Sum(nil))
	return nil
}

// Commit renames the upload to <dataDir>/<rel>, replacing any file there.
// It creates rel's parent directories again, in case they were removed while
// the body was received.
func (u *Upload) Commit() (FileInfo, error) {
	clean := u.rel
	root, err := os.OpenRoot(u.dataDir)
	if err != nil {
		return FileInfo{}, fmt.Errorf("open data dir: %w", err)
	}
	defer root.Close()
	if err := mkdirParent(root, u.dataDir, clean); err != nil {
		return FileInfo{}, err
	}
	// Prefer the atomic rename that refuses every symlink on the way (Linux
	// openat2). Where openat2 is unavailable, SafeJoin has refused the links
	// that were there and the rename stays inside the data directory.
	switch err := atomicReplace(u.dataDir, clean, u.tmpPath); {
	case err == nil:
	case errors.Is(err, errAtomicUnsupported):
		if err := root.Rename(filepath.Join(UploadTempDir, filepath.Base(u.tmpPath)), clean); err != nil {
			return FileInfo{}, fmt.Errorf("rename: %w", err)
		}
	default:
		return FileInfo{}, err
	}
	u.done = true
	return FileInfo{Path: clean, Size: u.size, SHA256: u.sum}, nil
}

// Discard removes the upload's temp file unless Commit has moved it into
// place. It is safe to call after Commit.
func (u *Upload) Discard() {
	if u.f != nil {
		_ = u.f.Close()
		u.f = nil
	}
	if !u.done {
		_ = os.Remove(u.tmpPath)
		u.done = true
	}
}

// Sentinel errors returned by List, Delete, and DirSize.
var (
	ErrTooManyFiles = errors.New("too many files")
	ErrNotAFile     = errors.New("not a regular file")
	ErrFileNotFound = errors.New("file not found")
)

// List returns all regular files under dataDir, sorted by path, excluding the
// UploadTempDir subtree. It returns ErrTooManyFiles if the number of entries
// would exceed maxEntries. A missing dataDir is treated as empty, and a file
// the app deletes while it is being listed is left out.
func List(dataDir string, maxEntries int) ([]FileInfo, error) {
	var out []FileInfo
	err := fsx.WalkLive(dataDir, func(p string, d os.DirEntry) error {
		rel, relErr := filepath.Rel(dataDir, p)
		if relErr != nil {
			return relErr
		}
		if rel == "." {
			return nil
		}
		// Exclude the upload temp dir and everything inside it.
		first := rel
		if i := strings.IndexByte(rel, filepath.Separator); i >= 0 {
			first = rel[:i]
		}
		if first == UploadTempDir {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if len(out) >= maxEntries {
			return ErrTooManyFiles
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return infoErr
		}
		out = append(out, FileInfo{
			Path:       filepath.ToSlash(rel),
			Size:       info.Size(),
			ModifiedAt: info.ModTime().Unix(),
		})
		return nil
	})
	if errors.Is(err, ErrTooManyFiles) {
		return nil, ErrTooManyFiles
	}
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// Open returns a reader for the file at rel inside dataDir, along with its
// stat, for streaming back to a client. The caller owns the handle and must
// close it.
//
// The error contract is Delete's, deliberately: the same path that can be
// removed is the one that can be read back, so a caller gets ErrFileNotFound
// for a missing path, ErrNotAFile for a directory or other non-regular entry,
// and ErrInvalidPath (via SanitizeRelPath and SafeJoin) for traversal attempts,
// reserved prefixes and pre-existing symlinked components. The open is rooted
// in dataDir so a concurrent symlink swap cannot redirect a download outside
// that directory. The opened descriptor is checked to serve only regular files.
func Open(dataDir, rel string) (*os.File, os.FileInfo, error) {
	clean, err := SanitizeRelPath(rel)
	if err != nil {
		return nil, nil, err
	}
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, ErrFileNotFound
		}
		return nil, nil, err
	}
	defer root.Close()

	// Preserve rejection of pre-existing symlinks, including links to files
	// inside the data directory. This check alone is not a containment guard:
	// an app can replace a checked segment before the subsequent open.
	if _, err := SafeJoin(dataDir, clean); err != nil {
		return nil, nil, err
	}
	// Open relative to the held directory descriptor. Root.Open prevents both
	// symlink and directory-rename races from escaping the app-data directory.
	f, err := root.Open(clean)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, ErrFileNotFound
		}
		return nil, nil, err
	}
	// Stat the open descriptor rather than the path. Statting the path and then
	// opening it leaves a window in which the name can be repointed at something
	// that is not a regular file; this way the mode reported is the mode of the
	// thing actually being read.
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() {
		f.Close()
		return nil, nil, ErrNotAFile
	}
	return f, fi, nil
}

// Delete removes the file at rel inside dataDir. It returns ErrFileNotFound if
// the path does not exist, ErrNotAFile if the path is a directory or non-regular
// entry, and ErrInvalidPath (via SanitizeRelPath) for traversal attempts or
// reserved prefixes.
func Delete(dataDir, rel string) error {
	clean, err := SanitizeRelPath(rel)
	if err != nil {
		return err
	}
	if _, err := SafeJoin(dataDir, clean); err != nil {
		return err
	}
	switch err := atomicDelete(dataDir, clean); {
	case err == nil:
		return nil
	case errors.Is(err, errAtomicUnsupported):
		// Portable fallback: SafeJoin already rejected symlinked components,
		// and the root keeps the removal inside the data directory.
	default:
		return err
	}
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		if os.IsNotExist(err) {
			return ErrFileNotFound
		}
		return err
	}
	defer root.Close()
	fi, err := root.Lstat(clean)
	if err != nil {
		if os.IsNotExist(err) {
			return ErrFileNotFound
		}
		return err
	}
	if !fi.Mode().IsRegular() {
		return ErrNotAFile
	}
	return root.Remove(clean)
}

// DirSize returns the total byte size of all regular files under dataDir,
// excluding the UploadTempDir directly under dataDir. A directory of that name
// deeper in the tree is the app's own data and counts. Files the app deletes
// during the walk count as gone; a missing dataDir is empty.
func DirSize(dataDir string) (int64, error) {
	var total int64
	uploadTemp := filepath.Join(dataDir, UploadTempDir)
	err := fsx.WalkLive(dataDir, func(p string, d os.DirEntry) error {
		if d.IsDir() && p == uploadTemp {
			return filepath.SkipDir
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return infoErr
		}
		total += info.Size()
		return nil
	})
	return total, err
}

// HasAnyFile reports whether dataDir contains at least one regular file,
// excluding the UploadTempDir directly under dataDir, stopping at the first one found instead
// of visiting every entry the way DirSize does. Callers that only need to know
// whether an app has any data at all (rather than how much) should use this
// instead of DirSize(dataDir) > 0: on a data dir with many files, or one
// holding an entry the walk cannot stat, DirSize pays for (or fails on) every
// entry even though the answer was already decided by the first regular file
// found. A missing dataDir is "no data", not an error, matching DirSize.
func HasAnyFile(dataDir string) (bool, error) {
	var found bool
	uploadTemp := filepath.Join(dataDir, UploadTempDir)
	err := fsx.WalkLive(dataDir, func(p string, d os.DirEntry) error {
		if d.IsDir() && p == uploadTemp {
			return filepath.SkipDir
		}
		if d.Type().IsRegular() {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found, err
}

// CleanupUploadTemp removes entries inside the UploadTempDir that are older
// than maxAge. Only immediate children are inspected (no recursion). Errors
// from individual removals are collected and joined. A symlink in place of the
// directory is refused: what it points at is not the server's to clean up.
func CleanupUploadTemp(dataDir string, maxAge time.Duration) error {
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer root.Close()
	temp, err := fsx.OpenDirIn(root, UploadTempDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer temp.Close()
	entries, err := fs.ReadDir(temp.FS(), ".")
	if err != nil {
		return err
	}
	cutoff := time.Now().Add(-maxAge)
	var errs []error
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if info.ModTime().Before(cutoff) {
			if err := temp.Remove(entry.Name()); err != nil && !os.IsNotExist(err) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}
