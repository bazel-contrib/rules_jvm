package gazelle

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/javaconfig"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/component"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/kotlin"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/maven"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/sorted_set"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/bazelbuild/bazel-gazelle/config"
	"github.com/bazelbuild/bazel-gazelle/label"
	"github.com/bazelbuild/bazel-gazelle/resolve"
	"github.com/bazelbuild/bazel-gazelle/rule"
	"github.com/bazelbuild/buildtools/build"
)

// Project to a local compiler for Kotlin friends and to the publication for other consumers.
func (jr *Resolver) projectImportProviders(c *config.Config, pc *javaconfig.Config, results []resolve.FindResult, from label.Label, friendPackages *sorted_set.SortedSet[types.PackageName], importedPackage types.PackageName) []resolve.FindResult {
	repoName := c.RepoName
	if friendPackages == nil {
		return jr.tryResolvingToJavaExport(results, repoName, from)
	}
	var projected []resolve.FindResult
	for _, result := range results {
		owner := normalizeLabelPreference(result.Label, repoName, from)
		key := owner.String()
		compiler, supported := jr.lang.kotlinAssociateLabel(owner)
		if jr.components == nil {
			supported = supported && friendPackages.Contains(importedPackage)
		}
		if supported && jr.components != nil {
			p, _ := jr.components.Provider(compiler)
			supported = slices.Contains(jr.kotlinFriendVisibility[compiler], label.New("", from.Pkg, "__pkg__")) &&
				crossPackageSiblingKotlinFriend(pc, configFor(c, compiler.Pkg))
			for _, pkg := range p.Packages() {
				if friendPackages.Contains(pkg) {
					supported = true
					break
				}
			}
		}
		// Package overlap is insufficient across modules. Use the same sibling
		// source-set filter as automatic associate selection before bypassing a
		// publication in favour of its compiler for standard test/fixture roots.
		if supported && isTestOrFixtureSourceSet(pc) {
			configs := c.Exts[languageName].(javaconfig.Configs)
			supported = kotlinFriendSourcesetsMatch(configs, pc, from.Pkg, compiler)
		}
		if owner.Repo == "" && jr.lang.kotlinLibraries[key] && jr.isProductionProvider(owner) && supported {
			projected = append(projected, result)
		} else {
			projected = append(projected, jr.tryResolvingToJavaExport([]resolve.FindResult{result}, repoName, from)...)
		}
	}
	return dedupeFindResults(projected, repoName, from)
}

func (jr *Resolver) isProductionProvider(owner label.Label) bool {
	if jr.components != nil {
		if p, found := jr.components.Provider(owner); found {
			return p.SourceSet() == productionSourceSet
		}
	}
	if record, found := jr.providerRules[owner]; found {
		return !ruleIsTestOnly(record.rule)
	}
	return true
}

func (jr *Resolver) projectProviders(results []resolve.FindResult, repoName string, from label.Label) []resolve.FindResult {
	from = normalizeLabelPreference(from, repoName, from)
	fromBoundary, fromContained := jr.components.BoundaryForMember(from)
	fromPreference := jr.forwardedAPIs[from]
	var fromPublications []label.Label
	if jr.inferredProviderDependencies != nil {
		fromPublications = jr.publicationsForProvider(from, true)
	}
	var projected []resolve.FindResult
	for _, result := range results {
		owner := normalizeLabelPreference(result.Label, repoName, from)
		boundary, contained := jr.publicBoundaryForProvider(owner)
		// API compilers must keep their own internal edges, and implementations
		// must depend on the API rather than on their own aggregate.
		if owner != from && boundary != from && (!fromContained || boundary != fromBoundary) {
			if preferred, found := jr.forwardedAPIs[owner]; found && preferred != from && preferred != fromPreference && (!fromContained || preferred != fromBoundary) {
				boundary, contained = preferred, true
			}
		}
		if contained && jr.isPublicBoundary(boundary) && boundary != from && (!fromContained || boundary != fromBoundary) && !slices.Contains(fromPublications, boundary) {
			result.Label = boundary
		}
		projected = append(projected, result)
	}
	return dedupeFindResults(projected, repoName, from)
}

