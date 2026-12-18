package gazelle

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/javaconfig"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/component"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/java"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/kotlin"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/maven"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/sorted_set"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/bazelbuild/bazel-gazelle/config"
	"github.com/bazelbuild/bazel-gazelle/label"
	"github.com/bazelbuild/bazel-gazelle/repo"
	"github.com/bazelbuild/bazel-gazelle/resolve"
	"github.com/bazelbuild/bazel-gazelle/rule"
	"github.com/bazelbuild/buildtools/build"
	lru "github.com/hashicorp/golang-lru"
)

const languageName = "java"

const javaExportResolverKey = "github.com/bazel-contrib/rules_jvm/java/gazelle.javaExportResolver"
const managedLoadsKey = "github.com/bazel-contrib/rules_jvm/java/gazelle.managedLoads"

type javaExportResolverService struct {
	resolver *Resolver
}

func installJavaExportResolver(c *config.Config, resolver *Resolver) {
	c.Exts[javaExportResolverKey] = &javaExportResolverService{resolver: resolver}
}

// RegisterManagedLoads records a language's LoadInfo declarations on c in
// language registration order so Java/Kotlin load contract checks mirror
// Gazelle's active LoadFixer table without hardcoding companion languages.
func RegisterManagedLoads(c *config.Config, loads []rule.LoadInfo) {
	if c == nil || len(loads) == 0 {
		return
	}
	if c.Exts == nil {
		c.Exts = make(map[string]interface{})
	}
	registered, _ := c.Exts[managedLoadsKey].(*[]rule.LoadInfo)
	if registered == nil {
		list := make([]rule.LoadInfo, 0, len(loads))
		registered = &list
		c.Exts[managedLoadsKey] = registered
	}
	for _, li := range loads {
		*registered = append(*registered, rule.LoadInfo{
			Name:    li.Name,
			Symbols: append([]string(nil), li.Symbols...),
		})
	}
}

func registeredManagedLoads(c *config.Config, lang *javaLang) []rule.LoadInfo {
	if c != nil && c.Exts != nil {
		if registered, ok := c.Exts[managedLoadsKey].(*[]rule.LoadInfo); ok && registered != nil && len(*registered) > 0 {
			return *registered
		}
	}
	if lang != nil {
		return lang.Loads()
	}
	return baseJavaLoads
}

// ResolveToJavaExport resolves candidates to the unique Java export boundary that covers them.
// It must be called during Gazelle's dependency resolution phase, after DoneGeneratingRules.
func ResolveToJavaExport(c *config.Config, candidates []resolve.FindResult, from label.Label) []resolve.FindResult {
	service, ok := c.Exts[javaExportResolverKey].(*javaExportResolverService)
	if !ok {
		return candidates
	}
	configs, ok := c.Exts[languageName].(javaconfig.Configs)
	if !ok {
		return candidates
	}
	packageConfig := configs[from.Pkg]
	if packageConfig == nil || !packageConfig.ResolveToJavaExports() {
		return candidates
	}
	service.resolver.ensureProviders(c)
	if service.resolver.providersFailed {
		service.resolver.lang.fatalMsg("JVM provider preflight failed")
	}
	return service.resolver.tryResolvingToJavaExport(candidates, c.RepoName, from)
}

// Resolver satisfies the resolve.Resolver interface. It's the
// language-specific resolver extension.
//
// See resolve.Resolver for more information.
type Resolver struct {
	obsoleteBuildFiles           map[string]*rule.File
	obsoleteBuildConfigs         map[string]*config.Config
	obsoleteBuildEmpty           map[string][]*rule.Rule
	preflightDone                bool
	components                   *component.Index
	providerRules                map[label.Label]providerRule
	forwardedAPIs                map[label.Label]label.Label
	providerPublications         map[bool]map[label.Label][]label.Label
	providersBySourcesetRoot     map[string][]label.Label
	kotlinPublicationDeps        map[label.Label]string
	kotlinModules                map[label.Label]kotlinModuleInfo
	kotlinModuleIterations       int
	kotlinConsumers              map[label.Label]providerRule
	loadFixerTables              map[loadFixerCacheKey]loadFixerTable
	inferredProviderDependencies map[label.Label][]label.Label
	kotlinTestPackages           map[types.PackageName][]label.Label
	kotlinFriendVisibility       map[label.Label][]label.Label
	lang                         *javaLang
	internalCache                *lru.Cache
	// configs provides a map from pkg to config. This allows us to use the config in
	// Embeds.
	configs         map[string]*config.Config
	additionalFiles []*rule.File
	providersFailed bool
}

func appendLabelOnce(labels []label.Label, candidate label.Label) []label.Label {
	for _, existing := range labels {
		if existing == candidate {
			return labels
		}
	}
	return append(labels, candidate)
}

func NewResolver(lang *javaLang) *Resolver {
	internalCache, err := lru.New(10000)
	if err != nil {
		lang.logger.Fatal().Err(err).Msg("error creating cache")
	}

	return &Resolver{
		lang:                   lang,
		kotlinTestPackages:     make(map[types.PackageName][]label.Label),
		kotlinFriendVisibility: make(map[label.Label][]label.Label),
		internalCache:          internalCache,
		configs:                make(map[string]*config.Config),
	}
}

func (*Resolver) Name() string {
	return languageName
}

