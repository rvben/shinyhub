//go:build linux

package nativebroker

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"github.com/rvben/shinyhub/internal/cgreclaim"
)

func (s *Server) suspend(ctx context.Context, rec record, fraction float64) (freed bool, err error) {
	if fraction <= 0 || fraction > 1 {
		return false, errors.New("reclaim fraction must be greater than zero and at most one")
	}
	if _, err = system(ctx, "/usr/bin/systemctl", "freeze", rec.Unit); err != nil {
		return false, err
	}
	defer func() {
		if !freed {
			// Cancellation must not leave a resident app frozen.
			thawCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_, thawErr := system(thawCtx, "/usr/bin/systemctl", "thaw", rec.Unit)
			if thawErr != nil {
				err = errors.Join(err, thawErr)
			}
		}
	}()
	props, err := properties(ctx, rec.Unit)
	if err != nil {
		return false, err
	}
	dir := filepath.Clean("/sys/fs/cgroup" + props["ControlGroup"])
	if dir != filepath.Join("/sys/fs/cgroup/system.slice", rec.Unit) {
		return false, errors.New("unexpected reclaim cgroup")
	}
	_, _, freed, err = cgreclaim.UntilFreed(dir, fraction)
	return freed, err
}
