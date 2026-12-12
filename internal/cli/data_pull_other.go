//go:build !linux && !darwin

package cli

import "os"

func publishPullExclusive(tmp, dest string) error {
	return os.Link(tmp, dest)
}
