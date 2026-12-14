package api

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rvben/shinyhub/internal/deploy"
)

func TestRejectedUploadPreservesExistingVersion(t *testing.T) {
	srv, store, token := newManifestE2EServer(t)
	defer srv.Close()
	const slug = "upload-collision"
	createGenerationTestApp(t, store, slug, 1, 16)
	srv.cfg.Storage.AppQuotaMB = 1
	root := srv.cfg.Storage.AppsDir
	if err := os.MkdirAll(filepath.Join(root, slug), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, slug, "quota"), make([]byte, 1<<20), 0600); err != nil {
		t.Fatal(err)
	}
	for _, existing := range []string{"zip", "extracted"} {
		t.Run(existing, func(t *testing.T) {
			now := time.Now()
			synctest.Test(t, func(t *testing.T) {
				// Advance the virtual clock to the token validity window and freeze
				// it for the upload, so the existing path has the same millisecond.
				time.Sleep(time.Until(now))
				version := fmt.Sprint(time.Now().UnixMilli())
				path := filepath.Join(root, slug, "bundles", version+".zip")
				if existing == "extracted" {
					path = filepath.Join(deploy.BundleDir(root, slug, version), "app.py")
				}
				if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
					t.Fatal(err)
				}
				original := []byte("original")
				if err := os.WriteFile(path, original, 0600); err != nil {
					t.Fatal(err)
				}
				rec := deployBareGeneration(t, srv, token, slug, "print('different upload')", false)
				if rec.Code != 413 {
					t.Errorf("want quota rejection, got %d %.100s", rec.Code, rec.Body.String())
				}
				if got, err := os.ReadFile(path); err != nil || string(got) != string(original) {
					t.Errorf("lost existing %s file: %q %v", existing, got, err)
				}
			})
		})
	}
}
