package deploy_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/rvben/shinyhub/internal/data"
	"github.com/rvben/shinyhub/internal/deploy"
)

// churn keeps creating and deleting temporary files and directories under
// root, as an app that writes scratch files does, until the test ends.
func churn(t *testing.T, root string) {
	t.Helper()
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			for j := 0; j < 40; j++ {
				d := filepath.Join(root, fmt.Sprintf("tmp-%d-%d", i, j))
				_ = os.Mkdir(d, 0o755)
				_ = os.WriteFile(filepath.Join(d, "f"), nil, 0o644)
				_ = os.WriteFile(d+".f", nil, 0o644)
			}
			for j := 0; j < 40; j++ {
				d := filepath.Join(root, fmt.Sprintf("tmp-%d-%d", i, j))
				_ = os.RemoveAll(d)
				_ = os.Remove(d + ".f")
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-done })
}

// The churned files are empty and sort before the stable one, so a walk cut
// short by a vanished entry never reaches the only bytes there are.
func TestSizesAndListingSurviveFilesVanishingMidWalk(t *testing.T) {
	const size = 1 << 20
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "zz-stable"), make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
	churn(t, root)
	for i := 0; i < 300; i++ {
		if got, err := data.DirSize(root); err != nil || got != size {
			t.Fatalf("pass %d: data.DirSize = %d, %v; want %d", i, got, err, size)
		}
		if got, err := deploy.DirSize(root); err != nil || got != size {
			t.Fatalf("pass %d: deploy.DirSize = %d, %v; want %d", i, got, err, size)
		}
		files, err := data.List(root, 10000)
		if err != nil || len(files) == 0 || files[len(files)-1].Path != "zz-stable" {
			t.Fatalf("pass %d: data.List lost the stable file: %d entries, %v", i, len(files), err)
		}
		if has, err := data.HasAnyFile(root); err != nil || !has {
			t.Fatalf("pass %d: data.HasAnyFile = %v, %v; want true", i, has, err)
		}
	}
}
