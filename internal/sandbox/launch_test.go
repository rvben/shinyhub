package sandbox

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var unconfined = Spec{Level: LevelOff}

// The shim starts with an environment the app has no say in, and nothing of the
// app's appears on a command line.
func TestWrapKeepsTheAppEnvironmentOutOfTheShim(t *testing.T) {
	cmd := exec.Command("/bin/app", "serve")
	cmd.Env = []string{"PATH=/app/bin", "LD_PRELOAD=/app/lib.so", "TOKEN=s3cret"}
	launch, err := Wrap(cmd, ShimCommand, unconfined, true)
	if err != nil {
		t.Fatal(err)
	}
	defer launch.Abort()
	if len(cmd.Env) != 2 || cmd.Env[0] != "PATH=/usr/bin:/bin" || !strings.HasPrefix(cmd.Env[1], EnvVar+"=") {
		t.Errorf("shim environment = %q", cmd.Env)
	}
	if argv := strings.Join(cmd.Args, " "); strings.Contains(argv, "s3cret") || !strings.HasSuffix(argv, " -- /bin/app serve") {
		t.Errorf("shim argv = %q", argv)
	}
}

func TestWrapRefusesAnUnusableEnvironment(t *testing.T) {
	for name, env := range map[string][]string{
		"inherited": nil,
		"NUL":       {"TOKEN=s3c\x00ret"},
	} {
		cmd := exec.Command("/bin/app")
		cmd.Env = env
		if _, err := Wrap(cmd, ShimCommand, unconfined, false); err == nil || strings.Contains(err.Error(), "s3c") {
			t.Errorf("%s: error = %v; want one that does not show the value", name, err)
		}
	}
}

func TestEnvironmentSurvivesTheHandover(t *testing.T) {
	for _, env := range [][]string{
		{},
		{"A=1"},
		{"A=", "B=line\nline", "C=\"quoted\" $(x)", "D=" + strings.Repeat("x", 1<<20)},
	} {
		cmd := &exec.Cmd{Env: env}
		data, err := encodeEnv(cmd)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := decodeEnv(data); err != nil || !slices.Equal(got, env) {
			t.Errorf("handed over %.80q, got %.80q, %v", env, got, err)
		}
		for cut := range min(len(data), 40) {
			if got, err := decodeEnv(data[:cut]); err == nil {
				t.Errorf("%.80q cut to %d bytes was accepted as %q", env, cut, got)
			}
		}
	}
}

// shimmed runs argv through the real shim, which is this test binary.
func shimmed(t *testing.T, env []string, guarded bool, argv ...string) (cmd *exec.Cmd, launch *Launch, out *bytes.Buffer) {
	t.Helper()
	cmd = exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = t.TempDir(), env
	out = &bytes.Buffer{}
	cmd.Stdout, cmd.Stderr = out, out
	launch, err := Wrap(cmd, ShimCommand, unconfined, guarded)
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		launch.Abort()
		t.Fatal(err)
	}
	launch.Started()
	return cmd, launch, out
}

func TestShimAppliesTheEnvironmentToTheCommand(t *testing.T) {
	// Together more than a pipe holds, each below what Linux takes in one string.
	large := strings.Repeat("x", 100_000)
	cmd, _, out := shimmed(t, []string{"PATH=/usr/bin:/bin", "A=first", "A=two  words", "B=" + large, "C=" + large}, false,
		"/bin/sh", "-c", `printf '%s|%s|%s' "$A" "${#B}${#C}" "${SHINYHUB_SANDBOX_SPEC-unset}"`)
	if err := cmd.Wait(); err != nil || out.String() != "two  words|100000100000|unset" {
		t.Errorf("command printed %q, %v", out, err)
	}
}

func TestShimResolvesTheCommandOnThePathOfItsEnvironment(t *testing.T) {
	bin := t.TempDir()
	// Without an interpreter line only a shell can run it.
	if err := os.WriteFile(filepath.Join(bin, "app-tool"), []byte("echo tool \"$1\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd, _, out := shimmed(t, []string{"PATH=" + bin + ":/usr/bin:/bin"}, false, "app-tool", "one two")
	if err := cmd.Wait(); err != nil || out.String() != "tool one two\n" {
		t.Errorf("command printed %q, %v", out, err)
	}

	cmd, _, out = shimmed(t, []string{"PATH=/usr/bin:/bin"}, false, "app-tool")
	var exit *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 127 || !strings.Contains(out.String(), "app-tool") {
		t.Errorf("missing command: %v, output %q; want exit 127 and its name", err, out)
	}
}

func TestShimWaitsForTheGuard(t *testing.T) {
	for _, release := range []bool{true, false} {
		marker := filepath.Join(t.TempDir(), "ran")
		cmd, launch, out := shimmed(t, []string{"PATH=/usr/bin:/bin"}, true, "/usr/bin/touch", marker)
		time.Sleep(100 * time.Millisecond)
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the command ran before its release (%v)", err)
		}
		if release {
			if _, err := io.WriteString(launch.Guard, "ready\n"); err != nil {
				t.Fatal(err)
			}
		}
		_ = launch.Guard.Close()
		err := cmd.Wait()
		_, statErr := os.Stat(marker)
		if release && (err != nil || statErr != nil) {
			t.Errorf("released: %v, %v, output %q", err, statErr, out)
		}
		var exit *exec.ExitError
		if !release && (!errors.As(err, &exit) || exit.ExitCode() != 125 || !errors.Is(statErr, os.ErrNotExist)) {
			t.Errorf("abandoned: %v, marker %v; want exit 125 and no marker", err, statErr)
		}
	}
}
