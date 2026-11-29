package policy

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ctrliq/ascender/internal/crypto"
	"github.com/ctrliq/ascender/internal/db"
)

// Setting describes one policy setting.
type Setting struct {
	Key      string
	Type     string // choice, boolean, integer, float, string, text, object
	Label    string
	Help     string
	Default  any
	Choices  [][2]string
	Secret   bool
	Min, Max float64
	// Group places the setting on the settings screen.
	Group string
}

// Settings are the policy settings, in display order. The OPA_* names
// and meanings are AWX's.
var Settings = []Setting{
	{Key: "POLICY_MODE", Type: "choice", Group: "general", Label: "Policy enforcement",
		Help:    "Disabled: jobs are not checked. Internal: the policies defined in Ascender decide. External: an Open Policy Agent server decides.",
		Default: ModeDisabled, Choices: [][2]string{{ModeDisabled, "Disabled"}, {ModeInternal, "Internal policies"}, {ModeExternal, "External (Open Policy Agent)"}}},
	{Key: "POLICY_ON_ERROR", Type: "choice", Group: "general", Label: "When a decision cannot be made",
		Help:    "What happens to a job when a policy fails to evaluate or the policy server cannot be reached. Fail closed refuses the job; fail open lets it run and records the error.",
		Default: "fail_closed", Choices: [][2]string{{"fail_closed", "Fail closed (refuse the job)"}, {"fail_open", "Fail open (run the job)"}}},
	{Key: "POLICY_LAUNCH_CHECK", Type: "boolean", Group: "general", Label: "Check at launch",
		Help:    "Also evaluate when a user launches a job, so that a denied launch is refused at once with the violations. Jobs are always checked again when they start.",
		Default: true},
	{Key: "POLICY_DECISION_RETENTION_DAYS", Type: "integer", Group: "general", Label: "Days to keep decisions",
		Help:    "Policy decisions older than this are deleted, every six hours. 0 keeps them forever.",
		Default: int64(365), Min: 0, Max: 36500},
	{Key: "OPA_HOST", Type: "string", Group: "opa", Label: "OPA server hostname",
		Help: "The hostname of the Open Policy Agent server, without http:// or https://.", Default: ""},
	{Key: "OPA_PORT", Type: "integer", Group: "opa", Label: "OPA server port", Default: int64(8181), Min: 1, Max: 65535},
	{Key: "OPA_SSL", Type: "boolean", Group: "opa", Label: "Use TLS", Help: "Connect to the OPA server with HTTPS.", Default: false},
	{Key: "OPA_DEFAULT_QUERY_PATH", Type: "string", Group: "opa", Label: "Default query path",
		Help: "The OPA package/rule queried for every job, besides the paths set on its organization, inventory, project, template or inventory source. Leave empty to query only those.", Default: ""},
	{Key: "OPA_AUTH_TYPE", Type: "choice", Group: "opa", Label: "Authentication type", Default: "None",
		Choices: [][2]string{{"None", "None"}, {"Token", "Token"}, {"Certificate", "Certificate"}}},
	{Key: "OPA_AUTH_TOKEN", Type: "string", Group: "opa", Label: "Authentication token", Secret: true, Default: "",
		Help: "Sent as a bearer token when the authentication type is Token."},
	{Key: "OPA_AUTH_CLIENT_CERT", Type: "text", Group: "opa", Label: "Client certificate", Default: "",
		Help: "PEM client certificate for mutual TLS, when the authentication type is Certificate."},
	{Key: "OPA_AUTH_CLIENT_KEY", Type: "text", Group: "opa", Label: "Client key", Secret: true, Default: "",
		Help: "PEM private key of the client certificate."},
	{Key: "OPA_AUTH_CA_CERT", Type: "text", Group: "opa", Label: "CA certificate", Default: "",
		Help: "PEM certificate authority the OPA server's certificate is checked against. Empty uses the system's."},
	{Key: "OPA_AUTH_CUSTOM_HEADERS", Type: "object", Group: "opa", Label: "Custom headers", Secret: true, Default: map[string]any{},
		Help: "Headers sent with every request to the OPA server, as a JSON object. The token's Authorization header overrides one given here. Values are stored encrypted and shown as $encrypted$; send $encrypted$ back to keep a header's stored value."},
	{Key: "OPA_REQUEST_TIMEOUT", Type: "float", Group: "opa", Label: "Request timeout", Default: 1.5, Min: 0.1, Max: 60,
		Help: "Seconds to wait for the OPA server."},
	{Key: "OPA_REQUEST_RETRIES", Type: "integer", Group: "opa", Label: "Request retries", Default: int64(2), Min: 0, Max: 10,
		Help: "Times to retry a request that failed to connect or timed out."},
}

// SettingByKey finds a setting.
func SettingByKey(key string) (*Setting, bool) {
	for i := range Settings {
		if Settings[i].Key == key {
			return &Settings[i], true
		}
	}
	return nil, false
}