func (jr *Resolver) publicBoundaryForProvider(lbl label.Label) (label.Label, bool) {
	if jr.isPublicBoundary(lbl) {
		return lbl, true
	}
	if jr.inferredProviderDependencies != nil {
		publications := jr.publicationsForProvider(lbl, true)
		if len(publications) == 1 {
			return publications[0], true
		}
		// Retained direct dependencies make other publications bundle subtree
		// members. Trusting them would keep those dependencies direct forever.
		if owner, found := jr.subtreeOwner(lbl); found && slices.Contains(publications, owner) {
			return owner, true
		}
		return label.NoLabel, false
	}
	// Dependency inference uses structural ownership before packaging is indexed.
	if boundary, found := jr.components.BoundaryForMember(lbl); found {
		return boundary, jr.isPublicBoundary(boundary)
	}
	return label.NoLabel, false
}

func (jr *Resolver) subtreeOwner(lbl label.Label) (label.Label, bool) {
	owner, found := jr.components.BoundaryForMember(lbl)
	if !found {
		return label.NoLabel, false
	}
	record, found := jr.providerRules[owner]
	return owner, found && isSubtreeExport(record.config, record.file, record.rule)
}

func (jr *Resolver) indexForwardedAPIs(edges []component.Edge) (map[label.Label]label.Label, error) {
	preferred := make(map[label.Label]label.Label)
	for _, edge := range edges {
		owners := []label.Label{edge.To}
		if jr.isPublicBoundary(edge.To) {
			for _, p := range jr.components.Registry().Providers() {
				if slices.Contains(jr.publicationsForProvider(p.Label(), true), edge.To) {
					owners = append(owners, p.Label())
				}
			}
		}
		for _, owner := range owners {
			if previous, found := preferred[owner]; found && previous != edge.From {
				return nil, fmt.Errorf("%s: %s has conflicting API forwarders %s and %s", javaconfig.JavaForwardAPI, owner, previous, edge.From)
			}
			preferred[owner] = edge.From
		}
	}
	return preferred, nil
}

func (jr *Resolver) publicationsForProvider(from label.Label, includeDependencies bool) []label.Label {
	if jr.providerPublications == nil {
		jr.providerPublications = make(map[bool]map[label.Label][]label.Label)
	}
	if jr.providerPublications[includeDependencies] == nil {
		jr.providerPublications[includeDependencies] = jr.indexProviderPublications(includeDependencies, false)
	}
	return jr.providerPublications[includeDependencies][from]
}

func (jr *Resolver) indexProviderPublications(includeDependencies, allowOpaqueDeployEnv bool) map[label.Label][]label.Label {
	publications := make(map[label.Label][]label.Label)
	// Index each publication once instead of walking back from every rule.
	for _, p := range jr.components.Registry().Providers() {
		publication := p.Label()
		if !jr.isPublicBoundary(publication) {
			continue
		}
		pending := []label.Label{publication}
		seen := make(map[label.Label]bool)
		var excluded []label.Label
		if includeDependencies {
			if record, found := jr.providerRules[publication]; found {
				if env := record.rule.Attr("deploy_env"); env != nil {
					if _, literal := env.(*build.ListExpr); !literal && !allowOpaqueDeployEnv {
						continue // The jar's contents depend on unevaluated exclusions.
					}
				}
				excluded = ruleLabelAttrs(record.rule, "deploy_env", publication)
			}
		}
		for len(pending) > 0 {
			current := pending[len(pending)-1]
			pending = pending[:len(pending)-1]
			if seen[current] {
				continue
			}
			if current != publication {
				record, found := jr.providerRules[current]
				if found && includeDependencies && ruleIsNeverlink(record.rule) {
					continue
				}
				if jr.isPublicBoundary(current) || (includeDependencies && current.Repo != "") || (found && stopsPublicationTraversal(record.rule, includeDependencies)) {
					excluded = append(excluded, current)
					continue
				}
			}
			seen[current] = true
			pending = append(pending, jr.publicationDependencies(current, includeDependencies)...)
		}
		// Maven packaging subtracts separately supplied runtime closures, even
		// when the same dependency is also reachable through a bundled path.
		removed := make(map[label.Label]bool)
		for includeDependencies && len(excluded) > 0 {
			current := excluded[len(excluded)-1]
			current = normalizeLabelPreference(current, jr.providerRules[publication].config.RepoName, publication)
			excluded = excluded[:len(excluded)-1]
			if removed[current] {
				continue
			}
			removed[current] = true
			excluded = append(excluded, jr.publicationDependencies(current, true)...)
		}
		for current := range seen {
			if !removed[current] {
				publications[current] = append(publications[current], publication)
			}
		}
	}
	return publications
}

