//go:build ignore

// Run from internal/ui with make pack-ui. Using embed.FS gives the archive
// the same file selection and reproducible metadata as a plain Go build.
package main

import (
	"archive/zip"
	"bytes"
	"embed"
	"log"
	"os"
)

//go:embed static
var source embed.FS

func main() {
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	if err := w.AddFS(source); err != nil {
		log.Fatal(err)
	}
	if err := w.Close(); err != nil {
		log.Fatal(err)
	}
	if err := os.MkdirAll("tmp", 0755); err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile("tmp/static.zip", buf.Bytes(), 0644); err != nil {
		log.Fatal(err)
	}
}
