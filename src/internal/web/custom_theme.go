package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"regexp"
	"strings"
	"sync"
)

// customThemeID is the theme id an administrator's CUSTOM_THEME stylesheet
// is offered under, the id its rules are scoped to (html[data-theme="custom"]).
const customThemeID = "custom"

// customThemePath serves the CUSTOM_THEME stylesheet to signed-in pages.
const customThemePath = "/custom-theme.css"

// customDarkRe is how the old UI (customTheme.js) told a dark custom theme:
// the stylesheet has rules for PatternFly's dark class, as the shipped
// dark themes do.
var customDarkRe = regexp.MustCompile(`html\.pf-v6-theme-dark\[data-theme`)

// customTheme is the CUSTOM_THEME setting as the pages use it: the theme
// menu's entry, and Version, a tag of the stylesheet that its URL carries
// so a browser caches each stylesheet for good and fetches a changed one.
type customTheme struct {
	Name    string
	Dark    bool
	Version string
	css     string
}

// customThemeCache keeps the last stylesheet's tag, so a page does not hash
// the stylesheet (up to 5 MiB) each time it renders. The settings cache
// hands back the same string until the setting changes, which makes the
// comparison cheap.
type customThemeCache struct {
	mu   sync.Mutex
	last *customTheme
}

// customTheme returns the administrator's theme, or nil when CUSTOM_THEME
// is empty.
func (u *UI) customTheme(ctx context.Context) *customTheme {
	css := u.api.Settings.String(ctx, "CUSTOM_THEME")
	if css == "" {
		return nil
	}
	name := u.api.Settings.String(ctx, "CUSTOM_THEME_NAME")
	if name == "" {
		// customTheme.js named an unnamed theme Custom, untranslated.
		name = "Custom"
	}
	c := &u.customThemes
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.last == nil || c.last.css != css {
		sum := sha256.Sum256([]byte(css))
		c.last = &customTheme{Dark: customDarkRe.MatchString(css), Version: hex.EncodeToString(sum[:8]), css: css}
	}
	t := *c.last
	t.Name = name
	return &t
}

// serveCustomTheme answers customThemePath with the stylesheet, to a
// signed-in user only, as the old UI read it from /api/v2/settings/ui/. A
// request naming the current version may cache it for good.
func (u *UI) serveCustomTheme(w http.ResponseWriter, r *http.Request) {
	if user, err := u.api.Authenticate(w, r); err != nil || user == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	t := u.customTheme(r.Context())
	if t == nil {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/css; charset=utf-8")
	if r.URL.Query().Get("v") == t.Version {
		h.Set("Cache-Control", "private, max-age=31536000, immutable")
	} else {
		h.Set("Cache-Control", "private, no-cache")
	}
	h.Set("ETag", `"`+t.Version+`"`)
	if match := r.Header.Get("If-None-Match"); match != "" && strings.Contains(match, `"`+t.Version+`"`) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write([]byte(t.css))
}

// themeEntry is one theme menu entry, as window.ASCENDER.themes and the
// templates read it.
type themeEntry struct {
	ID, Name string
	Dark     bool
}

// themeList is the shipped themes and, last, the custom one: customTheme.js
// appended it rather than sorting it in, so it is easy to find.
func themeList(custom *customTheme) []themeEntry {
	list := append([]themeEntry(nil), Themes...)
	if custom != nil {
		list = append(list, themeEntry{ID: customThemeID, Name: custom.Name, Dark: custom.Dark})
	}
	return list
}
