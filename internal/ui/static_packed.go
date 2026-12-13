//go:build packedui

package ui

import (
	"archive/zip"
	"bytes"
	_ "embed"
	"io"
	"io/fs"
	"strings"
	"sync"
	"time"
)

//go:embed tmp/static.zip
var packed string

var embeddedStatic = sync.OnceValue(func() fs.FS {
	r, err := zip.NewReader(strings.NewReader(packed), int64(len(packed)))
	if err != nil {
		panic(err)
	}
	return packedFS{r}
})

type packedFS struct{ *zip.Reader }

func (p packedFS) Open(name string) (fs.File, error) {
	f, err := p.Reader.Open(name)
	if err != nil {
		return nil, err
	}
	if _, dir := f.(fs.ReadDirFile); dir {
		return f, nil
	}
	return &packedFile{File: f, archive: p.Reader, name: name}, nil
}

// Stream ordinary reads, including the walk that hashes the whole dashboard.
// Only a seek (e.g. an HTTP Range request) needs a private uncompressed copy.
type packedFile struct {
	fs.File
	archive *zip.Reader
	name    string
	pos     int64
	buf     *bytes.Reader
}

func (f *packedFile) Read(b []byte) (int, error) {
	if f.buf != nil {
		return f.buf.Read(b)
	}
	n, err := f.File.Read(b)
	f.pos += int64(n)
	return n, err
}

func (f *packedFile) Seek(offset int64, whence int) (int64, error) {
	if f.buf == nil {
		b, err := fs.ReadFile(f.archive, f.name)
		if err != nil {
			return 0, err
		}
		f.buf = bytes.NewReader(b)
		if _, err := f.buf.Seek(f.pos, io.SeekStart); err != nil {
			return 0, err
		}
	}
	return f.buf.Seek(offset, whence)
}

func (f *packedFile) Stat() (fs.FileInfo, error) {
	info, err := f.File.Stat()
	if err != nil {
		return nil, err
	}
	return packedInfo{info}, nil
}

// The ZIP timestamp is synthetic. Only the content hash validates these assets.
type packedInfo struct{ fs.FileInfo }

func (packedInfo) ModTime() time.Time { return time.Time{} }
