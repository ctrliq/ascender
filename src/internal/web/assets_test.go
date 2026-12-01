package web

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ctrliq/ascender/internal/api"
	"github.com/ctrliq/ascender/internal/config"
)

// A static URL carries the file's tag; that URL is kept for good, an
// unversioned or stale one only until the browser asks again (code) or an
// hour (fonts, images).
func TestAssetVersions(t *testing.T) {
	files, err := newStaticFiles(fstest.MapFS{
		"js/app.js":        {Data: []byte("console.log(1)")},
		"css/fonts/a.woff": {Data: []byte("font")},
	})
	if err != nil {
		t.Fatal(err)
	}
	u := &UI{static: files}
	url := u.assetURL("js/app.js")
	if !strings.HasPrefix(url, "/static/js/app.js?v=") || len(url) != len("/static/js/app.js?v=")+32 {
		t.Fatalf("assetURL = %q", url)
	}
	if got := u.assetURL("js/missing.js"); got != "/static/js/missing.js" {
		t.Errorf("missing file: %q", got)
	}
	h := http.StripPrefix("/static/", u.cacheControl(files))
	for _, c := range []struct{ url, want string }{
		{url, "public, max-age=31536000, immutable"},
		{"/static/js/app.js", "no-cache"},
		{"/static/js/app.js?v=0123", "no-cache"},
		{"/static/css/fonts/a.woff", "public, max-age=3600"},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", c.url, nil))
		if w.Code != 200 || w.Header().Get("Cache-Control") != c.want {
			t.Errorf("%s: %d %q, want %q", c.url, w.Code, w.Header().Get("Cache-Control"), c.want)
		}
	}
}

// On disk (development) the tag follows the file's edits.
func TestAssetVersionsOnDisk(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "app.js")
	if err := os.WriteFile(file, []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	u := &UI{api: &api.Server{Cfg: &config.Config{StaticDir: dir}}}
	v1 := u.assetVersion("app.js")
	if v1 == "" || u.assetVersion("app.js") != v1 {
		t.Fatalf("version %q", v1)
	}
	if err := os.WriteFile(file, []byte("bb"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(file, time.Now().Add(time.Second), time.Now().Add(time.Second))
	if v2 := u.assetVersion("app.js"); v2 == "" || v2 == v1 {
		t.Errorf("after edit: %q (was %q)", v2, v1)
	}
	if u.assetVersion("../app.js") != "" {
		t.Error("a path outside the tree has a version")
	}
}
