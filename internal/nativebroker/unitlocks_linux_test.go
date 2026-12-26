//go:build linux

package nativebroker

import (
	"context"
	"testing"
	"time"
)

// The operations on one unit take turns, and those on other units go on.
func TestDispatchLocksOnlyItsUnit(t *testing.T) {
	const busy = "shinyhub-isolated-1-00000000000000000000000000000001.service"
	const other = "shinyhub-isolated-2-00000000000000000000000000000002.service"
	s := &Server{policy: Policy{StateDir: t.TempDir()}}
	for _, unit := range []string{busy, other} {
		// A finished worker, so its status needs no systemd.
		if err := s.save(record{Unit: unit, Final: &State{Unit: unit}}); err != nil {
			t.Fatal(err)
		}
	}
	status := func(unit string) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := s.dispatch(context.Background(), Request{Op: "status", Unit: unit}, nil)
			done <- err
		}()
		return done
	}
	answered := func(what string, done <-chan error) {
		t.Helper()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s got no answer", what)
		}
	}

	unlock := s.units.lock(busy)
	waiting := status(busy)
	answered("another unit", status(other))
	select {
	case <-waiting:
		t.Error("a second operation on a unit did not wait for the first")
	case <-time.After(100 * time.Millisecond):
		unlock()
		answered("the waiting operation", waiting)
	}
	if n := len(s.units.locks); n != 0 {
		t.Errorf("%d locks kept for units without an operation", n)
	}
}
