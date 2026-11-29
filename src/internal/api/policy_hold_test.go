package api

import (
	"context"
	"testing"
)

// A held creation saves workflow jobs as new, which the workflow manager
// does not start; a held context is also out of the launch check, which
// the relaunch runs itself once its variables are written.
func TestHeldCreation(t *testing.T) {
	ctx := context.Background()
	if got := createdStatus(ctx); got != "pending" {
		t.Fatalf("plain: %s", got)
	}
	held := withHeldCreation(withoutPolicyLaunchCheck(WithPolicyLaunchCheck(ctx)))
	if got := createdStatus(held); got != "new" {
		t.Fatalf("held: %s", got)
	}
	if policyLaunchChecked(held) {
		t.Fatal("held creation still launch-checked")
	}
	if !policyLaunchChecked(WithPolicyLaunchCheck(ctx)) {
		t.Fatal("launch check not marked")
	}
}
