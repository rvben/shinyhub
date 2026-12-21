package api

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
	"github.com/rvben/shinyhub/internal/fsx"
	"github.com/rvben/shinyhub/internal/storage"
)

// reserveDeployUpload claims both paths before extraction, outside the slug
// lock. Two requests in the same millisecond must never share cleanup rights.
// An archive or a directory can survive independently after interrupted pruning.
// The caller must call releaseDeployUpload when the request ends.
func (s *Server) reserveDeployUpload(slug string) (string, *os.File, error) {
	root := s.cfg.Storage.AppsDir
	bundles := filepath.Join(root, slug, "bundles")
	if err := os.MkdirAll(bundles, 0750); err != nil {
		return "", nil, err
	}
	if err := os.MkdirAll(filepath.Join(root, slug, "versions"), 0755); err != nil {
		return "", nil, err
	}
	for stamp := time.Now().UnixMilli(); ; stamp++ {
		version := strconv.FormatInt(stamp, 10)
		dir := deploy.BundleDir(root, slug, version)
		// Registered before it exists, so retention never sees it unregistered.
		if _, taken := s.uploadsInFlight.LoadOrStore(dir, struct{}{}); taken {
			continue
		}
		if err := os.Mkdir(dir, 0755); err != nil {
			s.uploadsInFlight.Delete(dir)
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return "", nil, err
		}
		out, err := os.OpenFile(filepath.Join(bundles, version+".zip"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err == nil {
			return version, out, nil
		}
		s.uploadsInFlight.Delete(dir)
		if cleanupErr := os.Remove(dir); cleanupErr != nil {
			return "", nil, errors.Join(err, cleanupErr)
		}
		if !errors.Is(err, os.ErrExist) {
			return "", nil, err
		}
	}
}

// releaseDeployUpload makes the upload subject to retention again. Until then
// its files belong to a request that may still be waiting for the slug lock.
func (s *Server) releaseDeployUpload(slug, version string) {
	s.uploadsInFlight.Delete(deploy.BundleDir(s.cfg.Storage.AppsDir, slug, version))
}

// uploadDirsInFlight lists slug's reserved version directories. They are
// pinned rather than counted as versions to keep: an upload that has not been
// deployed must not take the place of a version that can be rolled back to.
func (s *Server) uploadDirsInFlight(slug string) []string {
	versions := filepath.Dir(deploy.BundleDir(s.cfg.Storage.AppsDir, slug, "0"))
	var dirs []string
	s.uploadsInFlight.Range(func(dir, _ any) bool {
		if filepath.Dir(dir.(string)) == versions {
			dirs = append(dirs, dir.(string))
		}
		return true
	})
	return dirs
}

// discardUpload is called for unstarted uploads and candidates confirmed
// stopped. Persist the latter before removal so a backup, a schedule or a
// delayed failure write can defer cleanup without blocking the next upload.
func (s *Server) discardUpload(slug, version string, rejected *db.Deployment) {
	if rejected == nil {
		s.removeUploadFiles(slug, version)
		return
	}
	s.cleanupRejectedUploads(rejected.AppID, slug, "", rejected)
}

// cleanupRejectedUploads runs under the slug lock. Recheck all protections
// on every attempt, including the version awaiting admission.
func (s *Server) cleanupRejectedUploads(appID int64, slug, uploading string, stopped *db.Deployment) {
	// If the rejection also interrupted its cleanup write, retry that write
	// before checking quota. Only confirmed stops can supply these IDs.
	var ids []int64
	if pending, ok := s.pendingUploadCleanup.LoadAndDelete(appID); ok {
		ids = pending.([]int64)
	}
	if stopped != nil {
		ids = append(ids, stopped.ID)
	}
	retry := ids[:0]
	for _, id := range ids {
		if err := s.store.SetUploadCleanupPending(id, true); err != nil {
			slog.Warn("deploy: schedule upload cleanup", "deployment_id", id, "err", err)
			retry = append(retry, id)
		}
	}
	if len(retry) > 0 {
		s.pendingUploadCleanup.Store(appID, retry)
	}

	uploads, err := s.store.RejectedUploads(appID)
	if err != nil {
		slog.Warn("deploy: list rejected uploads", "slug", slug, "err", err)
		return
	}
	if len(uploads) == 0 {
		return
	}
	root := s.cfg.Storage.AppsDir
	release, ok, err := storage.TryAcquireBackupFence(root)
	if err != nil {
		slog.Warn("deploy: acquire backup fence", "slug", slug, "err", err)
		return
	}
	if !ok {
		return
	}
	defer release()
	dirs, err := s.store.ListPinnedScheduleDeploymentDirs(appID)
	if err != nil {
		slog.Warn("deploy: check rejected upload pins", "slug", slug, "err", err)
		return
	}
	pinned := make(map[string]bool, len(dirs))
	for _, dir := range dirs {
		pinned[filepath.Clean(dir)] = true
	}
	for _, d := range uploads {
		// Only remove paths derived from a server-generated numeric version.
		if _, err := strconv.ParseUint(d.Version, 10, 64); err != nil || d.Version == uploading || d.BundleDir != deploy.BundleDir(root, slug, d.Version) || pinned[d.BundleDir] {
			continue
		}
		if s.removeUploadFiles(slug, d.Version) {
			if err := s.store.SetUploadCleanupPending(d.ID, false); err != nil {
				slog.Warn("deploy: clear upload cleanup", "deployment_id", d.ID, "err", err)
			}
		}
	}
}

func (s *Server) removeUploadFiles(slug, version string) bool {
	root := s.cfg.Storage.AppsDir
	// Builds can leave read-only directories such as renv's sandbox.
	if err := fsx.RemoveAll(deploy.BundleDir(root, slug, version)); err != nil {
		slog.Warn("deploy: remove rejected version", "slug", slug, "version", version, "err", err)
		return false
	}
	if err := os.Remove(filepath.Join(root, slug, "bundles", version+".zip")); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("deploy: remove rejected bundle", "slug", slug, "version", version, "err", err)
		return false
	}
	return true
}
