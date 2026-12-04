package docker

import "testing"

func TestOwnerOf(t *testing.T) {
	cases := []struct {
		labels map[string]string
		want   string
	}{
		{map[string]string{LabelManaged: "true", LabelOwner: "gloss/ci", LabelScaleSet: "ci"}, "gloss/ci"},
		// pre-profile containers (live on bbb-invoices) map to the default profile
		{map[string]string{LabelManaged: "true", LabelScaleSet: "bbb-ci"}, "default/bbb-ci"},
		{map[string]string{LabelScaleSet: "bbb-ci"}, ""}, // not managed
		{map[string]string{"com.docker.compose.project": "medo"}, ""},
		{nil, ""},
	}
	for _, c := range cases {
		if got := ownerOf(c.labels); got != c.want {
			t.Errorf("ownerOf(%v) = %q, want %q", c.labels, got, c.want)
		}
	}
}