func (jr *Resolver) Imports(c *config.Config, r *rule.Rule, f *rule.File) []resolve.ImportSpec {
	log := jr.lang.logger.With().Str("step", "Imports").Str("rel", f.Pkg).Str("rule", r.Name()).Logger()

	// Cache config for use in Embeds, which doesn't receive config in its interface
	jr.configs[f.Pkg] = c

	kinds := classifierFor(c)
	isProvider := kinds.hasRole(r.Kind(), roleJvmLibrary) || kinds.hasRole(r.Kind(), roleTestSuite)
	lbl := label.New("", f.Pkg, r.Name())
	// Explicit friendship is independent of source-set layout and JVM package.
	// Capture it before resolution mutates associates; unkept inferred friends
	// must still pass the automatic source-set checks.
	kept, _ := keptKotlinAssociates(r)
	for _, raw := range slices.Concat(kept, r.AttrStrings("kotlin_associates")) {
		friend, err := label.Parse(raw)
		if err != nil {
			continue
		}
		friend = normalizeLabelPreference(friend, c.RepoName, lbl)
		jr.kotlinFriendVisibility[friend] = appendLabelOnce(jr.kotlinFriendVisibility[friend], label.New("", f.Pkg, "__pkg__"))
	}
	if isProvider {
		jr.recordProviderRule(c, r, f)
	}
	pc := configFor(c, f.Pkg)
	var consumerFacts generatedProviderFacts
	isKotlinConsumer := !isProvider && (ruleHasKotlinSources(r) || r.Attr("associates") != nil || r.Attr("kotlin_associates") != nil || r.Attr("module_name") != nil)
	if isProvider {
		consumerFacts = jr.providerRules[lbl].facts
	} else if isKotlinConsumer {
		consumerFacts = jr.extractRuleFacts(c, r, f)
	}
	if isTestOrFixtureRole(pc, r, ruleIsTestOnly(r) || isTestRuleKind(c, pc, r.Kind())) && ruleHasKotlinSources(r) {
		if packages, ok := r.PrivateAttr(packagesKey).([]types.ResolvableJavaPackage); ok {
			for _, pkg := range packages {
				name := pkg.PackageName()
				jr.kotlinTestPackages[name] = appendLabelOnce(jr.kotlinTestPackages[name], label.New("", f.Pkg, "__pkg__"))
			}
		}
		if packages, ok := r.PrivateAttr(testPackagesKey).([]types.PackageName); ok {
			for _, name := range packages {
				jr.kotlinTestPackages[name] = appendLabelOnce(jr.kotlinTestPackages[name], label.New("", f.Pkg, "__pkg__"))
			}
		}
		for _, source := range consumerFacts.sources {
			pkg := source.PackageName()
			jr.kotlinTestPackages[pkg] = appendLabelOnce(jr.kotlinTestPackages[pkg], label.New("", f.Pkg, "__pkg__"))
		}
	}
	if !isProvider {
		if isKotlinConsumer {
			if jr.kotlinConsumers == nil {
				jr.kotlinConsumers = make(map[label.Label]providerRule)
			}
			preferences := make(map[string]map[label.Label]struct{}, 2)
			for _, attr := range []string{"deps", "exports"} {
				preferences[attr] = collectExistingLabelPreferences(r, attr, c.RepoName, lbl)
			}
			record := providerRule{
				rule:        r,
				file:        f,
				config:      c,
				facts:       consumerFacts,
				preferences: preferences,
			}
			if input, found := r.PrivateAttr(providerImportsKey).(types.ResolveInput); found {
				record.imports = &input
			}
			jr.kotlinConsumers[lbl] = record
		}
		return nil
	}

	var out []resolve.ImportSpec
	if pkgs := r.PrivateAttr(packagesKey); pkgs != nil {
		for _, pkg := range pkgs.([]types.ResolvableJavaPackage) {
			out = append(out, resolve.ImportSpec{Lang: languageName, Imp: pkg.String()})
		}
	}
	// NOTE: We intentionally do NOT register classes in Gazelle's global RuleIndex.
	// Class-level resolution uses a lazy, per-package index built only when needed
	// (when package-level resolution is ambiguous due to split packages).
	// This keeps the global index small and fast.

	log.Debug().Str("out", fmt.Sprintf("%#v", out)).Str("label", lbl.String()).Msg("return")
	return out
}

func (jr *Resolver) Embeds(r *rule.Rule, from label.Label) []label.Label {
	embedStrings := r.AttrStrings("embed")
	if classifierFor(jr.configs[from.Pkg]).hasRole(r.Kind(), roleProto) {
		embedStrings = append(embedStrings, r.AttrString("proto"))
	}

	embedLabels := make([]label.Label, 0, len(embedStrings))
	for _, s := range embedStrings {
		l, err := label.Parse(s)
		if err != nil {
			continue
		}
		l = l.Abs(from.Repo, from.Pkg)
		embedLabels = append(embedLabels, l)
	}
	return embedLabels
}