func (jr *Resolver) publicationDependencies(current label.Label, includeDependencies bool) []label.Label {
	var deps []label.Label
	if includeDependencies {
		if record, found := jr.providerRules[current]; found && ruleIsNeverlink(record.rule) {
			return nil
		}
		deps = append(deps, jr.inferredProviderDependencies[current]...)
	}
	for _, edge := range jr.components.EdgesFrom(current) {
		switch edge.Kind {
		case component.Export, component.ReExport:
		case component.Dependency, component.Runtime, component.Containment:
			if !includeDependencies {
				continue
			}
		default:
			continue
		}
		deps = append(deps, edge.To)
	}
	return deps
}

func ruleIsNeverlink(r *rule.Rule) bool {
	value := r.Attr("neverlink")
	return value != nil && build.FormatString(value) != "False"
}

// Compiler-supplied stdlib jars do not create Maven dependency edges.
func (jr *Resolver) populateKotlinPublicationDeps(c *config.Config, pc *javaconfig.Config, r *rule.Rule, from label.Label) {
	from = normalizeLabelPreference(from, c.RepoName, from)
	if jr.components == nil || !jr.isPublicBoundary(from) {
		return
	}
	clearGeneratedKotlinRuntime(r)
	if jr.kotlinPublicationDeps == nil {
		jr.kotlinPublicationDeps = make(map[label.Label]string)
		// Unknown deployment exclusions may still leave Kotlin in the published jar.
		publications := jr.indexProviderPublications(true, true)
		for _, p := range jr.components.Registry().Providers() {
			attr := ""
			if p.DirectKotlinCompilation() || jr.providerCompilesKotlin(p.Label()) {
				attr = "runtime_deps"
			}
			for _, class := range p.PublicAPIClasses() {
				if kotlin.IsStdlib(class.PackageName()) || class.PackageName().Name == "kotlin.reflect" {
					attr = "exports"
					break
				}
			}
			if attr == "" {
				continue
			}
			for _, publication := range publications[p.Label()] {
				if jr.kotlinPublicationDeps[publication] != "exports" {
					jr.kotlinPublicationDeps[publication] = attr
				}
			}
		}
	}
	attr := jr.kotlinPublicationDeps[from]
	if attr == "" {
		return
	}
	stdlib := maven.LabelFromArtifact(pc.MavenRepositoryName(), "org.jetbrains.kotlin:kotlin-stdlib").String()
	if attr == "runtime_deps" {
		original := jr.providerRules[from].rule
		if hasUnconditionalLabel(r.Attr("exports"), stdlib) || (original != nil && hasKeptUnconditionalLabel(original.Attr("exports"), stdlib, keepsAttribute(original, "exports"))) {
			return
		}
	}
	if hasUnconditionalLabel(r.Attr(attr), stdlib) {
		return
	}
	if keepsAttribute(r, attr) {
		return
	}
	dependency := &build.StringExpr{Value: stdlib}
	if attr == "runtime_deps" {
		dependency.Comment().Suffix = []build.Comment{{Token: generatedKotlinRuntimeComment}}
	}
	expr := appendUnconditionalLabel(r.Attr(attr), dependency)
	r.DelAttr(attr)
	if attr == "runtime_deps" {
		r.SetAttr(attr, kotlinRuntimeValue{expr})
	} else {
		r.SetAttr(attr, expr)
	}
}

func (jr *Resolver) providerCompilesKotlin(lbl label.Label) bool {
	record, found := jr.providerRules[lbl]
	return found && ruleHasKotlinSources(record.rule)
}

const generatedKotlinRuntimeComment = "# gazelle:generated kotlin_stdlib"

// Runtime values already retain user input, including arbitrary select conditions.
type kotlinRuntimeValue struct{ expr build.Expr }

func (v kotlinRuntimeValue) BzlExpr() build.Expr         { return v.expr }
func (v kotlinRuntimeValue) Merge(build.Expr) build.Expr { return v.expr }

// Explicit runtime dependencies survive regeneration; generated ones follow sources.
func clearGeneratedKotlinRuntime(r *rule.Rule) {
	expr := r.Attr("runtime_deps")
	if expr == nil || keepsAttribute(r, "runtime_deps") {
		return
	}
	changed := false
	build.Walk(expr, func(node build.Expr, _ []build.Expr) {
		if list, ok := node.(*build.ListExpr); ok {
			list.List = slices.DeleteFunc(list.List, func(entry build.Expr) bool {
				remove := !rule.ShouldKeep(entry) && slices.ContainsFunc(entry.Comment().Suffix, func(comment build.Comment) bool {
					return comment.Token == generatedKotlinRuntimeComment
				})
				changed = changed || remove
				return remove
			})
		}
	})
	if changed {
		r.DelAttr("runtime_deps")
		if list, ok := expr.(*build.ListExpr); !ok || len(list.List) > 0 {
			r.SetAttr("runtime_deps", kotlinRuntimeValue{expr})
		}
	}
}

