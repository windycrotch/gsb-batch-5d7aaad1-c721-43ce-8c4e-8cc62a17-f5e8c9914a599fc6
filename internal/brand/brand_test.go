package brand

import "testing"

func TestNames(t *testing.T) {
	cases := map[string]string{
		Label("managed"):       "io.github.bigbadbyte.runbox.managed",
		LegacyLabel("managed"): "io.bbb.gha-scaleset.managed",
		Metric("runners"):      "runbox_runners",
		EnvPrefix + "TOKEN":    "RUNBOX_TOKEN",
	}
	for got, want := range cases {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