func (jr *Resolver) Resolve(c *config.Config, ix *resolve.RuleIndex, rc *repo.RemoteCache, r *rule.Rule, imports interface{}, from label.Label) {
	if r.Kind() == "alias" {
		return
	}
	jr.ensureProviders(c)
	jr.preflightProviders(c, ix)
	resolveInput := imports.(types.ResolveInput)

	packageConfig, isTestRule := jr.effectiveTargetConfig(c, ix, resolveTarget{
		rule:    r,
		imports: resolveInput,
		from:    from,
	})
	if packageConfig == nil {
		jr.lang.logger.Fatal().Msg("failed retrieving package config")
	}

	// Bundled declarations are accessed through their publication; other providers need direct access.
	if packageConfig.ResolveToJavaExports() && isJvmLibrary(c, r.Kind()) {
		visibility := jr.providerVisibility(normalizeLabelPreference(from, c.RepoName, from))
		if visibility != nil {
			var asStrings []string
			for _, vis := range visibility.SortedSlice() {
				asStrings = append(asStrings, vis.String())
			}
			// The rule attr replacement code is buggy, because while in `rule.SetAttr` we can replace the RHS of the expression, attr.val is always unchanged. I suspect it has to do with pointer magic.
			// Fixed in https://github.com/bazel-contrib/bazel-gazelle/issues/2045
			r.DelAttr("visibility")
			r.SetAttr("visibility", asStrings)
		}
	}

	depsOverrides := jr.populateAttrWithDefaultImports(c, packageConfig, r, "deps", resolveInput.ImportedPackageNames, resolveInput.ImportedClasses, resolveInput.DefaultImportSamePackageClasses, ix, isTestRule, from, resolveInput.PackageNames)
	jr.populateAttrWithDefaultImports(c, packageConfig, r, "exports", resolveInput.ExportedPackageNames, resolveInput.ExportedClassNames, resolveInput.DefaultImportSamePackageExportedClasses, ix, isTestRule, from, resolveInput.PackageNames)
	if record, found := jr.providerRules[label.New("", from.Pkg, from.Name)]; found && jr.components != nil && classifierFor(c).hasRole(r.Kind(), roleExport) && isSubtreeExport(c, record.file, record.rule) {
		members := sorted_set.NewSortedSetFn([]label.Label{}, sorted_set.LabelLess)
		for _, member := range jr.components.Members(from) {
			if _, found := jr.providerRules[member]; found {
				members.Add(simplifyLabel(c.RepoName, member, from))
			}
		}
		if err := setLabelAttrIncludingExistingValues(r, "exports", members); err != nil {
			jr.lang.logger.Error().Err(err).Stringer("from", from).Msg("invalid label in exports")
			jr.lang.hasHadErrors = true
		}
	}
	if jr.components != nil && jr.isPublicBoundary(normalizeLabelPreference(from, c.RepoName, from)) {
		reexports := sorted_set.NewSortedSetFn([]label.Label{}, sorted_set.LabelLess)
		for _, edge := range jr.components.EdgesFrom(from) {
			if edge.Kind == component.ReExport {
				reexports.Add(simplifyLabel(c.RepoName, edge.To, from))
			}
		}
		if err := setLabelAttrIncludingExistingValues(r, "exports", reexports); err != nil {
			jr.lang.logger.Error().Err(err).Stringer("from", from).Msg("invalid label in exports")
			jr.lang.hasHadErrors = true
		}
	}
	jr.populateKotlinPublicationDeps(c, packageConfig, r, from)
	if ruleHasKotlinSources(r) {
		jr.addMavenCompileCompanions(c, packageConfig, r, resolveInput, from)
	}
	if isKotlinLibrary(c, r.Kind()) {
		if err := ensureKotlinExportsAreCompileDeps(c, r, from); err != nil {
			jr.lang.logger.Error().Err(err).Stringer("from", from).Msg("invalid Kotlin compile dependency label")
			jr.lang.hasHadErrors = true
		}
	}

	jr.populateAssociatesAttr(c, ix, resolveInput, r, isTestRule, from)
	if isTestOrFixtureRole(packageConfig, r, isTestRule) && ruleHasKotlinSources(r) {
		jr.setProviderLabelAttr(c, packageConfig, r, "deps", sorted_set.NewSortedSetFn([]label.Label{}, sorted_set.LabelLess), from, depsOverrides)
	}

	jr.populatePluginsAttr(c, ix, resolveInput, packageConfig, from, isTestRule, r)
	excludeKotlinAssociatesFromDeps(c, r, from)
}

func (jr *Resolver) configWithoutPublishedArtifact(pc *javaconfig.Config, from label.Label) *javaconfig.Config {
	if jr.components == nil {
		return pc
	}
	return jr.configWithoutProviderArtifact(pc, label.New("", from.Pkg, from.Name))
}

type resolveTarget struct {
	rule    *rule.Rule
	imports types.ResolveInput
	from    label.Label
}

func (jr *Resolver) effectiveTargetConfig(
	c *config.Config,
	ix *resolve.RuleIndex,
	target resolveTarget,
) (*javaconfig.Config, bool) {
	pc := configFor(c, target.from.Pkg)
	if pc == nil {
		return nil, false
	}
	isTestRule := ruleIsTestOnly(target.rule) || isTestRuleKind(c, pc, target.rule.Kind())
	pc = jr.configWithoutPublishedArtifact(pc, target.from)
	pc = jr.configWithoutFriendArtifacts(c, pc, ix, target.rule, target.imports, isTestRule, target.from)
	return pc, isTestRule
}

func isTestRuleKind(c *config.Config, packageConfig *javaconfig.Config, kind string) bool {
	return classifierFor(c).isTestRule(packageConfig, kind)
}

// addMavenCompileCompanions puts the same-package dependency companions of a
// selected Maven artifact on a Kotlin rule's direct compile classpath. It runs
// after normal resolution so directives, workspace targets, and exact class
// ownership still choose the root; the Maven graph can only supplement a root
// that normal resolution actually selected.
func (jr *Resolver) addMavenCompileCompanions(c *config.Config, pc *javaconfig.Config, r *rule.Rule, resolveInput types.ResolveInput, from label.Label) {
	compileResolver, ok := jr.lang.mavenResolverFor(pc).(maven.CompileResolver)
	if !ok {
		return
	}

	packages := make(map[types.PackageName]struct{})
	for _, packageSet := range []*sorted_set.SortedSet[types.PackageName]{
		resolveInput.ImportedPackageNames,
		resolveInput.ExportedPackageNames,
	} {
		if packageSet == nil {
			continue
		}
		for _, pkg := range packageSet.SortedSlice() {
			packages[pkg] = struct{}{}
		}
	}
	for _, classSet := range []*sorted_set.SortedSet[types.ClassName]{
		resolveInput.ImportedClasses,
		resolveInput.ExportedClassNames,
	} {
		if classSet == nil {
			continue
		}
		for _, className := range classSet.SortedSlice() {
			packages[className.PackageName()] = struct{}{}
		}
	}

	deps := sorted_set.NewSortedSetFn([]label.Label{}, sorted_set.LabelLess)
	selected := make([]label.Label, 0, len(r.AttrStrings("deps"))+len(r.AttrStrings("exports")))
	for _, attrName := range []string{"deps", "exports"} {
		for _, raw := range r.AttrStrings(attrName) {
			parsed, err := label.Parse(raw)
			if err != nil {
				jr.lang.logger.Error().Err(err).Str("attr", attrName).Str("value", raw).Stringer("from", from).Msg("error converting Kotlin attribute to label")
				jr.lang.hasHadErrors = true
				return
			}
			selected = append(selected, parsed.Abs(from.Repo, from.Pkg))
			if attrName == "deps" {
				normalized := normalizeLabelPreference(parsed, c.RepoName, from)
				deps.Add(simplifyLabel(c.RepoName, normalized, from))
			}
		}
	}
	if len(selected) == 0 {
		return
	}

	sortedPackages := slices.Collect(maps.Keys(packages))
	slices.SortFunc(sortedPackages, func(a, b types.PackageName) int { return cmp.Compare(a.Name, b.Name) })
	for _, pkg := range sortedPackages {
		for _, companion := range compileResolver.CompileCompanions(pkg, selected, pc.ExcludedArtifacts(), pc.MavenRepositoryName()) {
			deps.Add(simplifyLabel(c.RepoName, companion, from))
		}
	}
	setManagedLabelAttr(r, "deps", deps)
}

