package web

import (
	"testing"

	"github.com/ctrliq/ascender/internal/i18n"
)

// CUSTOM_THEME's detail is a CSS code block, or Not configured when unset.
func TestStylesheetDetail(t *testing.T) {
	loc := i18n.New(i18n.Default)
	css := `html[data-theme="custom"] body { color: red; }`
	d := settingDetailRow(loc, "CUSTOM_THEME", nil, "stylesheet", css)
	if d == nil || !d.Code || d.Mode != "css" || d.Rows != 8 || d.Value != css || d.Muted {
		t.Errorf("set: %+v", d)
	}
	for _, v := range []any{"", nil} {
		d := settingDetailRow(loc, "CUSTOM_THEME", nil, "stylesheet", v)
		if d == nil || d.Code || !d.Muted || d.Value != "Not configured" {
			t.Errorf("unset %#v: %+v", v, d)
		}
	}
}

// The custom theme follows the shipped ones in the list, and is dark when
// it has rules for PatternFly's dark class.
func TestThemeList(t *testing.T) {
	if got := themeList(nil); len(got) != len(Themes) {
		t.Fatalf("without a custom theme: %v", got)
	}
	got := themeList(&customTheme{Name: "Red", Dark: true})
	last := got[len(got)-1]
	if len(got) != len(Themes)+1 || last != (themeEntry{ID: "custom", Name: "Red", Dark: true}) {
		t.Errorf("with a custom theme: %v", got)
	}
	if len(Themes) != 4 {
		t.Errorf("themeList changed the shipped list: %v", Themes)
	}
	if !customDarkRe.MatchString(`html.pf-v6-theme-dark[data-theme="custom"] { }`) || customDarkRe.MatchString(`html[data-theme="custom"] { }`) {
		t.Error("customDarkRe")
	}
}
