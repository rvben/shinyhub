package sandbox

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

// ShimCommand is the hidden first argument the control plane re-execs itself
// with to start a native app: `shinyhub <ShimCommand> ... -- <real command...>`.
const ShimCommand = "__sandbox"

const (
	envFDFlag   = "--env-fd="
	guardFDFlag = "--guard-fd="
)

// errNotReleased reports a guarded launch whose parent never released it.
var errNotReleased = errors.New("launch was not acknowledged")

// The shim runs from an init rather than from the command tree of the binary,
// so that it does the least possible before the app is confined and works from
// a test binary as well.
func init() {
	if len(os.Args) < 2 || os.Args[1] != ShimCommand {
		return
	}
	// RunShim returns only when the command was not started.
	err := RunShim(os.Args[2:])
	if errors.Is(err, errNotReleased) {
		os.Exit(125)
	}
	fmt.Fprintln(os.Stderr, err)
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
		os.Exit(127)
	}
	os.Exit(1)
}

// RunShim is the entry point of the re-exec shim. It reads the Spec from
// EnvVar, waits for its release on a guarded launch, applies isolation to the
// current process, and execs the real command (everything after the first "--"
// in args) with the environment Wrap sent. On success it never returns (the
// process image is replaced); it returns only on error.
//
// Without an environment from Wrap the command gets the shim's own, minus
// EnvVar: the app never sees its own isolation policy.
func RunShim(args []string) error {
	cmd, err := splitCommand(args)
	if err != nil {
		return err
	}
	raw, ok := os.LookupEnv(EnvVar)
	if !ok {
		return fmt.Errorf("sandbox shim: %s not set", EnvVar)
	}
	spec, err := DecodeSpec(raw)
	if err != nil {
		return err
	}
	env := scrubEnv(os.Environ(), EnvVar)
	if pipe, err := inheritedPipe(args, envFDFlag); err != nil {
		return err
	} else if pipe != nil {
		data, err := io.ReadAll(pipe)
		_ = pipe.Close()
		if err == nil {
			env, err = decodeEnv(data)
		}
		if err != nil {
			return fmt.Errorf("sandbox shim: receive environment: %w", err)
		}
	}
	if pipe, err := inheritedPipe(args, guardFDFlag); err != nil {
		return err
	} else if pipe != nil {
		_, err := bufio.NewReader(pipe).ReadString('\n')
		_ = pipe.Close()
		if err != nil {
			return errNotReleased
		}
	}
	// Resolve the target before restricting, so PATH lookup is unaffected by the
	// sandbox and the resolved binary is what we exec.
	bin, err := lookPath(cmd[0], env)
	if err != nil {
		return fmt.Errorf("sandbox shim: resolve %q: %w", cmd[0], err)
	}
	if err := Apply(spec); err != nil {
		return err
	}
	err = syscall.Exec(bin, cmd, env)
	if errors.Is(err, syscall.ENOEXEC) {
		// A script without an interpreter line runs in a shell, as execvp does.
		err = syscall.Exec("/bin/sh", append([]string{"/bin/sh", bin}, cmd[1:]...), env)
	}
	return fmt.Errorf("sandbox shim: execute %q: %w", bin, err)
}

// lookPath finds name the way the command itself would: on the PATH of its own
// environment, a relative entry included.
func lookPath(name string, env []string) (string, error) {
	for _, entry := range env {
		if path, ok := strings.CutPrefix(entry, "PATH="); ok {
			if err := os.Setenv("PATH", path); err != nil {
				return "", err
			}
		}
	}
	bin, err := exec.LookPath(name)
	if errors.Is(err, exec.ErrDot) {
		err = nil
	}
	return bin, err
}

// inheritedPipe opens the descriptor that the option called flag names among
// the shim's own arguments, or returns nil when the option is absent.
func inheritedPipe(args []string, flag string) (*os.File, error) {
	for _, arg := range args {
		if arg == "--" {
			break
		}
		value, ok := strings.CutPrefix(arg, flag)
		if !ok {
			continue
		}
		fd, err := strconv.Atoi(value)
		if err != nil || fd < 3 {
			return nil, fmt.Errorf("sandbox shim: invalid descriptor %q", arg)
		}
		return os.NewFile(uintptr(fd), flag), nil
	}
	return nil, nil
}

// splitCommand returns the command following the first "--" separator in args.
func splitCommand(args []string) ([]string, error) {
	for i, a := range args {
		if a == "--" {
			cmd := args[i+1:]
			if len(cmd) == 0 {
				return nil, fmt.Errorf("sandbox shim: no command after '--'")
			}
			return cmd, nil
		}
	}
	return nil, fmt.Errorf("sandbox shim: missing '-- <command>' separator")
}

// scrubEnv returns environ with any entry for key removed, so the sandboxed app
// never sees its own isolation policy.
func scrubEnv(environ []string, key string) []string {
	prefix := key + "="
	out := environ[:0:0]
	for _, e := range environ {
		if strings.HasPrefix(e, prefix) {
			continue
		}
		out = append(out, e)
	}
	return out
}
