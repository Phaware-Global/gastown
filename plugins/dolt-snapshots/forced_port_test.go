package main

import "testing"

func TestForcedPortOutranksFlags(t *testing.T) {
	t.Setenv("GT_DOLT_PORT", "3307")
	t.Setenv("DOLT_HOST", "192.0.2.1")
	for value, want := range map[string]string{"4001": "4001", "nonsense": "1"} {
		t.Setenv("GT_DOLT_FORCE_PORT", value)
		if got := resolvePort("3307"); got != want {
			t.Errorf("resolvePort under %q = %s, want %s", value, got, want)
		}
		if got := resolveHost("192.0.2.1"); got != "127.0.0.1" {
			t.Errorf("resolveHost under %q = %s", value, got)
		}
	}
}
