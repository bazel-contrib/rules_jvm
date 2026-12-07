package gazelle

import (
	"strings"

	"github.com/bazelbuild/bazel-gazelle/rule"
	"github.com/rs/zerolog"
)

// warnOnDuplicateResolveDirectives logs a warning for every `# gazelle:resolve`
// directive in f that repeats the language and import of an earlier directive
// in the same file. Gazelle silently lets the last one win, which hides
// mistakes such as copy-pasted directives pointing at different labels.
//
// Directives in different files are not reported, as a subdirectory
// intentionally overrides directives it inherits from its parents.
func warnOnDuplicateResolveDirectives(logger zerolog.Logger, f *rule.File) {
	type key struct{ lang, imp string }
	seen := make(map[key]string)

	for _, d := range f.Directives {
		if d.Key != "resolve" {
			continue
		}
		fields := strings.Fields(d.Value)
		var k key
		var label string
		switch len(fields) {
		case 2:
			k, label = key{imp: fields[0]}, fields[1]
		case 3:
			k, label = key{lang: fields[0], imp: fields[1]}, fields[2]
		default:
			// Malformed; gazelle itself reports this.
			continue
		}

		if previous, ok := seen[k]; ok {
			if previous == label {
				logger.Warn().
					Str("file", f.Path).
					Str("import", k.imp).
					Str("label", label).
					Msg("duplicate gazelle:resolve directive; remove the redundant one")
			} else {
				logger.Warn().
					Str("file", f.Path).
					Str("import", k.imp).
					Str("ignored label", previous).
					Str("used label", label).
					Msg("conflicting gazelle:resolve directives for the same import; the last one takes precedence")
			}
		}
		seen[k] = label
	}
}
