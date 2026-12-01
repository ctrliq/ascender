package web

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Static URLs carry their file's content hash (?v=), so a browser keeps a
// file for good under its URL and fetches it again only once the file
// changes: a page rendered after a deploy names the new hash. The tag is
// the file's ETag, hex of the first half of its SHA-256.

// assetURL is the "static" template function: the URL of a file of the
// static tree, with its version when the file exists.
func (u *UI) assetURL(name string) string {
	if v := u.assetVersion(name); v != "" {
		return "/static/" + name + "?v=" + v
	}
	return "/static/" + name
}

// assetVersion is the content tag of a file of the static tree, "" for
// one that isn't there.
func (u *UI) assetVersion(name string) string {
	if !fs.ValidPath(name) {
		return ""
	}
	if u.static != nil {
		if v := u.static.files[name]; v != nil {
			return strings.Trim(v.etag, `"`)
		}
		return ""
	}
	return u.diskVersions.version(filepath.Join(u.api.Cfg.StaticDir, filepath.FromSlash(name)))
}

// diskVersions hashes the files of a static directory on disk
// (development), again whenever a file's size or modification time
// changes, so an edit shows under a new URL on the next page load.
type diskVersions struct {
	mu    sync.Mutex
	files map[string]diskVersion
}

type diskVersion struct {
	mod  time.Time
	size int64
	tag  string
}

func (d *diskVersions) version(file string) string {
	st, err := os.Stat(file)
	if err != nil || !st.Mode().IsRegular() {
		return ""
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if v, ok := d.files[file]; ok && v.mod.Equal(st.ModTime()) && v.size == st.Size() {
		return v.tag
	}
	body, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(body)
	tag := hex.EncodeToString(sum[:16])
	if d.files == nil {
		d.files = map[string]diskVersion{}
	}
	d.files[file] = diskVersion{mod: st.ModTime(), size: st.Size(), tag: tag}
	return tag
}

// revalidated are the extensions of the files an unversioned URL must not
// be kept for without asking: code, which changes with the pages. Other
// files (fonts and images the stylesheets name) may be kept an hour.
var revalidated = map[string]bool{".js": true, ".mjs": true, ".css": true, ".json": true, ".html": true, ".map": true}

// cacheControl sets how long a browser keeps a static file (the request's
// path is the file's name in the tree): for good when the URL's version is
// the file's, otherwise only until it has asked again (code) or an hour.
// A URL with another version (a page rendered before a deploy) is served
// the current file, which must not be kept under it.
func (u *UI) cacheControl(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		switch v := r.URL.Query().Get("v"); {
		case v != "" && v == u.assetVersion(name):
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		case v != "" || revalidated[strings.ToLower(path.Ext(name))]:
			w.Header().Set("Cache-Control", "no-cache")
		default:
			w.Header().Set("Cache-Control", "public, max-age=3600")
		}
		h.ServeHTTP(w, r)
	})
}