// ensureKotlinExportsAreCompileDeps puts every exported library on this target's own
// compile classpath. rules_kotlin propagates exports to consumers but deliberately builds
// a kt_jvm_library's compile classpath from deps and associates only.
//
// This runs before associates normalization so a same-module Kotlin dependency may still
// move from deps to associates, which supplies the same compile edge without listing the
// target in both attributes.
func ensureKotlinExportsAreCompileDeps(c *config.Config, r *rule.Rule, from label.Label) error {
	if len(r.AttrStrings("exports")) == 0 || (classifierFor(c).hasRole(r.Kind(), roleExport) && ruleHasNoSources(r)) {
		return nil
	}

	compileDeps := sorted_set.NewSortedSetFn([]label.Label{}, sorted_set.LabelLess)
	for _, attrName := range []string{"deps", "exports"} {
		for _, raw := range r.AttrStrings(attrName) {
			parsed, err := label.Parse(raw)
			if err != nil {
				return fmt.Errorf("error converting Kotlin %s %q to label: %w", attrName, raw, err)
			}
			normalized := normalizeLabelPreference(parsed, c.RepoName, from)
			compileDeps.Add(simplifyLabel(c.RepoName, normalized, from))
		}
	}
	setManagedLabelAttr(r, "deps", compileDeps)
	return nil
}

func excludeDeps(c *config.Config, r *rule.Rule, from label.Label, excluded map[label.Label]struct{}) {
	deps := r.AttrStrings("deps")
	if len(excluded) == 0 || len(deps) == 0 {
		return
	}
	var kept []string
	for _, dep := range deps {
		parsed, err := label.Parse(dep)
		if err != nil {
			kept = append(kept, dep)
			continue
		}
		if _, remove := excluded[normalizeLabelPreference(parsed, c.RepoName, from)]; !remove {
			kept = append(kept, dep)
		}
	}
	if len(kept) != len(deps) {
		replaceStringListAttr(r, "deps", kept)
	}
}

// replaceStringListAttr clears the destination AST before setting a managed list.
// Gazelle's rule.SetAttr updates AttrStrings but may leave the old expression in place.
func replaceStringListAttr(r *rule.Rule, attrName string, values []string) {
	r.DelAttr(attrName)
	if len(values) > 0 {
		r.SetAttr(attrName, values)
	}
}

// Inspect the literal list directly to avoid copying srcs for each query.
func ruleHasKotlinSources(r *rule.Rule) bool {
	srcs, _ := r.Attr("srcs").(*build.ListExpr)
	if srcs == nil {
		return false
	}
	for _, expr := range srcs.List {
		if src, ok := expr.(*build.StringExpr); ok && strings.HasSuffix(src.Value, ".kt") {
			return true
		}
	}
	return false
}

func ruleHasNoSources(r *rule.Rule) bool {
	switch srcs := r.Attr("srcs").(type) {
	case nil:
		return true
	case *build.ListExpr:
		return len(srcs.List) == 0
	default:
		return false
	}
}

// ruleIsTestOnly reports whether the rule sets `testonly = True`. Older Gazelle
// releases stored `SetAttr("testonly", true)` as `*build.LiteralExpr{Token:"True"}`;
// current releases store it as `*build.Ident{Name:"True"}`. Accept either shape so
// downstream logic (isTestRule) works across Gazelle versions.
func ruleIsTestOnly(r *rule.Rule) bool {
	testonly, _ := ruleTestOnlyValue(r)
	return testonly
}

func ruleTestOnlyValue(r *rule.Rule) (testonly, known bool) {
	switch value := r.Attr("testonly").(type) {
	case nil:
		return false, true
	case *build.Ident:
		return value.Name == "True", value.Name == "True" || value.Name == "False"
	case *build.LiteralExpr:
		return value.Token == "True", value.Token == "True" || value.Token == "False"
	}
	return false, false
}

// resolveKotlinReflectionFunctionClass handles Kotlin reflection function types
// synthesized by the compiler. kotlin-reflect provides these built-ins without
// corresponding class entries for Maven's exact-class index.
func resolveKotlinReflectionFunctionClass(pc *javaconfig.Config, className types.ClassName) label.Label {
	if !kotlin.IsReflectFunctionClass(className) {
		return label.NoLabel
	}
	return maven.LabelFromArtifact(pc.MavenRepositoryName(), "org.jetbrains.kotlin:kotlin-reflect")
}

// resolveMavenWholePackageClass is the last class-level fallback after exact
// Maven ownership and workspace/CrossResolver ownership have both missed.
// It lets compact whole-package Maven index entries participate without
// overriding a class that the current workspace defines.
func (jr *Resolver) resolveMavenWholePackageClass(pc *javaconfig.Config, className types.ClassName) (label.Label, error) {
	if l := resolveKotlinReflectionFunctionClass(pc, className); l != label.NoLabel {
		return l, nil
	}

	mavenResolver := jr.lang.mavenResolverFor(pc)
	excludedArtifacts := pc.ExcludedArtifacts()
	mavenRepositoryName := pc.MavenRepositoryName()
	packageName := className.PackageName()
	l, err := mavenResolver.Resolve(packageName, excludedArtifacts, mavenRepositoryName)
	if err == nil {
		return l, nil
	}
	if !isMavenPackageMissOrAmbiguity(err) {
		return label.NoLabel, err
	}

	seen := map[string]struct{}{packageName.Name: {}}
	parts := strings.Split(className.FullyQualifiedClassName(), ".")
	for i := len(parts) - 1; i > 0; i-- {
		candidateName := strings.Join(parts[:i], ".")
		if _, ok := seen[candidateName]; ok {
			continue
		}
		seen[candidateName] = struct{}{}
		candidatePackage := types.NewPackageName(candidateName)
		l, err = mavenResolver.Resolve(candidatePackage, excludedArtifacts, mavenRepositoryName)
		if err == nil {
			return l, nil
		}
		if !isMavenPackageMissOrAmbiguity(err) {
			return label.NoLabel, err
		}
	}
	return label.NoLabel, nil
}

func isMavenPackageMissOrAmbiguity(err error) bool {
	var noExternal *maven.NoExternalImportsError
	var multipleExternal *maven.MultipleExternalImportsError
	return errors.As(err, &noExternal) || errors.As(err, &multipleExternal)
}