func appendUnconditionalLabel(expr build.Expr, dependency *build.StringExpr) build.Expr {
	switch value := expr.(type) {
	case *build.ListExpr:
		value.List = append(value.List, dependency)
		return value
	case *build.BinaryExpr:
		if value.Op == "+" {
			value.X = appendUnconditionalLabel(value.X, dependency)
			return value
		}
	}
	list := &build.ListExpr{List: []build.Expr{dependency}}
	if expr == nil {
		return list
	}
	return &build.BinaryExpr{X: list, Op: "+", Y: expr}
}

func hasUnconditionalLabel(expr build.Expr, dependency string) bool {
	switch expr := expr.(type) {
	case *build.ListExpr:
		return slices.ContainsFunc(expr.List, func(entry build.Expr) bool {
			value, ok := entry.(*build.StringExpr)
			return ok && value.Value == dependency
		})
	case *build.BinaryExpr:
		return expr.Op == "+" && (hasUnconditionalLabel(expr.X, dependency) || hasUnconditionalLabel(expr.Y, dependency))
	}
	return false
}

func keepsAttribute(r *rule.Rule, attr string) bool {
	comments := r.AttrComments(attr)
	return r.ShouldKeep() || (r.Attr(attr) != nil && rule.ShouldKeep(r.Attr(attr))) || (comments != nil && rule.ShouldKeep(&build.AssignExpr{Comments: *comments}))
}

func hasKeptUnconditionalLabel(expr build.Expr, dependency string, kept bool) bool {
	if expr == nil {
		return false
	}
	kept = kept || rule.ShouldKeep(expr)
	switch expr := expr.(type) {
	case *build.StringExpr:
		return kept && expr.Value == dependency
	case *build.ListExpr:
		return slices.ContainsFunc(expr.List, func(entry build.Expr) bool {
			return hasKeptUnconditionalLabel(entry, dependency, kept)
		})
	case *build.BinaryExpr:
		return expr.Op == "+" && (hasKeptUnconditionalLabel(expr.X, dependency, kept) || hasKeptUnconditionalLabel(expr.Y, dependency, kept))
	}
	return false
}

func stopsPublicationTraversal(r *rule.Rule, includeDependencies bool) bool {
	for _, tag := range r.AttrStrings("tags") {
		if tag == "no-maven" || tag == "maven:compile-only" || tag == "maven:compile_only" || (includeDependencies && strings.HasPrefix(tag, "maven_coordinates=")) {
			return true
		}
	}
	return false
}

func (jr *Resolver) isPublicBoundary(lbl label.Label) bool {
	if jr.components == nil {
		return false
	}
	p, found := jr.components.Provider(lbl)
	return found && kindSpecs[p.Kind()].roles&roleExport != 0
}

func (jr *Resolver) providerVisibility(from label.Label) *sorted_set.SortedSet[label.Label] {
	if jr.components == nil {
		return nil
	}
	boundary, contained := jr.components.BoundaryForMember(from)
	if !contained || !jr.isPublicBoundary(boundary) {
		return nil
	}
	// Direct consumers need access when no unique publication covers this provider.
	if preferred, found := jr.publicBoundaryForProvider(from); !found || preferred != boundary {
		return sorted_set.NewSortedSetFn([]label.Label{label.New("", "", "__subpackages__")}, sorted_set.LabelLess)
	}
	visibility := sorted_set.NewSortedSetFn([]label.Label{label.New("", boundary.Pkg, "__pkg__")}, sorted_set.LabelLess)
	for _, member := range jr.components.Members(boundary) {
		visibility.Add(label.New("", member.Pkg, "__pkg__"))
	}
	compiler, _ := jr.components.Provider(from)
	if compiler.DirectKotlinCompilation() {
		for _, visibilityLabel := range jr.kotlinFriendVisibility[from] {
			visibility.Add(visibilityLabel)
		}
		// Kotlin tests in the same JVM package access the compiler through associates.
		for _, pkg := range compiler.Packages() {
			for _, visibilityLabel := range jr.kotlinTestPackages[pkg] {
				c := jr.configs[visibilityLabel.Pkg]
				var configs javaconfig.Configs
				if c != nil {
					configs, _ = c.Exts[languageName].(javaconfig.Configs)
				}
				if !kotlinFriendSourcesetsMatch(configs, configFor(c, visibilityLabel.Pkg), visibilityLabel.Pkg, from) {
					continue
				}
				visibility.Add(visibilityLabel)
			}
		}
	}
	return visibility
}

