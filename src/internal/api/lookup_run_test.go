package api

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/ctrliq/ascender/internal/credplugins"
	"github.com/ctrliq/ascender/internal/settings"
)

// A lookup learns its job from the workload scope, and from the test views
// whether it is the tested lookup (whose value is thrown away) or one for a
// field of the tested credential (whose value the tested lookup uses).
func TestLookupRun(t *testing.T) {
	job := WithWorkloadScope(context.Background(), (&Server{}).NewWorkloadScope(42, 600))
	for _, c := range []struct {
		name string
		ctx  context.Context
		want credplugins.Env
	}{
		{"nothing", context.Background(), credplugins.Env{}},
		{"job", job, credplugins.Env{JobID: 42, JobTimeout: 600}},
		{"tested lookup", context.WithValue(context.Background(), lookupTestKey{}, testLookup), credplugins.Env{Test: true, TestDiscard: true}},
		{"tested credential's input", context.WithValue(context.Background(), lookupTestKey{}, testInputs), credplugins.Env{Test: true}},
	} {
		var env credplugins.Env
		lookupRun(c.ctx, &env)
		if env.JobID != c.want.JobID || env.JobTimeout != c.want.JobTimeout || env.Test != c.want.Test || env.TestDiscard != c.want.TestDiscard {
			t.Errorf("%s: got %+v, want %+v", c.name, env, c.want)
		}
	}
}

// The switches that let a lookup use the controller's own cloud identity
// reach the lookup from the settings, each its own, and are off unless set.
func TestLookupEnvIdentitySwitches(t *testing.T) {
	reg, err := settings.LoadRegistry()
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"AWS_SECRETS_MANAGER_ALLOW_DEFAULT_CREDENTIALS", "AZURE_KEYVAULT_ALLOW_MANAGED_IDENTITY"} {
		f, ok := reg.Field(key)
		if !ok || f.DefaultValue() != false || f.ReadOnly {
			t.Errorf("%s: registered %v, default %v, read-only %v", key, ok, f.DefaultValue(), ok && f.ReadOnly)
		}
	}
	for _, c := range []struct{ aws, azure bool }{{false, true}, {true, false}, {true, true}} {
		// A file's keys become read-only in the registry it was loaded
		// into: a fresh one each time.
		reg, err := settings.LoadRegistry()
		if err != nil {
			t.Fatal(err)
		}
		store := settings.NewStore(nil, reg, "")
		raw, _ := json.Marshal(map[string]bool{"AWS_SECRETS_MANAGER_ALLOW_DEFAULT_CREDENTIALS": c.aws, "AZURE_KEYVAULT_ALLOW_MANAGED_IDENTITY": c.azure})
		path := filepath.Join(t.TempDir(), "settings.json")
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if problems, err := store.LoadFile(path); err != nil || len(problems) != 0 {
			t.Fatalf("LoadFile: %v, %v", problems, err)
		}
		env := (&Server{Settings: store}).lookupEnv(context.Background(), false)
		if env.AllowAWSDefaultCredentials != c.aws || env.AllowAzureManagedIdentity != c.azure {
			t.Errorf("settings aws=%v azure=%v: lookup env aws=%v azure=%v", c.aws, c.azure, env.AllowAWSDefaultCredentials, env.AllowAzureManagedIdentity)
		}
	}
}
