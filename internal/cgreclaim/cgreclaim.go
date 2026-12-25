// Package cgreclaim moves the memory of a frozen app to swap, for warm wake. Every
// runtime that can freeze an app uses it, the privileged broker included.
package cgreclaim

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// retryDelay spaces the reclaim passes of one freeze.
	retryDelay = 25 * time.Millisecond
	// stallLimit ends a freeze whose memory has stopped shrinking, which is what a
	// host without free swap looks like.
	stallLimit = 500 * time.Millisecond
	// timeLimit bounds a freeze whose memory keeps shrinking slowly. No pass starts
	// after it, but the kernel finishes the one it is in: a pass over a large app
	// takes seconds on a slow disk, and is worth it when it frees the app.
	timeLimit = 5 * time.Second
)

// Memory is the memory of a cgroup in bytes: what it holds in RAM, and what it has
// only in swap. The sum is the size of the app, wherever its pages are.
type Memory struct{ RAM, Swap uint64 }

// UntilFreed moves the memory of the frozen cgroup at dir to swap until
// minFraction of it is out of RAM, and returns the memory before and after. freed
// is false when the RAM stopped shrinking short of that, or the time ran out.
//
// It aims to leave half of what minFraction allows in RAM. The kernel evicts the
// least recently used pages first, so what stays is what the app's last requests
// touched, and the next wake finds those pages in place. Evicting them too saves
// a few MB and makes every wake read them back one page fault at a time.
//
// One request is not enough: a page on its way to swap stays charged until its
// write completes, so the first pass returns with much of the memory still
// counted, and a later pass collects it.
//
// The fraction is taken of RAM and swap together. An app that was woken and
// barely used has most of its memory in swap already; what it holds in RAM is
// small and mostly not reclaimable, and judging that alone would reject the apps
// that cost the least to keep frozen.
func UntilFreed(dir string, minFraction float64) (before, after Memory, freed bool, err error) {
	return untilFreed(minFraction,
		func() (Memory, error) { return Read(dir) },
		func(n uint64) error { return reclaim(filepath.Join(dir, "memory.reclaim"), n) })
}

func untilFreed(minFraction float64, read func() (Memory, error), reclaim func(uint64) error) (before, after Memory, freed bool, err error) {
	if before, err = read(); err != nil {
		return before, after, false, fmt.Errorf("measure memory before reclaim: %w", err)
	}
	after = before
	total := before.RAM + before.Swap
	keep := uint64(float64(total) * (1 - minFraction) / 2)
	if total > 0 && before.RAM <= keep {
		return before, after, true, nil
	}
	start := time.Now()
	progressAt := start
	for {
		if err = reclaim(after.RAM - keep); err != nil {
			return before, after, false, fmt.Errorf("reclaim: %w", err)
		}
		now, err := read()
		if err != nil {
			return before, after, false, fmt.Errorf("measure memory after reclaim: %w", err)
		}
		if now.RAM < after.RAM {
			progressAt = time.Now()
		}
		after = now
		if enoughFreed(total, after.RAM, minFraction) {
			return before, after, true, nil
		}
		if time.Since(progressAt) >= stallLimit || time.Since(start) >= timeLimit {
			return before, after, false, nil
		}
		time.Sleep(retryDelay)
	}
}

// enoughFreed reports whether a cgroup memory reclaim freed enough of a
// replica's memory to count as "freed" for warm-wake. It returns true only when
// the fraction of the total that is no longer resident meets minFraction, so a
// partial reclaim that leaves significant RAM resident is rejected and the caller
// falls back to a full Stop - preserving the never-worse-than-cold-stop invariant
// (today's hibernation frees all of an idle app's RAM).
//
// The bar is a fraction rather than a near-zero absolute because a reclaimed
// interpreter always retains non-swappable pages (page tables, mlocked regions,
// resident text); that bounded residual is the accepted cost of a warm wake.
func enoughFreed(total, resident uint64, minFraction float64) bool {
	if total == 0 || resident >= total {
		return false
	}
	freed := float64(total-resident) / float64(total)
	return freed >= minFraction
}

// Read reads the memory of the cgroup at dir from its files, so it is accurate
// while the processes are frozen.
//
// Swap is read first. The kernel can move a page at any time, also between two
// reads; in this order such a page is missed, which makes a freeze harder to
// grant. In the other order it would count twice and make one easier.
//
// A page read back from swap can keep its copy there and is then charged to both;
// it is in RAM, so it is taken off the swap figure. A kernel that does not account
// swap has no memory.swap.current; the memory then counts as resident only, which
// also makes a freeze harder to grant.
func Read(dir string) (Memory, error) {
	var m Memory
	swap, err := readBytes(filepath.Join(dir, "memory.swap.current"))
	switch {
	case err == nil:
		both, err := Stat(dir, "swapcached")
		if err != nil {
			return Memory{}, err
		}
		m.Swap = swap - min(swap, both)
	case !errors.Is(err, os.ErrNotExist):
		return Memory{}, err
	}
	if m.RAM, err = readBytes(filepath.Join(dir, "memory.current")); err != nil {
		return Memory{}, err
	}
	return m, nil
}

// readBytes reads a cgroup file that holds one byte count.
func readBytes(path string) (uint64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse %s: %w", path, err)
	}
	return n, nil
}

// Stat reads one value from the memory.stat file of the cgroup at dir.
func Stat(dir, key string) (uint64, error) {
	path := filepath.Join(dir, "memory.stat")
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	for line := range strings.Lines(string(b)) {
		if value, found := strings.CutPrefix(line, key+" "); found {
			return strconv.ParseUint(strings.TrimSpace(value), 10, 64)
		}
	}
	return 0, fmt.Errorf("%s has no %s", path, key)
}

// reclaim asks the kernel to reclaim up to n bytes from the cgroup whose
// memory.reclaim file is path. Anonymous pages move to swap; with no swap the
// kernel can only drop clean file pages, so little is freed (the caller sees that
// from the memory that stays in RAM).
//
// It writes via a raw blocking syscall on f.Fd() (which detaches the fd from the
// runtime netpoller). memory.reclaim returns EAGAIN when it reclaimed some but not
// the full requested amount - a regular *os.File write would park the goroutine on
// the poller waiting for the cgroup fd to become writable, which never happens. We
// treat EAGAIN as success: the kernel reclaimed what it could and the caller
// measures the actual drop against the threshold.
func reclaim(path string, n uint64) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	data := []byte(strconv.FormatUint(n, 10))
	fd := int(f.Fd())
	for {
		// The returned byte count is kernel-specific for memory.reclaim and is
		// intentionally ignored.
		switch _, err := syscall.Write(fd, data); err {
		case syscall.EINTR:
			continue
		case nil, syscall.EAGAIN:
			return nil
		default:
			return fmt.Errorf("write %s: %w", path, err)
		}
	}
}
