package gazelle

import (
	"strings"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/javaconfig"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/candidates"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/java"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/kotlin"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/maven"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/bazelbuild/bazel-gazelle/config"
	"github.com/bazelbuild/bazel-gazelle/label"
	"github.com/bazelbuild/bazel-gazelle/resolve"
)

// Exact source declarations replace their published/generated aliases, as in
// the existing resolver. The selector arbitrates every retained owner before
// self suppression; enclosing-class and package evidence cannot pre-empt an
// exact match.
func (jr *Resolver) selectProviderImport(c *config.Config, pc *javaconfig.Config, class types.ClassName, ix *resolve.RuleIndex, from label.Label, testonly, ownPackage bool, preferences map[label.Label]struct{}) (candidates.Selection, error) {
	return jr.selectProviderImportWithMode(c, pc, class, ix, from, testonly, ownPackage, preferences, false)
}

// selectExactProviderImport resolves a class strictly against exact class
// declarations (local providers, rule index, or exact Maven class ownership)
// with no enclosing-class or whole-package fallback.
func (jr *Resolver) selectExactProviderImport(c *config.Config, pc *javaconfig.Config, class types.ClassName, ix *resolve.RuleIndex, from label.Label, testonly bool, preferences map[label.Label]struct{}) (candidates.Selection, error) {
	return jr.selectProviderImportWithMode(c, pc, class, ix, from, testonly, false, preferences, true)
}

