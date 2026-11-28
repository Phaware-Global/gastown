package doltport

import (
	"strings"
	"testing"
)

func TestForced(t *testing.T) {
	for _, tc := range []struct {
		value     string
		set       bool
		port      int // when usable
		malformed bool
	}{
		{value: ""},
		{value: "3308", set: true, port: 3308},
		{value: " 3308\n", set: true, port: 3308},
		{value: "65535", set: true, port: 65535},
		{value: "0", set: true, malformed: true},
		{value: "-1", set: true, malformed: true},
		{value: "65536", set: true, malformed: true},
		{value: "abc", set: true, malformed: true},
		{value: " ", set: true, malformed: true},
	} {
		t.Setenv(ForceEnv, tc.value)
		port, set := Forced()
		if tc.malformed {
			// Still forced, to a port nothing serves: never the town's.
			tc.port = unusable
		}
		if set != tc.set || port != tc.port {
			t.Errorf("%q: Forced = %d, %v; want %d, %v", tc.value, port, set, tc.port, tc.set)
		}
		err := Check()
		if (err != nil) != tc.malformed {
			t.Errorf("%q: Check = %v, want an error: %v", tc.value, err, tc.malformed)
		}
		if err != nil && !strings.Contains(err.Error(), ForceEnv) {
			t.Errorf("%q: Check = %v, want it to name %s", tc.value, err, ForceEnv)
		}
	}
}