// Config is the policy settings, read.
type Config struct {
	Mode          string
	OnError       string
	LaunchCheck   bool
	RetentionDays int64
	OPA           OPAConfig
}

// FailOpen reports whether errors let a job run.
func (c *Config) FailOpen() bool { return c.OnError == "fail_open" }

// OPAConfig is the external engine's connection.
type OPAConfig struct {
	Host, AuthType, Token, ClientCert, ClientKey, CACert, DefaultPath string
	Port, Retries                                                     int64
	SSL                                                               bool
	Headers                                                           map[string]string
	Timeout                                                           float64
}

// LoadValues reads every setting's effective value, secrets decrypted.
// Values that fail to decrypt read as unset.
func LoadValues(ctx context.Context, q db.Querier, secret string) (map[string]any, map[string]bool, error) {
	vals := map[string]any{}
	set := map[string]bool{}
	for _, s := range Settings {
		vals[s.Key] = s.Default
	}
	// Before migration 0006 has run (ascender-task migrates in the
	// background, and may claim jobs first) there is no table, so no
	// setting: the defaults, with enforcement disabled. Asked of the
	// catalog rather than by querying the table, since a failed query
	// would abort the launch transaction this may run in.
	var exists bool
	if err := q.QueryRow(ctx, `SELECT to_regclass('ascender_policy_setting') IS NOT NULL`).Scan(&exists); err != nil {
		return nil, nil, err
	}
	if !exists {
		return vals, set, nil
	}
	rows, err := q.Query(ctx, `SELECT id, key, value FROM ascender_policy_setting`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var key string
		var raw []byte
		if err := rows.Scan(&id, &key, &raw); err != nil {
			return nil, nil, err
		}
		s, ok := SettingByKey(key)
		if !ok {
			continue
		}
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			continue
		}
		if sv, ok := v.(string); ok && s.Secret && crypto.IsEncrypted(sv) {
			pk := id
			plain, err := crypto.DecryptField(secret, "value", &pk, sv)
			if err != nil {
				continue
			}
			v = plain
			if s.Type == "object" {
				var obj map[string]any
				if err := json.Unmarshal([]byte(plain), &obj); err != nil {
					continue
				}
				v = obj
			}
		}
		vals[key] = normalizeSetting(s, v)
		set[key] = true
	}
	return vals, set, rows.Err()
}

func normalizeSetting(s *Setting, v any) any {
	switch s.Type {
	case "integer":
		if f, ok := v.(float64); ok {
			return int64(f)
		}
	}
	return v
}

// LoadConfig reads the settings.
func LoadConfig(ctx context.Context, q db.Querier, secret string) (*Config, error) {
	vals, _, err := LoadValues(ctx, q, secret)
	if err != nil {
		return nil, err
	}
	return ConfigFrom(vals), nil
}

// ConfigFrom reads a Config from setting values.
func ConfigFrom(vals map[string]any) *Config {
	str := func(k string) string { s, _ := vals[k].(string); return s }
	num := func(k string) float64 {
		switch n := vals[k].(type) {
		case float64:
			return n
		case int64:
			return float64(n)
		}
		return 0
	}
	boolean := func(k string) bool { b, _ := vals[k].(bool); return b }
	c := &Config{
		Mode: str("POLICY_MODE"), OnError: str("POLICY_ON_ERROR"), LaunchCheck: boolean("POLICY_LAUNCH_CHECK"),
		RetentionDays: int64(num("POLICY_DECISION_RETENTION_DAYS")),
		OPA: OPAConfig{
			Host: str("OPA_HOST"), Port: int64(num("OPA_PORT")), SSL: boolean("OPA_SSL"), AuthType: str("OPA_AUTH_TYPE"),
			Token: str("OPA_AUTH_TOKEN"), ClientCert: str("OPA_AUTH_CLIENT_CERT"), ClientKey: str("OPA_AUTH_CLIENT_KEY"),
			CACert: str("OPA_AUTH_CA_CERT"), DefaultPath: str("OPA_DEFAULT_QUERY_PATH"), Timeout: num("OPA_REQUEST_TIMEOUT"),
			Retries: int64(num("OPA_REQUEST_RETRIES")), Headers: map[string]string{},
		},
	}
	if h, ok := vals["OPA_AUTH_CUSTOM_HEADERS"].(map[string]any); ok {
		for k, v := range h {
			c.OPA.Headers[k] = fmt.Sprint(v)
		}
	}
	if c.Mode == "" {
		c.Mode = ModeDisabled
	}
	return c
}

