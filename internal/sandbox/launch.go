package sandbox

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// shimPath is the whole environment the shim starts with, apart from the Spec.
const shimPath = "PATH=/usr/bin:/bin"

// Launch holds the parent's side of a command that starts through the shim.
type Launch struct {
	// Guard, on a guarded launch, releases the command when a line is written to
	// it. When it is closed first, or its owner dies, the command never runs.
	Guard *os.File

	inherited []*os.File
}

// Wrap makes cmd start through the re-exec shim under spec: `<self> <shimArg>
// ... -- <the command>`. A guarded command also waits for Launch.Guard.
//
// The app chooses its own environment, and variables like LD_PRELOAD or
// GODEBUG act on any program that starts with them. The shim therefore starts
// with an environment chosen here, and cmd.Env travels through a pipe to be
// applied when the shim executes the command, confined by then. A pipe rather
// than argv, which every user of the host can read.
//
// Call Started once cmd.Start or cmd.Run has returned, or Abort when neither is
// called.
func Wrap(cmd *exec.Cmd, shimArg string, spec Spec, guarded bool) (*Launch, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("resolve self for sandbox: %w", err)
	}
	policy, err := spec.Encode()
	if err != nil {
		return nil, err
	}
	env, err := encodeEnv(cmd)
	if err != nil {
		return nil, err
	}
	l := &Launch{}
	// inherit makes a pipe whose read end the child gets as the returned number.
	inherit := func() (string, *os.File, error) {
		r, w, err := os.Pipe()
		if err != nil {
			return "", nil, err
		}
		cmd.ExtraFiles = append(cmd.ExtraFiles, r)
		l.inherited = append(l.inherited, r)
		return strconv.Itoa(2 + len(cmd.ExtraFiles)), w, nil
	}
	envFD, envWriter, err := inherit()
	if err != nil {
		return nil, fmt.Errorf("create environment pipe: %w", err)
	}
	argv := []string{self, shimArg, envFDFlag + envFD}
	if guarded {
		guardFD, guard, err := inherit()
		if err != nil {
			_ = envWriter.Close()
			l.Abort()
			return nil, fmt.Errorf("create startup guard: %w", err)
		}
		l.Guard = guard
		argv = append(argv, guardFDFlag+guardFD)
	}
	cmd.Args = append(append(argv, "--"), cmd.Args...)
	cmd.Path, cmd.Err = self, nil
	cmd.Env = []string{shimPath, EnvVar + "=" + policy}
	// The environment can be larger than what a pipe holds. When the child is
	// gone the write fails, because Started closes the parent's read end.
	go func() {
		defer envWriter.Close()
		_, _ = envWriter.Write(env)
	}()
	return l, nil
}

// Started closes the parent's copies of what the child inherited.
func (l *Launch) Started() {
	for _, f := range l.inherited {
		_ = f.Close()
	}
	l.inherited = nil
}

// Abort releases everything a launch that will not happen holds.
func (l *Launch) Abort() {
	l.Started()
	if l.Guard != nil {
		_ = l.Guard.Close()
		l.Guard = nil
	}
}

// encodeEnv returns cmd's environment, the last value of each name, as entries
// that each end in a NUL, followed by one more NUL.
func encodeEnv(cmd *exec.Cmd) ([]byte, error) {
	if cmd.Env == nil {
		// To os/exec this means the environment of this process, which holds
		// the server's own secrets.
		return nil, errors.New("sandboxed command has no environment of its own")
	}
	var b strings.Builder
	for _, entry := range cmd.Env {
		if name, _, _ := strings.Cut(entry, "="); strings.ContainsRune(entry, 0) {
			return nil, fmt.Errorf("environment variable %q contains a NUL", name)
		}
	}
	for _, entry := range cmd.Environ() {
		if entry != "" {
			b.WriteString(entry)
			b.WriteByte(0)
		}
	}
	b.WriteByte(0)
	return []byte(b.String()), nil
}

// decodeEnv reverses encodeEnv. The final NUL tells a complete environment from
// one whose sender died halfway.
func decodeEnv(data []byte) ([]string, error) {
	list, ok := strings.CutSuffix(string(data), "\x00")
	if ok && list == "" {
		return []string{}, nil
	}
	if list, ok = strings.CutSuffix(list, "\x00"); !ok {
		return nil, errors.New("incomplete environment")
	}
	return strings.Split(list, "\x00"), nil
}
