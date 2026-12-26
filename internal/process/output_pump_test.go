package process

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func TestOutputPumpHelper(t *testing.T) {
	for i, arg := range os.Args {
		if arg == "native-output-pump" && len(os.Args) > i+2 {
			size, _ := strconv.ParseInt(os.Args[i+2], 10, 64)
			if err := PumpOutput(os.Args[i+1], size, os.Stdin, os.NewFile(3, "ready")); err != nil {
				os.Exit(2)
			}
			os.Exit(0)
		}
	}
}

// outputPumpBinary makes this test binary usable as the output pump. setup is
// shell code that runs in the pump's process first.
func outputPumpBinary(t *testing.T, setup string) string {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "pump")
	script := fmt.Sprintf("#!/bin/sh\n%s\nexec %q -test.run=^TestOutputPumpHelper$ -- \"$@\"\n", setup, executable)
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestOutputPumpOwnsRotatingLogAfterControllerClosesItsHandle(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "run.log")
	log, err := OpenLogFile(path, 1024)
	if err != nil {
		t.Fatal(err)
	}
	pump, writer, err := startOutputPump(outputPumpBinary(t, ""), log)
	if err != nil {
		t.Fatal(err)
	}
	_ = log.Close() // retired controller drops its own original file handle
	_, err = writer.WriteString("output after retirement\n")
	if err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	pump.finish()
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), "output after retirement") {
		t.Fatalf("output=%q err=%v", data, err)
	}
}

// Every way an app or a job hands over its output must survive a log that
// cannot be written. The pumped cases limit the size of the files the pump may
// write, which makes a real write to the real log fail.
func TestProcessOutlivesALogThatCannotBeWritten(t *testing.T) {
	// The process prints past the limit, and more than its pipe holds, before
	// it reports.
	command := func(done string) []string {
		return []string{"/bin/sh", "-c", `line=$(printf %01000d 0); i=0; while [ $i -lt 400 ]; do echo "$line"; i=$((i+1)); done && echo ok > "$0"`, done}
	}
	const limited = "ulimit -f 1"
	unwritable := func(t *testing.T) *LogFile {
		log, err := OpenLogFile(filepath.Join(t.TempDir(), "run.log"), 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = log.Close() })
		log.write = func(*os.File, []byte) (int, error) { return 0, syscall.ENOSPC }
		return log
	}
	for _, pumped := range []bool{true, false} {
		setup := func(t *testing.T) (*NativeRuntime, *LogFile, string) {
			rt := NewNativeRuntime()
			if pumped {
				rt.SetOutputPump(outputPumpBinary(t, limited))
			}
			return rt, unwritable(t), filepath.Join(t.TempDir(), "done")
		}
		finished := func(t *testing.T, done string) {
			t.Helper()
			if got, err := os.ReadFile(done); err != nil || string(got) != "ok\n" {
				t.Errorf("the process did not get past its output: %q, %v", got, err)
			}
		}
		t.Run(fmt.Sprintf("app/pumped=%v", pumped), func(t *testing.T) {
			rt, log, done := setup(t)
			ep, err := rt.Start(t.Context(), StartParams{Slug: "demo", Dir: t.TempDir(), Port: 1, Command: command(done)}, log)
			if err != nil {
				t.Fatal(err)
			}
			if err := rt.Wait(t.Context(), ep.Handle); err != nil {
				t.Errorf("Wait: %v", err)
			}
			finished(t, done)
		})
		t.Run(fmt.Sprintf("job/pumped=%v", pumped), func(t *testing.T) {
			rt, log, done := setup(t)
			info, err := rt.RunOnce(t.Context(), StartParams{Slug: "demo", Dir: t.TempDir(), Command: command(done)}, log)
			if err != nil || info.Code != 0 || info.Signaled {
				t.Errorf("RunOnce = %+v, %v; want a clean exit", info, err)
			}
			finished(t, done)
		})
	}
}

// A job's whole output is in its log when the run is reported, so what the
// scheduler adds afterwards comes last.
func TestJobOutputIsLoggedBeforeTheRunIsReported(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run.log")
	log, err := OpenLogFile(path, math.MaxInt64)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	rt := NewNativeRuntime()
	rt.SetOutputPump(outputPumpBinary(t, ""))
	if _, err := rt.RunOnce(t.Context(), StartParams{Slug: "demo", Dir: t.TempDir(), Command: []string{"/bin/sh", "-c", "echo first; echo second >&2"}}, log); err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(log, "third")
	if got, err := os.ReadFile(path); err != nil || string(got) != "first\nsecond\nthird\n" {
		t.Errorf("log = %q, %v", got, err)
	}
}
