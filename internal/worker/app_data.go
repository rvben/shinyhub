package worker

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/go-chi/chi/v5"
	"github.com/rvben/shinyhub/internal/fsx"
	"github.com/rvben/shinyhub/internal/storage"
)

const (
	appDataOwnersDir = ".owners"
	appDataTrashDir  = ".trash"
)

// appData keeps the data directories of the apps on this worker, one per slug
// at <root>/<slug>. A slug can pass from a deleted app to a new one, and the
// worker may have been offline when that happened, so the id of the app the
// files belong to is recorded at <root>/.owners/<slug>. When an app starts and
// the directory is recorded for another one, the directory is moved to
// <root>/.trash and removed.
type appData struct {
	root string
	// mu covers reading an owner and acting on it. Trees are moved while it is
	// held, but removed after, so it is never held for long.
	mu sync.Mutex
	// removals counts the trees being removed in the background.
	removals sync.WaitGroup
}

// checkSlug refuses a slug that names anything but its own directory in the
// root. The directories this type keeps for itself start with a dot, which no
// slug does.
func (d *appData) checkSlug(slug string) error {
	if slug == "" || strings.HasPrefix(slug, ".") || strings.ContainsAny(slug, "/\\\x00") {
		return fmt.Errorf("invalid app slug %q", slug)
	}
	return nil
}

// claim returns the data directory of the app that has slug, for that app to
// start with, created when missing. Files of another app that had the slug
// before are not in it. A directory without a recorded owner is taken to be this
// app's, so the data an app wrote before owners were recorded stays with it. A
// hub that does not send app ids passes 0, which leaves the owner unchecked.
func (d *appData) claim(slug string, appID int64) (string, error) {
	if err := d.checkSlug(slug); err != nil {
		return "", err
	}
	if appID != 0 {
		if err := d.setOwner(slug, appID); err != nil {
			return "", fmt.Errorf("claim data directory of %q: %w", slug, err)
		}
	}
	return d.provision(slug)
}

// mount returns the data directory of the app that has slug for another app to
// read, created when missing. It changes neither the files nor their owner: an
// app that only reads them, and whose hub may have named the source before it
// was replaced, cannot tell whose they are. Files recorded for another app than
// appID are refused with a foreignDataError. As for claim, an appID of 0 leaves
// the owner unchecked.
func (d *appData) mount(slug string, appID int64) (string, error) {
	if err := d.checkSlug(slug); err != nil {
		return "", err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if appID != 0 {
		owner, recorded, err := d.owner(slug)
		if err != nil {
			return "", fmt.Errorf("mount data directory of %q: %w", slug, err)
		}
		if recorded && owner != appID {
			return "", &foreignDataError{slug: slug, owner: owner, wanted: appID}
		}
	}
	return d.provision(slug)
}

// foreignDataError refuses the mount of a directory that belongs to another app
// than the one that has its slug. Its text is shown to the user of the app that
// asked for the mount.
type foreignDataError struct {
	slug          string
	owner, wanted int64
}

func (e *foreignDataError) Error() string {
	return fmt.Sprintf("the shared data of %[1]q on this worker belongs to another app with that name (app %[2]d, not app %[3]d); start %[1]q on it, then start this app again", e.slug, e.owner, e.wanted)
}

func (d *appData) provision(slug string) (string, error) {
	ref, err := storage.LocalVolume{Root: d.root}.Provision(slug)
	if err != nil {
		return "", err
	}
	return ref.Path, nil
}

// setOwner makes appID the owner of slug's directory, after moving away what
// another owner left. The move is on disk before the new owner is, so a crash
// in between leaves the old owner recorded and the next claim repeats the move.
func (d *appData) setOwner(slug string, appID int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	owner, recorded, err := d.owner(slug)
	if err != nil {
		return err
	}
	if recorded && owner == appID {
		return nil
	}
	if recorded {
		discarded, err := d.discard(slug, owner)
		if err != nil {
			return err
		}
		if discarded != "" {
			slog.Info("app data: removing the files of the app that had this name before", "slug", slug, "app", owner, "successor", appID)
			// The start this belongs to has a deadline, which a large tree
			// must not use up. The new app does not see the tree either way.
			d.removals.Add(1)
			go func() {
				defer d.removals.Done()
				if err := fsx.RemoveAll(discarded); err != nil {
					slog.Warn("app data: files of a deleted app were not removed; the next worker start retries", "slug", slug, "app", owner, "path", discarded, "err", err)
				}
			}()
		}
	}
	return d.recordOwner(slug, appID)
}

// remove deletes the files of a deleted app. Files that belong to another app
// that has the slug by now stay, and so does everything when there is nothing
// of this app here.
func (d *appData) remove(slug string, appID int64) error {
	if err := d.checkSlug(slug); err != nil {
		return err
	}
	if err := d.release(slug, appID); err != nil {
		return err
	}
	// This includes what an earlier request moved away and could not delete.
	trash := filepath.Join(d.root, appDataTrashDir)
	entries, err := os.ReadDir(trash)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var errs []error
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), discardedPrefix(appID)) {
			errs = append(errs, fsx.RemoveAll(filepath.Join(trash, entry.Name())))
		}
	}
	return errors.Join(errs...)
}

