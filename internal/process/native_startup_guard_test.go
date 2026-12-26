package process_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/process"
)

func TestNativeStartupGuardBlocksExecUntilDurableAcknowledgement(t *testing.T) {
	bundle := t.TempDir()
	mgr := process.NewManager(t.TempDir(), process.NewNativeRuntime())
	marker := filepath.Join(bundle, "started")

	start := func(slug string, reservationHeld bool) *process.ProcessInfo {
		info, err := mgr.Start(process.StartParams{
			Slug: slug, Index: 0, Dir: bundle, Port: 19001,
			Command:                []string{"/bin/sh", "-c", "printf started > started; sleep 30"},
			GuardUntilAcknowledged: true,
			LaunchReservationHeld:  reservationHeld,
		})
		if err != nil {
			t.Fatalf("guarded Start: %v", err)
		}
		return info
	}

	// Closing an unacknowledged launch (the same pipe outcome as control-plane
	// death) must stop the supervisor without ever executing app code.
	start("guard-abort", false)
	time.Sleep(50 * time.Millisecond)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("app executed before acknowledgement: stat err=%v", err)
	}
	if err := mgr.StopReplicaConfirmed("guard-abort", 0); err != nil {
		t.Fatalf("stop unacknowledged guard: %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("aborted guard executed app code: stat err=%v", err)
	}

	release := mgr.AcquireLaunchReservation()
	info := start("guard-ack", true)
	competitorDone := make(chan error, 1)
	go func() {
		_, err := mgr.Start(process.StartParams{
			Slug: "competing-app", Index: 0, Dir: bundle, Port: 19002,
			Command: []string{"/bin/sh", "-c", "sleep 30"},
		})
		competitorDone <- err
	}()
	select {
	case err := <-competitorDone:
		t.Fatalf("competing launch crossed reservation before acknowledgement: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if err := mgr.AcknowledgeReplicaStart("guard-ack", 0); err != nil {
		t.Fatalf("acknowledge: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("acknowledged guard did not exec app")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case err := <-competitorDone:
		t.Fatalf("competing launch crossed reservation while guarded app became ready: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	release()
	select {
	case err := <-competitorDone:
		if err != nil {
			t.Fatalf("competing launch after reservation release: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("competing launch remained blocked after reservation release")
	}
	// exec preserves the supervisor PID, which is the durable recovery handle.
	if err := syscall.Kill(info.PID, 0); err != nil {
		t.Fatalf("acknowledged app PID %d is not alive: %v", info.PID, err)
	}
	if err := mgr.StopReplicaConfirmed("guard-ack", 0); err != nil {
		t.Fatalf("stop acknowledged app: %v", err)
	}
	if err := mgr.StopReplicaConfirmed("competing-app", 0); err != nil {
		t.Fatalf("stop competing app: %v", err)
	}
}

// The app's own variables act on whatever starts with them, a shell or the
// dynamic loader included. They take effect with the app, not with what runs
// before it while the launch can still be abandoned.
func TestNativeStartupGuardAppliesTheAppEnvironmentOnlyToTheApp(t *testing.T) {
	bundle := t.TempDir()
	early, received := filepath.Join(bundle, "early"), filepath.Join(bundle, "received")
	env := []string{
		"SHELLOPTS=xtrace",
		"PS4=$(/usr/bin/touch " + early + ")",
		"MULTILINE=first\nsecond = \"quoted\"",
		"EMPTY=",
		"TWICE=first", "TWICE=second",
		"LONG=" + strings.Repeat("x", 100_000),
	}
	if os.Getenv("TEST_DUMP_ENV") != "" {
		var out strings.Builder
		for _, name := range []string{"SHELLOPTS", "PS4", "MULTILINE", "EMPTY", "TWICE", "LONG", "SECRET"} {
			value, ok := os.LookupEnv(name)
			fmt.Fprintf(&out, "%s=%v %q\n", name, ok, value)
		}
		if err := os.WriteFile("received.tmp", []byte(out.String()), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename("received.tmp", "received"); err != nil {
			t.Fatal(err)
		}
		return
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	mgr := process.NewManager(t.TempDir(), process.NewNativeRuntime())
	info, err := mgr.Start(process.StartParams{
		Slug: "demo", Dir: bundle, Port: 19003,
		Env:                    append(env, "TEST_DUMP_ENV=1"),
		SecretEnv:              []string{"SECRET=s3cret"},
		Command:                []string{self, "-test.run=^TestNativeStartupGuardAppliesTheAppEnvironmentOnlyToTheApp$"},
		GuardUntilAcknowledged: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.StopReplicaConfirmed("demo", 0) })
	time.Sleep(300 * time.Millisecond)
	if _, err := os.Stat(early); !os.IsNotExist(err) {
		t.Errorf("an app variable ran a command before the launch was acknowledged (%v)", err)
	}
	// Only Linux shows it here: the waiting process has none of the app's values.
	if waiting, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", info.PID)); err == nil {
		for _, value := range []string{"PS4=", "s3cret"} {
			if strings.Contains(string(waiting), value) {
				t.Errorf("the environment before acknowledgement contains %q", value)
			}
		}
	}
	if err := mgr.AcknowledgeReplicaStart("demo", 0); err != nil {
		t.Fatal(err)
	}
	var got []byte
	for deadline := time.Now().Add(20 * time.Second); got == nil && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		got, _ = os.ReadFile(received)
	}
	want := fmt.Sprintf("SHELLOPTS=true %q\nPS4=true %q\nMULTILINE=true %q\nEMPTY=true \"\"\nTWICE=true \"second\"\nLONG=true %q\nSECRET=true \"s3cret\"\n",
		"xtrace", "$(/usr/bin/touch "+early+")", "first\nsecond = \"quoted\"", strings.Repeat("x", 100_000))
	if string(got) != want {
		t.Errorf("the app received\n%.600s\nwant\n%.600s", got, want)
	}
}
