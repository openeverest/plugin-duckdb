package main

import "testing"

func TestMatchesDuckDBVersion(t *testing.T) {
	for _, test := range []struct {
		name     string
		output   string
		expected string
		match    bool
	}{
		{name: "release output", output: "v1.5.6 17abcdef", expected: "1.5.6", match: true},
		{name: "unprefixed", output: "1.5.6", expected: "v1.5.6", match: true},
		{name: "substring", output: "v11.5.6", expected: "1.5.6", match: false},
		{name: "empty", output: "", expected: "1.5.6", match: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if actual := matchesDuckDBVersion(test.output, test.expected); actual != test.match {
				t.Fatalf("matchesDuckDBVersion(%q, %q) = %v", test.output, test.expected, actual)
			}
		})
	}
}