// release moves the files appID has under slug out of the way.
func (d *appData) release(slug string, appID int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	owner, recorded, err := d.owner(slug)
	if err != nil {
		return err
	}
	if recorded && owner != appID {
		return nil
	}
	if _, err := d.discard(slug, appID); err != nil {
		return err
	}
	if err := os.Remove(d.ownerPath(slug)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// removeDiscarded finishes the removals an earlier worker process did not. It
// can run while apps start: only trees that were already moved are listed.
func (d *appData) removeDiscarded() {
	d.mu.Lock()
	entries, err := os.ReadDir(filepath.Join(d.root, appDataTrashDir))
	d.mu.Unlock()
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("app data: cannot list the files of deleted apps", "err", err)
		}
		return
	}
	for _, entry := range entries {
		path := filepath.Join(d.root, appDataTrashDir, entry.Name())
		if err := fsx.RemoveAll(path); err != nil {
			slog.Warn("app data: files of a deleted app were not removed; the next worker start retries", "path", path, "err", err)
		}
	}
}

func (d *appData) ownerPath(slug string) string {
	return filepath.Join(d.root, appDataOwnersDir, slug)
}

// owner reads the recorded owner. An owner that cannot be read is an error, not
// an absent one: treating it as absent would hand the files to the next app.
func (d *appData) owner(slug string) (appID int64, recorded bool, err error) {
	b, err := os.ReadFile(d.ownerPath(slug))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	appID, err = strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("owner recorded in %s: %w", d.ownerPath(slug), err)
	}
	return appID, true, nil
}

func (d *appData) recordOwner(slug string, appID int64) error {
	dir := filepath.Join(d.root, appDataOwnersDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := syncDir(d.root); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".tmp-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := fmt.Fprintf(f, "%d\n", appID)
	if writeErr == nil {
		writeErr = f.Sync()
	}
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), d.ownerPath(slug)); err != nil {
		return err
	}
	return syncDir(dir)
}

// discardedPrefix starts the name of every directory in the trash that holds
// files of appID.
func discardedPrefix(appID int64) string { return strconv.FormatInt(appID, 10) + "-" }

// discard moves slug's directory, which is appID's, out of the way and returns
// where it went, or "" when there is none.
func (d *appData) discard(slug string, appID int64) (string, error) {
	trash := filepath.Join(d.root, appDataTrashDir)
	if err := os.MkdirAll(trash, 0o700); err != nil {
		return "", err
	}
	holder, err := os.MkdirTemp(trash, discardedPrefix(appID))
	if err != nil {
		return "", err
	}
	if err := fsx.Rename(filepath.Join(d.root, slug), filepath.Join(holder, slug)); err != nil {
		_ = os.Remove(holder)
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	return holder, syncDir(d.root)
}

// syncDir makes the renames done in dir survive a power loss.
func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// handleRemoveApp deletes what a deleted app left on this worker. The answer is
// sent once the files are gone.
func (s *replicaServer) handleRemoveApp(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	appID, err := strconv.ParseInt(chi.URLParam(r, "app_id"), 10, 64)
	if err != nil || appID <= 0 || s.appData.checkSlug(slug) != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if err := s.appData.remove(slug, appID); err != nil {
		slog.Warn("app data: files of a deleted app were not removed", "slug", slug, "app", appID, "err", err)
		http.Error(w, "files not removed", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// RemoveDiscardedAppData deletes files of deleted apps whose removal an earlier
// worker process started but did not finish.
func (s *replicaServer) RemoveDiscardedAppData() { s.appData.removeDiscarded() }
