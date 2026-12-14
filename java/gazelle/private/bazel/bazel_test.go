package bazel

import "testing"

func TestCleanupLabel(t *testing.T) {
	for input, want := range map[string]string{
		"":                     "",
		"AZ_az09":              "AZ_az09",
		"com.example:some-lib": "com_example_some_lib",
		"a:::b..c---":          "a_b_c_",
		"a_::_b":               "a___b",
		"é中":                   "_",
		"xé_y":                 "x__y",
		"a\xff\x00b":           "a_b",
	} {
		if got := CleanupLabel(input); got != want {
			t.Errorf("CleanupLabel(%q) = %q, want %q", input, got, want)
		}
	}
}
