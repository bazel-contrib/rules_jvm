package gazelle

import (
	"slices"
	"strings"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/javaconfig"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/java"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/sorted_set"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/bazelbuild/bazel-gazelle/config"
	"github.com/bazelbuild/bazel-gazelle/label"
	"github.com/bazelbuild/bazel-gazelle/resolve"
)

type providerPreflightTarget struct {
	from             label.Label
	record           providerRule
	pc               *javaconfig.Config
	testonly         bool
	hasKotlinSources bool
}

// Validate ownership before any JVM resolution mutates merged rules.
func (jr *Resolver) preflightProviders(c *config.Config, ix *resolve.RuleIndex) {
	if jr.preflightDone {
		return
	}
	jr.ensureProviders(c)
	jr.preflightDone = true
	if jr.providersFailed {
		jr.lang.fatalMsg("JVM provider preflight failed")
		return
	}
	if jr.components == nil {
		return
	}
	var labels []label.Label
	for lbl := range jr.providerRules {
		labels = append(labels, lbl)
	}
	slices.SortFunc(labels, func(a, b label.Label) int { return strings.Compare(a.String(), b.String()) })
	failed := false
	for _, from := range labels {
		if !jr.preflightProvider(ix, from, jr.providerRules[from]) {
			failed = true
		}
	}
	if failed {
		jr.lang.fatalMsg("JVM provider preflight failed")
	}
}

func (jr *Resolver) preflightProvider(ix *resolve.RuleIndex, from label.Label, record providerRule) bool {
	if record.imports == nil {
		return true
	}
	pc, testonly := jr.effectiveTargetConfig(record.config, ix, resolveTarget{
		rule:    record.rule,
		imports: *record.imports,
		from:    from,
	})
	if pc == nil {
		return true
	}
	target := providerPreflightTarget{
		from:             from,
		record:           record,
		pc:               pc,
		testonly:         testonly,
		hasKotlinSources: ruleHasKotlinSources(record.rule),
	}
	depsOK := target.preflightAttr(jr, ix, "deps", record.imports.ImportedClasses)
	exportsOK := target.preflightAttr(jr, ix, "exports", record.imports.ExportedClassNames)
	defaultDepsOK := target.preflightExactAttr(jr, ix, "deps", record.imports.DefaultImportSamePackageClasses)
	defaultExportsOK := target.preflightExactAttr(jr, ix, "exports", record.imports.DefaultImportSamePackageExportedClasses)
	return depsOK && exportsOK && defaultDepsOK && defaultExportsOK
}

func (t providerPreflightTarget) preflightExactAttr(
	jr *Resolver,
	ix *resolve.RuleIndex,
	attr string,
	classes *sorted_set.SortedSet[types.ClassName],
) bool {
	if classes == nil {
		return true
	}
	preferences := t.record.preferences[attr]
	ok := true
	for _, class := range classes.SortedSlice() {
		if jr.implicitProviderClass(t.hasKotlinSources, t.from, attr, class) {
			continue
		}
		if _, found := findClassRuleWithOverride(t.record.config, class); found {
			continue
		}
		if java.IsStdlib(class.PackageName()) {
			continue
		}
		if _, err := jr.selectExactProviderImport(t.record.config, t.pc, class, ix, t.from, t.testonly, preferences); err != nil {
			jr.lang.logger.Error().Err(err).Stringer("from", t.from).Msg("ambiguous JVM import")
			ok = false
		}
	}
	return ok
}

func (t providerPreflightTarget) preflightAttr(
	jr *Resolver,
	ix *resolve.RuleIndex,
	attr string,
	classes *sorted_set.SortedSet[types.ClassName],
) bool {
	preferences := t.record.preferences[attr]
	ok := true
	for _, class := range classes.SortedSlice() {
		if t.skipClass(jr, attr, class) {
			continue
		}
		isOwnPackage := t.record.imports.PackageNames != nil && t.record.imports.PackageNames.Contains(class.PackageName())
		if _, err := jr.selectProviderImport(t.record.config, t.pc, class, ix, t.from, t.testonly, isOwnPackage, preferences); err != nil {
			jr.lang.logger.Error().Err(err).Stringer("from", t.from).Msg("ambiguous JVM import")
			ok = false
		}
	}
	return ok
}

func (t providerPreflightTarget) skipClass(jr *Resolver, attr string, class types.ClassName) bool {
	if jr.implicitProviderClass(t.hasKotlinSources, t.from, attr, class) {
		return true
	}
	if _, found := findClassRuleWithOverride(t.record.config, class); found {
		return true
	}
	if _, found := findPackageRuleWithOverride(t.record.config, class); found {
		return true
	}
	return java.IsStdlib(class.PackageName())
}
