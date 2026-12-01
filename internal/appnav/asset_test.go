package appnav

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

func TestServeCurrentAndRollbackAssets(t *testing.T) {
	if CanCacheScript() != (Script == rollbackScript) {
		t.Fatal("cached delivery requires the current script to match the rollback script")
	}
	for _, tt := range []struct {
		name   string
		script string
	}{
		{"current", Script},
		{"rollback", rollbackScript},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := fmt.Sprintf("/app/.shinyhub/nav/%x.js", sha256.Sum256([]byte(tt.script)))
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				rec := httptest.NewRecorder()
				ServeAsset(rec, httptest.NewRequest(method, path, nil))
				if rec.Code != http.StatusOK {
					t.Fatalf("%s %s returned HTTP %d", method, path, rec.Code)
				}
				if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(len(tt.script)) {
					t.Fatalf("%s Content-Length = %q, want %d", method, got, len(tt.script))
				}
				if got := rec.Header().Get("Cache-Control"); got != "private, max-age=31536000, immutable" {
					t.Fatalf("%s Cache-Control = %q", method, got)
				}
				want := tt.script
				if method == http.MethodHead {
					want = ""
				}
				if rec.Body.String() != want {
					t.Fatalf("%s %s returned incorrect bytes", method, path)
				}
			}
		})
	}
}