func (jr *Resolver) selectProviderImportWithMode(c *config.Config, pc *javaconfig.Config, class types.ClassName, ix *resolve.RuleIndex, from label.Label, testonly, ownPackage bool, preferences map[label.Label]struct{}, exactOnly bool) (candidates.Selection, error) {
	var input []candidates.Candidate
	localOwners := make(map[label.Label]bool)
	addLocal := func(class types.ClassName, evidence candidates.Evidence) {
		if jr.components == nil {
			return
		}
		for _, p := range jr.components.Registry().ProvidersForClass(class) {
			if !testonly && p.SourceSet() != productionSourceSet {
				continue
			}
			localOwners[p.Label()] = true
			input = append(input, candidates.Candidate{Match: resolve.FindResult{Label: p.Label(), Embeds: jr.components.EmbedClosure(p.Label())}, Evidence: evidence})
		}
	}
	addLocal(class, candidates.Exact)
	if len(input) == 0 {
		matches := ix.FindRulesByImportWithConfig(c, resolve.ImportSpec{Lang: languageName, Imp: class.FullyQualifiedClassName()}, languageName)
		for _, match := range matches {
			input = append(input, candidates.Candidate{Match: match, Evidence: candidates.Exact})
		}
	}

	mavenResolver := jr.lang.mavenResolverFor(pc)
	nested := class.FullyQualifiedClassName() != class.FullyQualifiedOuterClassName()
	if len(input) == 0 && mavenResolver != nil && !java.IsStdlib(class.PackageName()) {
		// ResolveClass may have already fallen back to an enclosing class. Only
		// an exact lookup can establish stronger evidence for a nested import.
		if exact, ok := mavenResolver.(maven.ExactClassResolver); ok {
			owner, err := exact.ResolveExactClass(class, pc.ExcludedArtifacts(), pc.MavenRepositoryName())
			if err != nil {
				return candidates.Selection{}, err
			}
			if owner != label.NoLabel {
				input = append(input, candidates.Candidate{Match: resolve.FindResult{Label: owner}, Evidence: candidates.Exact})
			}
		} else if !nested {
			owner, err := mavenResolver.ResolveClass(class, pc.ExcludedArtifacts(), pc.MavenRepositoryName())
			if err != nil {
				return candidates.Selection{}, err
			}
			if owner != label.NoLabel {
				input = append(input, candidates.Candidate{Match: resolve.FindResult{Label: owner}, Evidence: candidates.Exact})
			}
		}
	}
	if enclosing := class.EnclosingClassNames(); !exactOnly && len(enclosing) > 0 {
		for _, outer := range enclosing {
			beforeLocal := len(input)
			addLocal(outer, candidates.EnclosingClass)
			if len(input) > beforeLocal {
				break
			}
		}
		// Source declarations replace aliases from generated and published jars.
		if len(input) == 0 {
			for _, outer := range enclosing {
				for _, match := range ix.FindRulesByImportWithConfig(c, resolve.ImportSpec{Lang: languageName, Imp: outer.FullyQualifiedClassName()}, languageName) {
					input = append(input, candidates.Candidate{Match: match, Evidence: candidates.EnclosingClass})
				}
				if len(input) > 0 {
					break
				}
			}
		}
		if len(input) == 0 && mavenResolver != nil && !java.IsStdlib(class.PackageName()) {
			owner, err := mavenResolver.ResolveClass(class, pc.ExcludedArtifacts(), pc.MavenRepositoryName())
			if err != nil {
				return candidates.Selection{}, err
			}
			if owner != label.NoLabel {
				input = append(input, candidates.Candidate{Match: resolve.FindResult{Label: owner}, Evidence: candidates.EnclosingClass})
			}
		}
	}

	if !exactOnly && len(input) == 0 && !java.IsStdlib(class.PackageName()) {
		pkg := class.PackageName()
		if pkg.Name == "com.google.devtools.build.runfiles" {
			if runfilesLabel, err := label.Parse("@bazel_tools//tools/java/runfiles"); err == nil {
				input = append(input, candidates.Candidate{Match: resolve.FindResult{Label: runfilesLabel}, Evidence: candidates.Package})
			}
		}
		if len(input) == 0 && mavenResolver != nil {
			owner, err := jr.resolveMavenWholePackageClass(pc, class)
			if err != nil {
				return candidates.Selection{}, err
			}
			if owner != label.NoLabel {
				input = append(input, candidates.Candidate{Match: resolve.FindResult{Label: owner}, Evidence: candidates.Package})
			}
		}
		if len(input) == 0 {
			for _, candidatePkg := range class.CandidatePackageNames() {
				if ownPackage && candidatePkg == pkg {
					continue
				}
				match, isLocalPkg, ok := jr.findSinglePackageProvider(c, pc, candidatePkg, ix, from, testonly)
				if !ok {
					continue
				}
				if isLocalPkg {
					localOwners[match.Label] = true
				}
				input = append(input, candidates.Candidate{Match: match, Evidence: candidates.Package})
				break
			}
		}
	}

	// Existing dependency hints disambiguate equivalent local source choices.
	// A self owner must still participate in ambiguity diagnosis.
	if len(input) > 1 {
		var labels []label.Label
		strongest := candidates.Package
		for _, candidate := range input {
			if candidate.Evidence < strongest {
				strongest = candidate.Evidence
			}
		}
		self := false
		allLocal := true
		for _, candidate := range input {
			if candidate.Evidence != strongest {
				continue
			}
			allLocal = allLocal && localOwners[candidate.Match.Label]
			labels = append(labels, candidate.Match.Label)
			self = self || candidate.Match.IsSelfImport(normalizeLabelPreference(from, c.RepoName, from))
		}
		if !self && allLocal {
			// Planned compiler edges outrank retained hints only for this class.
			facts := jr.providerFacts(from, c.RepoName)
			plannedLabels := collectLabelPreferences(facts.plannedDeps, c.RepoName, from)
			var planned []candidates.Candidate
			for _, candidate := range input {
				if _, found := plannedLabels[normalizeLabelPreference(candidate.Match.Label, c.RepoName, from)]; found && candidate.Evidence == strongest {
					planned = append(planned, candidate)
				}
			}
			if len(planned) > 0 {
				input = planned
			} else if preferred := jr.preferredExistingProviderCandidate(labels, preferences, c, pc, from); preferred != label.NoLabel {
				var retained []candidates.Candidate
				for _, candidate := range input {
					if normalizeLabelPreference(candidate.Match.Label, c.RepoName, from) == normalizeLabelPreference(preferred, c.RepoName, from) {
						retained = append(retained, candidate)
					}
				}
				input = retained
			}
		}
	}
	return candidates.Select(class.FullyQualifiedClassName(), input, c.RepoName, from)
}

