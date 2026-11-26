package config

import "testing"

func TestValidHostPort(t *testing.T) {
	cases := map[string]bool{
		"a:443": true, "a": false, ":443": false, "a:70000": false, "a:x": false, "a:0": false,
	}
	for in, want := range cases {
		if got := ValidHostPort(in); got != want {
			t.Errorf("ValidHostPort(%q) = %v, want %v", in, got, want)
		}
	}
}
