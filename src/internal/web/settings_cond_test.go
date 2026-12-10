package web

import (
	"testing"

	"github.com/ctrliq/ascender/internal/api"
)

// The logging form's conditions read a setting the settings file gives
// (so the form does not edit it) from its effective value, and the field
// carries that value for settings.js.
func TestLoggingCondsReadSettingsFileValues(t *testing.T) {
	data := api.NewOMap().Set("LOG_AGGREGATOR_PROTOCOL", "relp").Set("LOG_AGGREGATOR_TLS", true)
	f := &settingsForm{edit: &settingsEdit{Kind: "logging"}, data: data, current: map[string]any{"LOG_AGGREGATOR_TLS": false}}
	cond := loggingConds["LOG_AGGREGATOR_TLS_CA_CERTIFICATE"]
	if got := f.condValue("LOG_AGGREGATOR_PROTOCOL"); got != "relp" {
		t.Errorf("protocol from the settings file: %q", got)
	}
	// The form's own value wins over the effective one.
	if got := f.condValue("LOG_AGGREGATOR_TLS"); got != "false" || condHolds(cond, f.condValue) {
		t.Errorf("TLS from the form: %q", got)
	}
	f.current["LOG_AGGREGATOR_TLS"] = true
	if !condHolds(cond, f.condValue) {
		t.Error("TLS fields hidden while the settings file sets the protocol to relp")
	}
	if got := condKeys(loggingConds["LOG_AGGREGATOR_VERIFY_CERT"]); len(got) != 2 || got[0] != "LOG_AGGREGATOR_PROTOCOL" || got[1] != "LOG_AGGREGATOR_TLS" {
		t.Errorf("condKeys %v", got)
	}
}