func (jr *Resolver) excludePublicationArtifacts(pc *javaconfig.Config, publications []label.Label) *javaconfig.Config {
	var excluded []string
	for _, publication := range publications {
		record, found := jr.providerRules[publication]
		if !found {
			continue
		}
		coordinates, ok := literalMavenCoordinates(record.rule)
		if !ok {
			continue
		}
		parts := strings.Split(coordinates, ":")
		excluded = append(excluded, maven.LabelFromArtifact(pc.MavenRepositoryName(), strings.Join(parts[:2], ":")).String())
	}
	return pc.WithExcludedArtifacts(excluded)
}

func (jr *Resolver) configWithoutProviderArtifact(pc *javaconfig.Config, from label.Label) *javaconfig.Config {
	// Untagged transitive dependencies enter the jar without becoming members.
	return jr.excludePublicationArtifacts(pc, jr.publicationsForProvider(from, true))
}

func (jr *Resolver) providersForSourcesetRoot(configs javaconfig.Configs, root string) []label.Label {
	if jr.providersBySourcesetRoot == nil {
		jr.providersBySourcesetRoot = make(map[string][]label.Label)
		for lbl := range jr.providerRules {
			if cfg := configs[lbl.Pkg]; cfg != nil && cfg.SourcesetRoot() != "" {
				cleaned := path.Clean(cfg.SourcesetRoot())
				jr.providersBySourcesetRoot[cleaned] = append(jr.providersBySourcesetRoot[cleaned], lbl)
			}
		}
	}
	return jr.providersBySourcesetRoot[root]
}

// Friend test targets compile against their sibling main sources rather than
// the published Maven artefact, so exclude each friend publication's own
// coordinate before Maven resolution runs.
func (jr *Resolver) configWithoutFriendArtifacts(c *config.Config, pc *javaconfig.Config, ix *resolve.RuleIndex, r *rule.Rule, resolveInput types.ResolveInput, isTestRule bool, from label.Label) *javaconfig.Config {
	if jr.components == nil || !isTestOrFixtureRole(pc, r, isTestRule) {
		return pc
	}
	seen := make(map[label.Label]bool)
	var publications []label.Label
	addFriend := func(friend label.Label) {
		for _, pub := range jr.publicationsForProvider(friend, true) {
			if !seen[pub] {
				seen[pub] = true
				publications = append(publications, pub)
			}
		}
	}

	for _, attr := range []string{"associates", "kotlin_associates"} {
		for _, friend := range ruleLabelAttrs(r, attr, from) {
			addFriend(normalizeLabelPreference(friend, c.RepoName, from))
		}
	}

	configs, _ := c.Exts[languageName].(javaconfig.Configs)
	if pc != nil && pc.SourcesetRoot() != "" {
		root := path.Clean(pc.SourcesetRoot())
		if base := path.Base(root); base == "test" || base == "testFixtures" {
			mainRoot := path.Join(path.Dir(root), "main")
			for _, lbl := range jr.providersForSourcesetRoot(configs, mainRoot) {
				addFriend(lbl)
			}
		}
	} else if ix != nil && resolveInput.PackageNames != nil && ruleHasKotlinSources(r) {
		for _, pkg := range resolveInput.PackageNames.SortedSlice() {
			matches := ix.FindRulesByImportWithConfig(c, resolve.ImportSpec{
				Lang: languageName,
				Imp:  types.NewResolvableJavaPackage(pkg, false, false).String(),
			}, languageName)
			for _, match := range matches {
				lbl := normalizeLabelPreference(match.Label, c.RepoName, from)
				if lbl.Repo == "" && jr.lang.kotlinLibraries[lbl.String()] && jr.isProductionProvider(lbl) {
					addFriend(lbl)
				}
			}
		}
	}

	return jr.excludePublicationArtifacts(pc, publications)
}

