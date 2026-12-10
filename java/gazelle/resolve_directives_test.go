package gazelle

import (
	"bytes"
	"strings"
	"testing"

	"github.com/bazelbuild/bazel-gazelle/rule"
	"github.com/rs/zerolog"
)

func TestWarnOnDuplicateResolveDirectives(t *testing.T) {
	for name, tc := range map[string]struct {
		build string
		want  []string
	}{
		"no duplicates": {
			build: "# gazelle:resolve java com.example.a @maven//:a\n# gazelle:resolve java com.example.b @maven//:b\n",
		},
		"conflicting labels": {
			build: "# gazelle:resolve java com.example @maven//:one\n# gazelle:resolve java com.example @maven//:two\n",
			want:  []string{"conflicting", "@maven//:one", "@maven//:two"},
		},
		"identical directives": {
			build: "# gazelle:resolve java com.example @maven//:one\n# gazelle:resolve java com.example @maven//:one\n",
			want:  []string{"duplicate", "@maven//:one"},
		},
		"different languages": {
			build: "# gazelle:resolve java com.example @maven//:one\n# gazelle:resolve proto com.example @maven//:two\n",
		},
		"language omitted": {
			build: "# gazelle:resolve com.example @maven//:one\n# gazelle:resolve com.example @maven//:two\n",
			want:  []string{"conflicting"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, err := rule.LoadData("BUILD.bazel", "", []byte(tc.build))
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			warnOnDuplicateResolveDirectives(zerolog.New(&out), f)

			got := out.String()
			if len(tc.want) == 0 && got != "" {
				t.Errorf("expected no warnings, got %s", got)
			}
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("expected warning to contain %q, got %s", w, got)
				}
			}
		})
	}
}