// ValidateSetting checks and normalizes a value for key.
func ValidateSetting(key string, v any) (any, error) {
	s, ok := SettingByKey(key)
	if !ok {
		return nil, fmt.Errorf("Unknown setting.")
	}
	if v == nil {
		return s.Default, nil
	}
	switch s.Type {
	case "choice":
		str, ok := v.(string)
		if ok {
			for _, c := range s.Choices {
				if c[0] == str {
					return str, nil
				}
			}
		}
		return nil, fmt.Errorf("\"%v\" is not a valid choice.", v)
	case "boolean":
		b, ok := v.(bool)
		if !ok {
			return nil, fmt.Errorf("Must be a valid boolean.")
		}
		return b, nil
	case "integer", "float":
		var f float64
		switch n := v.(type) {
		case float64:
			f = n
		case int64:
			f = float64(n)
		case int:
			f = float64(n)
		case json.Number:
			f, _ = n.Float64()
		default:
			return nil, fmt.Errorf("A valid number is required.")
		}
		if s.Type == "integer" && f != float64(int64(f)) {
			return nil, fmt.Errorf("A valid integer is required.")
		}
		if f < s.Min {
			return nil, fmt.Errorf("Ensure this value is greater than or equal to %v.", s.Min)
		}
		if s.Max != 0 && f > s.Max {
			return nil, fmt.Errorf("Ensure this value is less than or equal to %v.", s.Max)
		}
		if s.Type == "integer" {
			return int64(f), nil
		}
		return f, nil
	case "string", "text":
		str, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("Not a valid string.")
		}
		if key == "OPA_HOST" && (strings.HasPrefix(str, "http://") || strings.HasPrefix(str, "https://")) {
			return nil, fmt.Errorf("Enter only the hostname, without http:// or https://.")
		}
		if key == "OPA_DEFAULT_QUERY_PATH" {
			if err := ValidateQueryPath(str); err != nil {
				return nil, err
			}
		}
		return str, nil
	case "object":
		m, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("Expected a dictionary of items but got type \"%T\".", v)
		}
		for k, x := range m {
			if _, ok := x.(string); !ok {
				return nil, fmt.Errorf("The value of header %q must be a string.", k)
			}
		}
		return m, nil
	}
	return v, nil
}

// ValidateQueryPath checks an OPA package/rule path.
func ValidateQueryPath(p string) error {
	if p == "" {
		return nil
	}
	if strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") || strings.Contains(p, "//") {
		return fmt.Errorf("Enter the path as package/rule, without leading or trailing slashes.")
	}
	for _, r := range p {
		if !(r == '/' || r == '.' || r == '_' || r == '-' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return fmt.Errorf("The path may hold letters, digits, '_', '-', '.' and '/' only.")
		}
	}
	return nil
}

// WriteSetting stores a validated value inside tx. A secret is encrypted
// with the row id.
func WriteSetting(ctx context.Context, tx db.Querier, secret, key string, value any, actorID *int64) error {
	s, _ := SettingByKey(key)
	var id int64
	err := tx.QueryRow(ctx, `INSERT INTO ascender_policy_setting (key, value, modified, modified_by_id) VALUES ($1, 'null'::jsonb, now(), $2)
		ON CONFLICT (key) DO UPDATE SET modified = now(), modified_by_id = $2 RETURNING id`, key, actorID).Scan(&id)
	if err != nil {
		return err
	}
	stored := value
	if obj, ok := value.(map[string]any); ok && s != nil && s.Secret && len(obj) > 0 {
		// A secret object (the custom headers) is encrypted whole.
		b, err := json.Marshal(obj)
		if err != nil {
			return err
		}
		value = string(b)
	}
	if sv, ok := value.(string); ok && s != nil && s.Secret && sv != "" {
		pk := id
		enc, err := crypto.EncryptField(secret, "value", &pk, sv, false)
		if err != nil {
			return err
		}
		stored = enc
	}
	raw, err := json.Marshal(stored)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE ascender_policy_setting SET value = $2::jsonb WHERE id = $1`, id, raw)
	return err
}

// RedactSetting is a value as it is shown: a secret string set as
// $encrypted$ (empty when not), a secret object with each of its values
// as $encrypted$.
func RedactSetting(s Setting, v any) any {
	if !s.Secret {
		return v
	}
	if obj, ok := v.(map[string]any); ok {
		out := make(map[string]any, len(obj))
		for k := range obj {
			out[k] = "$encrypted$"
		}
		return out
	}
	if sv, ok := v.(string); ok && sv != "" {
		return "$encrypted$"
	}
	return ""
}

// KeepEncrypted gives a secret object sent back its stored values where
// it says $encrypted$; a key not stored keeps the text.
func KeepEncrypted(s Setting, v, stored any) any {
	obj, ok := v.(map[string]any)
	if !ok || !s.Secret {
		return v
	}
	old, _ := stored.(map[string]any)
	out := make(map[string]any, len(obj))
	for k, x := range obj {
		if x == "$encrypted$" {
			if sv, ok := old[k]; ok {
				x = sv
			}
		}
		out[k] = x
	}
	return out
}

// ResetSetting removes a stored value, so the default applies.
func ResetSetting(ctx context.Context, tx db.Querier, key string) error {
	_, err := tx.Exec(ctx, `DELETE FROM ascender_policy_setting WHERE key = $1`, key)
	return err
}
