package gazelle

import (
	"github.com/bazel-contrib/rules_jvm/java/gazelle/javaconfig"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/bazelbuild/bazel-gazelle/config"
	"github.com/bazelbuild/bazel-gazelle/label"
	"github.com/bazelbuild/bazel-gazelle/resolve"
)

func (jr *Resolver) resolveProviderClass(c *config.Config, pc *javaconfig.Config, class types.ClassName, ix *resolve.RuleIndex, from label.Label, isTestRule bool, preferences map[label.Label]struct{}) (label.Label, bool) {
	selected, err := jr.selectProviderImport(c, pc, class, ix, from, isTestRule, false, preferences)
	if err != nil {
		jr.lang.logger.Error().Err(err).Stringer("from", from).Msg("ambiguous JVM import")
		return label.NoLabel, true
	}
	if selected.Owner.Label == label.NoLabel {
		return label.NoLabel, false
	}
	results := []resolve.FindResult{selected.Owner}
	if pc.ResolveToJavaExports() {
		results = jr.tryResolvingToJavaExport(results, c.RepoName, from)
	}
	return simplifyLabel(c.RepoName, results[0].Label, from), false
}
