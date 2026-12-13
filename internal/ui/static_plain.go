//go:build !packedui

package ui

import (
	"embed"
	"io/fs"
)

//go:embed static
var embedded embed.FS

func embeddedStatic() fs.FS { return embedded }
