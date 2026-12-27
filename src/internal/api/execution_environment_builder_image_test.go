package api

import "testing"

// A builder's image is named without a tag or digest, since the build
// appends the builder's own tag; a registry's port is not a tag.
func TestImageHasTag(t *testing.T) {
	for image, want := range map[string]bool{
		"quay.io/my-org/my-ee":                       false,
		"10.4.50.45:8080/cigamit/quicktest":          false,
		"localhost:5000/ee":                          false,
		"my-ee":                                      false,
		"quay.io/my-org/my-ee:v1":                    true,
		"10.4.50.45:8080/cigamit/quicktest:latest":   true,
		"quay.io/my-org/my-ee@sha256:" + sha256Zeros: true,
	} {
		if got := imageHasTag(image); got != want {
			t.Errorf("imageHasTag(%q) = %v, want %v", image, got, want)
		}
	}
}

const sha256Zeros = "0000000000000000000000000000000000000000000000000000000000000000"