func findClassRuleWithOverride(c *config.Config, className types.ClassName) (label.Label, bool) {
	exactName := className.FullyQualifiedClassName()
	importSpec := resolve.ImportSpec{Lang: languageName, Imp: exactName}
	if ol, found := resolve.FindRuleWithOverride(c, importSpec, languageName); found {
		return ol, true
	}

	for _, enclosing := range className.EnclosingClassNames() {
		importSpec.Imp = enclosing.FullyQualifiedClassName()
		if ol, found := resolve.FindRuleWithOverride(c, importSpec, languageName); found {
			return ol, true
		}
	}
	return label.NoLabel, false
}

func findPackageRuleWithOverride(c *config.Config, className types.ClassName) (label.Label, bool) {
	for _, pkg := range className.CandidatePackageNames() {
		if ol, found := resolve.FindRuleWithOverride(c, resolve.ImportSpec{Lang: languageName, Imp: pkg.Name}, languageName); found {
			return ol, true
		}
	}
	return label.NoLabel, false
}

func (jr *Resolver) populateAttr(c *config.Config, pc *javaconfig.Config, r *rule.Rule, attrName string, requiredPackageNames *sorted_set.SortedSet[types.PackageName], importedClasses *sorted_set.SortedSet[types.ClassName], ix *resolve.RuleIndex, isTestRule bool, from label.Label, ownPackageNames *sorted_set.SortedSet[types.PackageName]) map[label.Label]bool {
	return jr.populateAttrWithDefaultImports(c, pc, r, attrName, requiredPackageNames, importedClasses, nil, ix, isTestRule, from, ownPackageNames)
}

func (jr *Resolver) populateAttrWithDefaultImports(c *config.Config, pc *javaconfig.Config, r *rule.Rule, attrName string, requiredPackageNames *sorted_set.SortedSet[types.PackageName], importedClasses *sorted_set.SortedSet[types.ClassName], defaultImportSamePackageClasses *sorted_set.SortedSet[types.ClassName], ix *resolve.RuleIndex, isTestRule bool, from label.Label, ownPackageNames *sorted_set.SortedSet[types.PackageName]) map[label.Label]bool {
	hasKotlinSources := ruleHasKotlinSources(r)
	friendPackages := ownPackageNames
	if !isTestOrFixtureRole(pc, r, isTestRule) || !hasKotlinSources {
		friendPackages = nil
	}
	labels := sorted_set.NewSortedSetFn[label.Label]([]label.Label{}, sorted_set.LabelLess)
	overrides := make(map[label.Label]bool)
	addOverride := func(lbl label.Label) {
		labels.Add(simplifyLabel(c.RepoName, lbl, from))
		overrides[normalizeLabelPreference(lbl, c.RepoName, from)] = true
	}
	preferredExistingLabels := jr.providerLabelPreferences(r, attrName, c.RepoName, from)
	if jr.components == nil {
		jr.ensureProviders(c)
	}
	namedPackages := make(map[types.PackageName]bool)
	resolvedPackages := make(map[types.PackageName]bool)
	erroredPackages := make(map[types.PackageName]bool)
	unresolvedByPackage := make(map[types.PackageName][]string)
	if importedClasses != nil {
		for _, class := range importedClasses.SortedSlice() {
			pkg := class.PackageName()
			namedPackages[pkg] = true
			isOwnPackage := ownPackageNames != nil && ownPackageNames.Contains(pkg)
			if jr.implicitProviderClass(hasKotlinSources, from, attrName, class) {
				resolvedPackages[pkg] = true
				continue
			}
			if override, found := findClassRuleWithOverride(c, class); found {
				addOverride(override)
				resolvedPackages[pkg] = true
				continue
			}
			if override, found := findPackageRuleWithOverride(c, class); found {
				addOverride(override)
				resolvedPackages[pkg] = true
				continue
			}
			if java.IsStdlib(pkg) {
				resolvedPackages[pkg] = true
				continue
			}

			selected, err := jr.selectProviderImport(c, pc, class, ix, from, isTestRule, isOwnPackage, preferredExistingLabels)
			if err != nil {
				jr.lang.logger.Error().Err(err).Stringer("from", from).Msg("ambiguous JVM import")
				jr.lang.hasHadErrors = true
				erroredPackages[pkg] = true
				continue
			}
			if selected.Owner.Label == label.NoLabel {
				if !isOwnPackage {
					unresolvedByPackage[pkg] = append(unresolvedByPackage[pkg], class.BareOuterClassName())
				}
				continue
			}
			dependency := selected.Dependency
			if jr.components != nil {
				if boundary, contained := jr.components.BoundaryForMember(dependency); contained && boundary == normalizeLabelPreference(from, c.RepoName, from) && classifierFor(c).hasRole(r.Kind(), roleTestSuite) {
					dependency = label.NoLabel
				}
			}
			if dependency != label.NoLabel && pc.ResolveToJavaExports() {
				projected := jr.projectImportProviders(c, pc, []resolve.FindResult{selected.Owner}, from, friendPackages, pkg)
				dependency = projected[0].Label
			}
			resolvedPackages[pkg] = true
			if dependency != label.NoLabel {
				labels.Add(simplifyLabel(c.RepoName, dependency, from))
			}
		}
		for _, pkg := range requiredPackageNames.SortedSlice() {
			if unresolved := unresolvedByPackage[pkg]; len(unresolved) > 0 && !resolvedPackages[pkg] && !erroredPackages[pkg] {
				if mavenResolver := jr.lang.mavenResolverFor(pc); mavenResolver != nil {
					if _, err := mavenResolver.Resolve(pkg, pc.ExcludedArtifacts(), pc.MavenRepositoryName()); err != nil {
						var multipleExternal *maven.MultipleExternalImportsError
						if errors.As(err, &multipleExternal) {
							jr.lang.logger.Error().Strs("classes", unresolved).Msg("Append one of the following to BUILD.bazel:")
							for _, possible := range multipleExternal.PossiblePackages {
								jr.lang.logger.Error().Msgf("# gazelle:resolve java %s %s", pkg.Name, possible)
							}
						}
					}
				}
				jr.lang.logger.Error().
					Str("package", pkg.Name).
					Str("from rule", from.String()).
					Strs("classes", unresolved).
					Msg("Unable to find package for import in any dependency")
				jr.lang.hasHadErrors = true
			}
		}
	}

	// Resolve package-only imports (such as wildcard imports) that have no named classes.
	for _, imp := range requiredPackageNames.SortedSlice() {
		if namedPackages[imp] {
			continue
		}
		// rules_kotlin supplies the Kotlin standard library implicitly, but Java rules do
		// not. Only suppress kotlin.* dependencies for targets that contain Kotlin sources.
		if hasKotlinSources && kotlin.IsStdlib(imp) {
			continue
		}
		if packageOverride, found := resolve.FindRuleWithOverride(
			c, resolve.ImportSpec{Lang: languageName, Imp: imp.Name}, languageName,
		); found {
			addOverride(packageOverride)
			continue
		}
		dep, _ := jr.resolveSinglePackageWithAmbiguity(c, pc, imp, ix, from, isTestRule, ownPackageNames, nil, hasKotlinSources, friendPackages)
		if dep != label.NoLabel {
			labels.Add(simplifyLabel(c.RepoName, dep, from))
		}
	}

	// Resolve candidate same-package classes that may shadow Kotlin default
	// imports in split packages. Only exact class declarations (or explicit class
	// overrides) attach a dependency; misses fall back silently to the default
	// import without whole-package fallback or unresolved-import errors.
	if defaultImportSamePackageClasses != nil {
		for _, class := range defaultImportSamePackageClasses.SortedSlice() {
			pkg := class.PackageName()
			if jr.implicitProviderClass(hasKotlinSources, from, attrName, class) {
				continue
			}
			if override, found := findClassRuleWithOverride(c, class); found {
				addOverride(override)
				continue
			}
			if java.IsStdlib(pkg) {
				continue
			}
			selected, err := jr.selectExactProviderImport(c, pc, class, ix, from, isTestRule, preferredExistingLabels)
			if err != nil {
				jr.lang.logger.Error().Err(err).Stringer("from", from).Msg("ambiguous JVM import")
				jr.lang.hasHadErrors = true
				continue
			}
			if selected.Owner.Label == label.NoLabel {
				continue
			}
			dependency := selected.Dependency
			if jr.components != nil {
				if boundary, contained := jr.components.BoundaryForMember(dependency); contained && boundary == normalizeLabelPreference(from, c.RepoName, from) && classifierFor(c).hasRole(r.Kind(), roleTestSuite) {
					dependency = label.NoLabel
				}
			}
			if dependency != label.NoLabel && pc.ResolveToJavaExports() {
				projected := jr.projectImportProviders(c, pc, []resolve.FindResult{selected.Owner}, from, friendPackages, pkg)
				dependency = projected[0].Label
			}
			if dependency != label.NoLabel {
				labels.Add(simplifyLabel(c.RepoName, dependency, from))
			}
		}
	}

	if attrName == "deps" && isTestOrFixtureRole(pc, r, isTestRule) && hasKotlinSources {
		// Exact compiler dependencies disambiguate split-package friends.
		// Remove covered dependencies only after associate selection.
		if err := setLabelAttrIncludingExistingValues(r, attrName, labels); err != nil {
			jr.lang.logger.Error().Err(err).Str("attr", attrName).Stringer("from", from).Msg("invalid label in attribute")
			jr.lang.hasHadErrors = true
		}
	} else {
		jr.setProviderLabelAttr(c, pc, r, attrName, labels, from, overrides)
	}
	return overrides
}

