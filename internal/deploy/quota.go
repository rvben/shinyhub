package deploy

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	"github.com/rvben/shinyhub/internal/data"
	"github.com/rvben/shinyhub/internal/fsx"
)

// ErrQuotaExceeded is returned when an app's on-disk footprint exceeds its
// configured per-app quota after a deploy would be committed.
var ErrQuotaExceeded = errors.New("app disk quota exceeded")

// MiB is 1 mebibyte expressed in bytes.
const MiB = int64(1) << 20

// CheckAppQuota returns the measured on-disk usage (in bytes) of
// appsDir/slug + appDataDir/slug (excluding the data dir's UploadTempDir
// subtree). If quotaMB > 0 and usage exceeds that limit, the returned error
// wraps ErrQuotaExceeded with the measured and allowed byte counts. A build
// cache that is what puts the app over the limit is dropped instead, or left out
// of the usage while a build is using it.
// quotaMB <= 0 disables the check and CheckAppQuota always returns a nil
// error. An empty appDataDir skips the data-dir contribution.
func CheckAppQuota(appsDir, appDataDir, slug string, quotaMB int) (int64, error) {
	used, err := appFootprint(appsDir, appDataDir, slug)
	if err != nil || quotaMB <= 0 {
		return used, err
	}
	limit := int64(quotaMB) * MiB
	if used > limit {
		used -= ReclaimBuildCache(appsDir, slug, used-limit)
	}
	if used > limit {
		return used, fmt.Errorf("%w: %d bytes used, %d bytes allowed", ErrQuotaExceeded, used, limit)
	}
	return used, nil
}

// appFootprint is the usage CheckAppQuota compares with the quota.
func appFootprint(appsDir, appDataDir, slug string) (int64, error) {
	used, err := DirSize(filepath.Join(appsDir, slug))
	if err != nil {
		return 0, fmt.Errorf("measure app size: %w", err)
	}
	if appDataDir != "" {
		dataUsed, err := data.DirSize(filepath.Join(appDataDir, slug))
		if err != nil {
			return 0, fmt.Errorf("measure app data size: %w", err)
		}
		used += dataUsed
	}
	return used, nil
}

// DirSize returns the sum of sizes (in bytes) of every regular file reachable
// from root. Symlinks are not followed — only their own metadata is counted,
// which is what we want for quota accounting. A missing root returns (0, nil)
// so callers can use it for first-deploy paths without a pre-stat, and files that
// disappear during the walk count as gone.
func DirSize(root string) (int64, error) {
	var total int64
	err := fsx.WalkLive(root, func(path string, d fs.DirEntry) error {
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		return nil
	})
	if err != nil {
		return 0, err
	}
	return total, nil
}
