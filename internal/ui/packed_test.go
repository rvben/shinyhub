//go:build packedui

package ui_test

import (
	"bytes"
	"embed"
	"io/fs"
	"net/http"
	"slices"
	"testing"
	"testing/iotest"

	"github.com/rvben/shinyhub/internal/ui"
)

//go:embed static
var sourceAssets embed.FS

func TestPackedAssetsMatchSource(t *testing.T) {
	t.Setenv("SHINYHUB_DEV_STATIC", "")
	source, err := fs.Sub(sourceAssets, "static")
	if err != nil {
		t.Fatal(err)
	}
	packed := ui.Static()
	files := func(tree fs.FS) []string {
		var names []string
		err := fs.WalkDir(tree, ".", func(name string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				names = append(names, name)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return names
	}
	names := files(source)
	if got := files(packed); !slices.Equal(got, names) {
		t.Fatalf("packed paths = %v, want %v", got, names)
	}
	for _, name := range names {
		want, err := fs.ReadFile(source, name)
		if err != nil {
			t.Fatal(err)
		}
		got, err := fs.ReadFile(packed, name)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s differs from source", name)
		}
	}
}

func TestPackedAssetSeekAfterRead(t *testing.T) {
	t.Setenv("SHINYHUB_DEV_STATIC", "")
	const name = "bundle-rules.json"
	raw, err := sourceAssets.ReadFile("static/" + name)
	if err != nil {
		t.Fatal(err)
	}
	f, err := ui.Static().Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := iotest.TestReader(f, raw); err != nil {
		t.Fatal(err)
	}
}

func TestPackedAssetRangeAndValidators(t *testing.T) {
	t.Setenv("SHINYHUB_DEV_STATIC", "")
	raw, err := sourceAssets.ReadFile("static/app.js")
	if err != nil {
		t.Fatal(err)
	}
	rec := serve(t, "/static/app.js", map[string]string{
		"Range": "bytes=17-37", "Accept-Encoding": "gzip",
		"If-Modified-Since": "Fri, 01 Jan 2021 00:00:00 GMT",
	})
	if rec.Code != http.StatusPartialContent || !bytes.Equal(rec.Body.Bytes(), raw[17:38]) {
		t.Fatalf("range returned status %d and %d bytes", rec.Code, rec.Body.Len())
	}
	if got := rec.Header().Get("Last-Modified"); got != "" {
		t.Errorf("unexpected archive timestamp %q", got)
	}
}