func (jr *Resolver) populatePluginsAttr(c *config.Config, ix *resolve.RuleIndex, resolveInput types.ResolveInput, packageConfig *javaconfig.Config, from label.Label, isTestRule bool, r *rule.Rule) {
	pluginLabels := sorted_set.NewSortedSetFn[label.Label]([]label.Label{}, labelLess)
	for _, annotationProcessor := range resolveInput.AnnotationProcessors.SortedSlice() {
		importSpec := resolve.ImportSpec{Lang: languageName, Imp: annotationProcessor.FullyQualifiedClassName()}
		if dep, overridden := resolve.FindRuleWithOverride(c, importSpec, languageName); overridden {
			pluginLabels.Add(simplifyLabel(c.RepoName, dep, from))
			continue
		}
		dep := jr.resolveSinglePackage(c, packageConfig, annotationProcessor.PackageName(), ix, from, isTestRule, resolveInput.PackageNames, []string{annotationProcessor.BareOuterClassName()})
		if dep == label.NoLabel {
			continue
		}

		// Use the naming scheme for plugins as per https://github.com/bazelbuild/rules_jvm_external/pull/1102
		// Package overrides name the base target; processor-class overrides above name the plugin.
		// Ideally this would be a call to `java_plugin_artifact(dep.String(), annotationProcessor.FullyQualifiedClassName())` but we don't have function calls working in attributes.
		dep.Name += "__java_plugin__" + strings.NewReplacer(".", "_", "$", "_").Replace(annotationProcessor.FullyQualifiedClassName())

		pluginLabels.Add(simplifyLabel(c.RepoName, dep, from))
	}

	if err := setLabelAttrIncludingExistingValues(r, "plugins", pluginLabels); err != nil {
		jr.lang.logger.Error().Err(err).Stringer("from", from).Msg("invalid label in plugins")
		jr.lang.hasHadErrors = true
	}
}

func labelLess(l, r label.Label) bool {
	return sorted_set.LabelLess(l, r)
}

func simplifyLabel(repoName string, l label.Label, from label.Label) label.Label {
	if l.Repo == repoName || l.Repo == "" {
		if l.Pkg == from.Pkg {
			l.Relative = true
		} else {
			l.Repo = ""
		}
	}
	return l
}

// normalizeLabelPreference gives relative, absolute-current-repository, and
// explicit-current-repository spellings the same identity for comparison.
func normalizeLabelPreference(l label.Label, repoName string, from label.Label) label.Label {
	l = l.Abs(from.Repo, from.Pkg)
	if l.Repo == repoName || l.Repo == from.Repo {
		l.Repo = ""
	}
	l.Relative = false
	l.Canonical = false
	return l
}

