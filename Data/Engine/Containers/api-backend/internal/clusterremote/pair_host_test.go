package clusterremote

import "testing"

func TestPairSystemSourceVerifier(t *testing.T) {
	for _, test := range []struct {
		output            string
		executable, valid bool
	}{
		{"256000000000 present\n", true, true},
		{"256000000000 missing\n", false, true},
		{"256000000000", false, false},
		{"256000000000 missing extra", false, false},
		{"0 present", false, false},
	} {
		system, err := parsePairSystem([]byte(test.output))
		if (err == nil) != test.valid || system.GitExecutable != test.executable || test.valid && system.DiskBytes != 256000000000 {
			t.Errorf("parse %q: %#v, %v", test.output, system, err)
		}
	}
}
