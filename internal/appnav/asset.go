package appnav

import (
	_ "embed"
	"encoding/hex"
	"io"
	"net/http"
	"strconv"
)

const assetPrefix = "/app/.shinyhub/nav/"

// AssetRoute keeps the asset reachable from the dedicated app origin.
const AssetRoute = assetPrefix + "{asset}"

// compressedRollbackScript contains the asset served by the release pinned in Makefile.
//
//go:embed assets/nav.rollback.min.js.gz
var compressedRollbackScript string

var (
	rollbackScript    = unpackScript(compressedRollbackScript)
	assetPath         = scriptAssetPath(Script)
	rollbackAssetPath = scriptAssetPath(rollbackScript)
)

func scriptAssetPath(script string) string {
	return assetPrefix + hex.EncodeToString(sha256Of(script)) + ".js"
}

// CanCacheScript reports whether the rollback release serves the current script.
func CanCacheScript() bool {
	return assetPath == rollbackAssetPath
}

// ServeAsset serves the current and rollback scripts at their content-addressed URLs.
func ServeAsset(w http.ResponseWriter, r *http.Request) {
	var script string
	switch r.URL.Path {
	case assetPath:
		script = Script
	case rollbackAssetPath:
		script = rollbackScript
	default:
		w.Header().Set("Cache-Control", "no-store")
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/javascript; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	// Forward authentication can attach a session cookie to this response.
	h.Set("Cache-Control", "private, max-age=31536000, immutable")
	h.Set("Content-Length", strconv.Itoa(len(script)))
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, script)
	}
}
