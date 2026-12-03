package config

import "testing"

func TestValidateExecEnvName(t *testing.T) {
	for _, name := range []string{"CC", "CXX", "CGO_CPPFLAGS", "CGO_CXXFLAGS", "CGO_LDFLAGS", "CGO_ENABLED"} {
		if err := ValidateExecEnvName(name); err != nil {
			t.Errorf("%s refused: %v", name, err)
		}
	}
	for _, name := range []string{"", "PATH", "GOFLAGS", "GOTOOLCHAIN", "LD_PRELOAD", "cc", "CGO_", "CGO", "CCACHE", "CXXFLAGS", "XCC"} {
		if ValidateExecEnvName(name) == nil {
			t.Errorf("%q accepted", name)
		}
	}
}

func TestValidateReviewConfigRefusesBadExecEnv(t *testing.T) {
	if err := validateReviewConfig(&ReviewConfig{ExecEnv: map[string]string{"CGO_CPPFLAGS": "-I/x"}}); err != nil {
		t.Errorf("refused: %v", err)
	}
	for name, value := range map[string]string{"PATH": "/x", "CGO_CPPFLAGS": "a\nb", "CC": "a\x00b"} {
		if validateReviewConfig(&ReviewConfig{ExecEnv: map[string]string{name: value}}) == nil {
			t.Errorf("%s=%q accepted", name, value)
		}
	}
}
