package gazelle

import (
	"slices"
	"strings"

	"github.com/bazelbuild/bazel-gazelle/label"
	"github.com/bazelbuild/bazel-gazelle/resolve"
)

// Validate ownership before any JVM resolution mutates merged rules.
func (jr *Resolver) preflightProviders(ix *resolve.RuleIndex) {
	if jr.preflightDone {
		return
	}
	if jr.providersFailed {
		jr.preflightDone = true
		jr.lang.fatalMsg("JVM provider preflight failed")
		return
	}
	if jr.components == nil {
		return
	}
	jr.preflightDone = true
	var labels []label.Label
	for lbl := range jr.providerRules {
		labels = append(labels, lbl)
	}
	slices.SortFunc(labels, func(a, b label.Label) int { return strings.Compare(a.String(), b.String()) })
	failed := false
	for _, from := range labels {
		record := jr.providerRules[from]
		if record.imports == nil {
			continue
		}
		pc := configFor(record.config, from.Pkg)
		pc = jr.configWithoutProviderArtifact(pc, from)
		testonly := ruleIsTestOnly(record.rule) || isTestRuleKind(record.config, pc, record.rule.Kind())
		hasKotlinSources := ruleHasKotlinSources(record.rule)
		for _, attr := range []string{"deps", "exports"} {
			classes := record.imports.ImportedClasses
			if attr == "exports" {
				classes = record.imports.ExportedClassNames
			}
			preferences := record.preferences[attr]
			for _, class := range classes.SortedSlice() {
				if jr.implicitProviderClass(hasKotlinSources, from, attr, class) {
					continue
				}
				if _, found := findClassRuleWithOverride(record.config, class); found {
					continue
				}
				if _, found := resolve.FindRuleWithOverride(record.config, resolve.ImportSpec{Lang: languageName, Imp: class.PackageName().Name}, languageName); found {
					continue
				}
				isOwnPackage := record.imports.PackageNames != nil && record.imports.PackageNames.Contains(class.PackageName())
				if _, err := jr.selectProviderImport(record.config, pc, class, ix, from, testonly, isOwnPackage, preferences); err != nil {
					jr.lang.logger.Error().Err(err).Stringer("from", from).Msg("ambiguous JVM import")
					failed = true
				}
			}
		}
	}
	if failed {
		jr.lang.fatalMsg("JVM provider preflight failed")
	}
}