// Compare dependency hints through publication labels without merging the
// distinct compiler owners that the selector must still arbitrate.
func (jr *Resolver) preferredExistingProviderCandidate(labels []label.Label, preferences map[label.Label]struct{}, c *config.Config, pc *javaconfig.Config, from label.Label) label.Label {
	preferredOwners := make(map[label.Label]struct{})
	for _, owner := range labels {
		dependencies := []resolve.FindResult{{Label: owner}}
		if jr.components != nil && pc != nil && pc.ResolveToJavaExports() {
			dependencies = append(dependencies, jr.projectProviders(dependencies, c.RepoName, from)...)
			for _, dependency := range dependencies {
				publication := normalizeLabelPreference(dependency.Label, c.RepoName, from)
				if record, found := jr.providerRules[publication]; found {
					if source, supported := jr.nativeExportSourceLibrary(record, publication); supported {
						dependencies = append(dependencies, resolve.FindResult{Label: source})
					}
				}
			}
		}
		for _, dependency := range dependencies {
			if _, preferred := preferences[normalizeLabelPreference(dependency.Label, c.RepoName, from)]; preferred {
				preferredOwners[normalizeLabelPreference(owner, c.RepoName, from)] = struct{}{}
			}
		}
	}
	return preferredExistingClassCandidate(labels, preferredOwners, c.RepoName, from)
}

func (jr *Resolver) findSinglePackageProvider(c *config.Config, pc *javaconfig.Config, pkg types.PackageName, ix *resolve.RuleIndex, from label.Label, testonly bool) (resolve.FindResult, bool, bool) {
	var pkgMatches []resolve.FindResult
	if jr.components != nil {
		for _, p := range jr.components.Registry().ProvidersForPackage(pkg) {
			if !testonly && p.SourceSet() != productionSourceSet {
				continue
			}
			if !pc.ResolveToJavaExports() && jr.isPublicBoundary(p.Label()) {
				continue
			}
			// Test-suite helpers only participate at exact-class evidence; a missing
			// class may be a top-level function in a production library, not a helper.
			if classifierFor(c).hasRole(p.Kind(), roleTestSuite) || (p.SourceSet() == supportSourceSet && strings.HasSuffix(p.Label().Name, "-test-lib")) {
				continue
			}
			pkgMatches = append(pkgMatches, resolve.FindResult{Label: p.Label(), Embeds: jr.components.EmbedClosure(p.Label())})
		}
	}
	isLocalPkg := len(pkgMatches) > 0
	if !isLocalPkg {
		spec := resolve.ImportSpec{Lang: languageName, Imp: types.NewResolvableJavaPackage(pkg, false, false).String()}
		for _, match := range ix.FindRulesByImportWithConfig(c, spec, languageName) {
			if !pc.ResolveToJavaExports() && jr.isPublicBoundary(match.Label) {
				continue
			}
			pkgMatches = append(pkgMatches, match)
		}
	}
	pkgMatches = dedupeFindResults(pkgMatches, c.RepoName, from)
	if pc.ResolveToJavaExports() && len(pkgMatches) > 1 {
		pkgMatches = jr.tryResolvingToJavaExport(pkgMatches, c.RepoName, from)
	}
	// Only fall back to a package owner when it resolves unambiguously to a
	// single target (e.g. Kotlin top-level functions). Split packages with an
	// undeclared symbol must not trigger a false ambiguity error.
	if len(pkgMatches) != 1 {
		return resolve.FindResult{}, false, false
	}
	return pkgMatches[0], isLocalPkg, true
}

func (jr *Resolver) implicitProviderClass(hasKotlinSources bool, from label.Label, attr string, class types.ClassName) bool {
	if hasKotlinSources && kotlin.IsStdlibClass(class) {
		return true
	}
	if attr != "exports" {
		return false
	}
	if jr.components != nil {
		if p, found := jr.components.Provider(from); found {
			for _, owner := range jr.components.Registry().ProvidersForClass(class) {
				if owner.Label() == p.Label() {
					return true
				}
			}
		}
	}
	return false
}
