package process

import "log/slog"

// warnNotFrozen reports a replica that warm wake could not freeze. It is stopped
// instead, and nothing else tells an operator who enabled warm wake that this
// app's next wake is a full start. replica is a slog key and value that name it,
// with more pairs for what is known about its memory.
func warnNotFrozen(replica ...any) {
	slog.Warn("warm wake: could not move enough of the app's memory to swap; stopping it, so its next wake is a full start. Check that this host has free swap", replica...)
}