func dedupeFindResults(results []resolve.FindResult, repoName string, from label.Label) []resolve.FindResult {
	byOwner := make(map[label.Label]*resolve.FindResult)
	for _, result := range results {
		key := normalizeLabelPreference(result.Label, repoName, from)
		if byOwner[key] == nil {
			byOwner[key] = &resolve.FindResult{Label: key}
		}
		for _, embedded := range result.Embeds {
			byOwner[key].Embeds = appendLabelOnce(byOwner[key].Embeds, normalizeLabelPreference(embedded, repoName, from))
		}
	}
	deduplicated := make([]resolve.FindResult, 0, len(byOwner))
	for _, result := range byOwner {
		sort.Slice(result.Embeds, func(i, j int) bool { return sorted_set.LabelLess(result.Embeds[i], result.Embeds[j]) })
		deduplicated = append(deduplicated, *result)
	}
	sort.Slice(deduplicated, func(i, j int) bool { return sorted_set.LabelLess(deduplicated[i].Label, deduplicated[j].Label) })
	return deduplicated
}

// collectExistingLabelPreferences snapshots a managed attribute before resolution
// replaces it. Existing edges are only tie-breakers between otherwise ambiguous
// exact-class workspace providers; they are not copied into the generated attribute.
func collectExistingLabelPreferences(r *rule.Rule, attrName, repoName string, from label.Label) map[label.Label]struct{} {
	return collectLabelPreferences(r.AttrStrings(attrName), repoName, from)
}

func collectLabelPreferences(labels []string, repoName string, from label.Label) map[label.Label]struct{} {
	preferences := make(map[label.Label]struct{})
	for _, raw := range labels {
		l, err := label.Parse(raw)
		if err != nil {
			continue
		}
		preferences[normalizeLabelPreference(l, repoName, from)] = struct{}{}
	}
	return preferences
}

// Indexed rules and Resolve callbacks can be different objects. Use the
// indexed snapshot before either object's managed attributes are rewritten.
func (jr *Resolver) providerLabelPreferences(r *rule.Rule, attr, repoName string, from label.Label) map[label.Label]struct{} {
	norm := normalizeLabelPreference(from, repoName, from)
	if record, found := jr.providerRules[norm]; found {
		return record.preferences[attr]
	}
	if record, found := jr.kotlinConsumers[norm]; found {
		return record.preferences[attr]
	}
	return collectExistingLabelPreferences(r, attr, repoName, from)
}

func (jr *Resolver) providerFacts(from label.Label, repoName string) generatedProviderFacts {
	norm := normalizeLabelPreference(from, repoName, from)
	if record, found := jr.providerRules[norm]; found {
		return record.facts
	}
	if record, found := jr.kotlinConsumers[norm]; found {
		return record.facts
	}
	return generatedProviderFacts{}
}

func preferredExistingClassCandidate(candidates []label.Label, preferences map[label.Label]struct{}, repoName string, from label.Label) label.Label {
	matches := make(map[label.Label]label.Label)
	for _, candidate := range candidates {
		normalized := normalizeLabelPreference(candidate, repoName, from)
		if _, preferred := preferences[normalized]; preferred {
			matches[normalized] = candidate
		}
	}
	if len(matches) != 1 {
		return label.NoLabel
	}
	for _, candidate := range matches {
		return candidate
	}
	return label.NoLabel
}

// setLabelAttrIncludingExistingValues is reserved for hand-owned attributes such as plugins.
func setLabelAttrIncludingExistingValues(r *rule.Rule, attrName string, labels *sorted_set.SortedSet[label.Label]) error {
	for _, implicitDep := range r.AttrStrings(attrName) {
		l, err := label.Parse(implicitDep)
		if err != nil {
			return fmt.Errorf("error converting implicit %s %q to label: %w", attrName, implicitDep, err)
		}
		labels.Add(l)
	}
	setManagedLabelAttr(r, attrName, labels)
	return nil
}

// setManagedLabelAttr replaces a Gazelle-managed label list with exactly the
// inferred labels. Gazelle's merge phase preserves values marked with keep.
func setManagedLabelAttr(r *rule.Rule, attrName string, labels *sorted_set.SortedSet[label.Label]) {

	var exprs []build.Expr
	if labels.Len() > 0 {
		for _, l := range labels.SortedSlice() {
			if l.Relative && l.Name == r.Name() {
				continue
			}
			exprs = append(exprs, &build.StringExpr{Value: l.String()})
		}
	}
	r.DelAttr(attrName)
	if len(exprs) > 0 {
		r.SetAttr(attrName, exprs)
	}
}