// A selected public boundary replaces its covered generated dependency. Keep
// unrelated producer edges and explicit resolve directives as supplied.
func (jr *Resolver) setProviderLabelAttr(c *config.Config, pc *javaconfig.Config, r *rule.Rule, attr string, labels *sorted_set.SortedSet[label.Label], from label.Label, overrides map[label.Label]bool) {
	if jr.components == nil || !pc.ResolveToJavaExports() {
		if err := setLabelAttrIncludingExistingValues(r, attr, labels); err != nil {
			jr.lang.logger.Error().Err(err).Str("attr", attr).Stringer("from", from).Msg("invalid label in attribute")
			jr.lang.hasHadErrors = true
		}
		return
	}
	for _, raw := range r.AttrStrings(attr) {
		parsed, err := label.Parse(raw)
		if err != nil {
			jr.lang.logger.Error().Err(err).Str("attr", attr).Str("value", raw).Stringer("from", from).Msg("error converting implicit attribute to label")
			jr.lang.hasHadErrors = true
			return
		}
		labels.Add(simplifyLabel(c.RepoName, normalizeLabelPreference(parsed, c.RepoName, from), from))
	}
	var friendSourceLibraries []label.Label
	if attr == "deps" && ruleHasKotlinSources(r) && isTestOrFixtureRole(pc, r, ruleIsTestOnly(r) || isTestRuleKind(c, pc, r.Kind())) {
		labels, friendSourceLibraries = jr.useFriendSourceLibraries(r, labels, overrides, c.RepoName, from)
	}
	labels = jr.pruneCoveredProviderLabels(c, labels, from, overrides)
	// The source library preserves the friend's unmerged classpath. Other
	// publications may appear to cover it after Gazelle writes their deps.
	for _, source := range friendSourceLibraries {
		labels.Add(source)
	}
	setManagedLabelAttr(r, attr, labels)
}

func (jr *Resolver) pruneCoveredProviderLabels(c *config.Config, labels *sorted_set.SortedSet[label.Label], from label.Label, overrides map[label.Label]bool) *sorted_set.SortedSet[label.Label] {
	selected := make(map[label.Label]bool, labels.Len())
	for _, lbl := range labels.SortedSlice() {
		selected[normalizeLabelPreference(lbl, c.RepoName, from)] = true
	}
	return labels.Filter(func(lbl label.Label) bool {
		original := normalizeLabelPreference(lbl, c.RepoName, from)
		projected := jr.projectProviders([]resolve.FindResult{{Label: original}}, c.RepoName, from)[0].Label
		return overrides[original] || original == projected || !selected[projected]
	})
}

// Use the publication's original JavaInfo closure without its merged copy of
// the friend compiler's classes. Bazel retains resources and runtime inputs.
func (jr *Resolver) useFriendSourceLibraries(r *rule.Rule, deps *sorted_set.SortedSet[label.Label], overrides map[label.Label]bool, repoName string, from label.Label) (*sorted_set.SortedSet[label.Label], []label.Label) {
	friends := make(map[label.Label]bool)
	for _, attr := range []string{"associates", "kotlin_associates"} {
		for _, friend := range ruleLabelAttrs(r, attr, from) {
			friends[normalizeLabelPreference(friend, repoName, from)] = true
		}
	}
	// Compiler candidates are retained until associate selection can disambiguate
	// them. Any candidate that was not selected must respect its publication.
	projected := sorted_set.NewSortedSetFn([]label.Label{}, sorted_set.LabelLess)
	for _, dep := range deps.SortedSlice() {
		normalized := normalizeLabelPreference(dep, repoName, from)
		if !friends[normalized] && !overrides[normalized] {
			normalized = jr.projectProviders([]resolve.FindResult{{Label: normalized}}, repoName, from)[0].Label
		}
		projected.Add(simplifyLabel(repoName, normalized, from))
	}
	deps = projected

	var sources []label.Label
	for friend := range friends {
		publication, found := jr.publicBoundaryForProvider(friend)
		if !found || overrides[publication] {
			continue
		}
		// The source library includes this requester too; inserting it would
		// introduce a cycle within a shared main/fixture publication.
		if slices.Contains(jr.publicationsForProvider(normalizeLabelPreference(from, repoName, from), true), publication) {
			continue
		}
		record, found := jr.providerRules[publication]
		if !found {
			continue
		}
		source, supported := jr.nativeExportSourceLibrary(record, publication)
		if !supported {
			continue
		}
		deps = deps.Filter(func(dep label.Label) bool { return normalizeLabelPreference(dep, repoName, from) != publication })
		if !friends[source] {
			sources = append(sources, simplifyLabel(repoName, source, from))
		}
	}
	return deps, sources
}
