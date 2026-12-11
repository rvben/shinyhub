package ui_test

import (
	"io/fs"
	"path"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/ui"
)

// maxEmbeddedMediaBytes caps each image and font the dashboard embeds. Every
// byte under static/ is linked into the server binary, whose stripped size
// scripts/check-artifact.sh holds to a budget with about 56 KB of headroom, so
// one unreduced image can fail that budget on its own. This test runs with the
// ordinary package tests and names the file, long before the release-shaped
// artifact check does. The largest file today is the 40 KB link-preview card.
const maxEmbeddedMediaBytes = 48 << 10

var embeddedMediaExts = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true,
	".avif": true, ".ico": true, ".woff": true, ".woff2": true, ".ttf": true,
	".otf": true,
}

func TestEmbeddedMediaStaysSmall(t *testing.T) {
	checked := 0
	err := fs.WalkDir(ui.Static(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !embeddedMediaExts[strings.ToLower(path.Ext(name))] {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		checked++
		if info.Size() > maxEmbeddedMediaBytes {
			t.Errorf("static/%s is %d bytes, over the %d-byte cap for an embedded image or font; "+
				"reduce it (a PNG with pngquant, as make server-social-card does) or serve it from outside the binary",
				name, info.Size(), maxEmbeddedMediaBytes)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked == 0 {
		t.Fatal("found no embedded images or fonts; the walk is not seeing static/")
	}
}