// resolveSinglePackageWithAmbiguity resolves a package import and returns whether there was ambiguity.
// When ambiguous is true and out is NoLabel, the caller should attempt class-level resolution.
func (jr *Resolver) resolveSinglePackageWithAmbiguity(c *config.Config, pc *javaconfig.Config, imp types.PackageName, ix *resolve.RuleIndex, from label.Label, isTestRule bool, ownPackageNames *sorted_set.SortedSet[types.PackageName], pkgClasses []string, kotlinSources bool, friendPackages *sorted_set.SortedSet[types.PackageName]) (out label.Label, ambiguous bool) {
	cacheKey := types.NewResolvableJavaPackage(imp, false, false)
	importSpec := resolve.ImportSpec{Lang: languageName, Imp: cacheKey.String()}
	if ol, found := resolve.FindRuleWithOverride(c, importSpec, languageName); found {
		return ol, false
	}

	matches := ix.FindRulesByImportWithConfig(c, importSpec, languageName)
	matches = dedupeFindResults(matches, c.RepoName, from)

	if pc.ResolveToJavaExports() {
		matches = jr.projectImportProviders(c, pc, matches, from, friendPackages, imp)
	} else {
		nonExportMatches := make([]resolve.FindResult, 0)
		for _, match := range matches {
			if !jr.isPublicBoundary(match.Label) {
				nonExportMatches = append(nonExportMatches, match)
			}
		}
		matches = nonExportMatches
	}

	if len(matches) == 1 {
		return matches[0].Label, false
	}

	if len(matches) > 1 {
		// Multiple matches found - signal ambiguity so caller can try class-level resolution
		return label.NoLabel, true
	}

	if v, ok := jr.internalCache.Get(cacheKey); ok {
		return simplifyLabel(c.RepoName, v.(label.Label), from), false
	}

	jr.lang.logger.Debug().Str("parsedImport", imp.Name).Stringer("from", from).Msg("not found yet")

	cacheResult := true
	defer func() {
		if cacheResult && out != label.NoLabel {
			jr.internalCache.Add(cacheKey, out)
		}
	}()

	if java.IsStdlib(imp) {
		return label.NoLabel, false
	}

	// As per https://github.com/bazelbuild/bazel/blob/347407a88fd480fc5e0fbd42cc8196e4356a690b/tools/java/runfiles/Runfiles.java#L41
	if imp.Name == "com.google.devtools.build.runfiles" {
		runfilesLabel := "@bazel_tools//tools/java/runfiles"
		l, err := label.Parse(runfilesLabel)
		if err != nil {
			jr.lang.logger.Fatal().Str("label", runfilesLabel).Err(err).Msg("failed to parse known-good runfiles label")
			return label.NoLabel, false
		}
		return l, false
	}

	mavenResolver := jr.lang.mavenResolverFor(pc)
	if l, err := mavenResolver.Resolve(imp, pc.ExcludedArtifacts(), pc.MavenRepositoryName()); err != nil {
		var noExternal *maven.NoExternalImportsError
		var multipleExternal *maven.MultipleExternalImportsError

		if errors.As(err, &noExternal) {
			// do not fail, the package might be provided elsewhere
		} else if errors.As(err, &multipleExternal) {
			if kotlinSources && len(pkgClasses) == 0 {
				if compileResolver, ok := mavenResolver.(maven.CompileResolver); ok {
					group, compileErr := compileResolver.ResolveCompilePackage(imp, pc.ExcludedArtifacts(), pc.MavenRepositoryName())
					if compileErr == nil && len(group) > 0 {
						// This mode is Kotlin-specific, so do not let its root leak
						// through the package cache to a later Java-only rule.
						cacheResult = false
						return group[0], false
					}
				}
			}
			// Maven has multiple options (split package) - check if class-level resolution is available
			if len(pkgClasses) > 0 {
				// Class lookup errors also need the caller's class-level resolution path.
				for _, className := range pkgClasses {
					cls := types.NewClassName(imp, className)
					if resolved, err := mavenResolver.ResolveClass(cls, pc.ExcludedArtifacts(), pc.MavenRepositoryName()); err != nil || resolved != label.NoLabel {
						return label.NoLabel, true
					}
				}
			}
			// No class-level resolution available, show helpful error with resolution hints
			jr.lang.logger.Error().Strs("classes", pkgClasses).Msg("Append one of the following to BUILD.bazel:")
			for _, possible := range multipleExternal.PossiblePackages {
				jr.lang.logger.Error().Msgf("# gazelle:resolve java %s %s", imp.Name, possible)
			}
			// Don't return here - let execution continue to produce the warning about unresolved package
		} else {
			jr.lang.logger.Fatal().Err(err).Msg("maven resolver error")
		}
	} else {
		return l, false
	}

	if isTestRule {
		// If there's exactly one testonly match, use it
		testonlyCacheKey := types.NewResolvableJavaPackage(imp, true, false)
		testonlyImportSpec := resolve.ImportSpec{Lang: languageName, Imp: testonlyCacheKey.String()}
		testonlyMatches := ix.FindRulesByImportWithConfig(c, testonlyImportSpec, languageName)
		if len(testonlyMatches) == 1 {
			cacheKey = testonlyCacheKey
			return simplifyLabel(c.RepoName, testonlyMatches[0].Label, from), false
		}

		// If there's exactly one testsuite match, use it
		testsuiteCacheKey := types.NewResolvableJavaPackage(imp, true, true)
		testsuiteImportSpec := resolve.ImportSpec{Lang: languageName, Imp: testsuiteCacheKey.String()}
		testsuiteMatches := ix.FindRulesByImportWithConfig(c, testsuiteImportSpec, languageName)
		if len(testsuiteMatches) == 1 {
			cacheKey = testsuiteCacheKey
			l := testsuiteMatches[0].Label
			if l != from {
				l.Name += "-test-lib"
				return simplifyLabel(c.RepoName, l, from), false
			}
		}
	}

	if isTestRule && ownPackageNames.Contains(imp) {
		// Tests may have unique packages which don't exist outside of those tests - don't treat this as an error.
		return label.NoLabel, false
	}

	// No package-level provider exists, but generated-code extensions commonly
	// expose only exact classes through CrossResolve. Signal the caller to take
	// its class-level path before treating the import as unresolved.
	if len(pkgClasses) > 0 {
		return label.NoLabel, true
	}

	jr.lang.logger.Error().
		Str("package", imp.Name).
		Str("from rule", from.String()).
		Strs("classes", pkgClasses).
		Msg("Unable to find package for import in any dependency")
	jr.lang.hasHadErrors = true

	return label.NoLabel, false
}

func (jr *Resolver) resolveSinglePackage(c *config.Config, pc *javaconfig.Config, imp types.PackageName, ix *resolve.RuleIndex, from label.Label, isTestRule bool, ownPackageNames *sorted_set.SortedSet[types.PackageName], pkgClasses []string) (out label.Label) {
	out, _ = jr.resolveSinglePackageWithAmbiguity(c, pc, imp, ix, from, isTestRule, ownPackageNames, pkgClasses, false, nil)
	return out
}

// tryResolvingToJavaExport projects declaration providers onto their owning
// publications or explicit API forwarders. Internal edges retain their
// providers to avoid cycles, and distinct uncovered providers remain candidates.
func (jr *Resolver) tryResolvingToJavaExport(results []resolve.FindResult, repoName string, from label.Label) []resolve.FindResult {
	if jr.components == nil {
		return results
	}
	return jr.projectProviders(results, repoName, from)
}

func isJvmLibrary(c *config.Config, kind string) bool {
	return classifierFor(c).hasRole(kind, roleJvmLibrary)
}

func isKotlinLibrary(c *config.Config, kind string) bool {
	return classifierFor(c).hasRole(kind, roleKotlin)
}

func isJavaProtoLibrary(c *config.Config, kind string) bool {
	return classifierFor(c).hasRole(kind, roleProto)
}
