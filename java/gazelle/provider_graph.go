package gazelle

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/javaconfig"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/compilation"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/component"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/java"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/maven"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/provider"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/scc"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/sorted_set"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/bazelbuild/bazel-gazelle/config"
	"github.com/bazelbuild/bazel-gazelle/label"
	"github.com/bazelbuild/bazel-gazelle/resolve"
	"github.com/bazelbuild/bazel-gazelle/rule"
	"github.com/bazelbuild/buildtools/build"
)

// Native export macros have a documented compiler target. Mapped producers
// need their own contract; semantic kind alone does not establish this label.
func (jr *Resolver) nativeExportCompiler(record providerRule, from label.Label) (label.Label, bool) {
	if len(record.rule.AttrStrings("srcs")) == 0 {
		return label.NoLabel, false
	}
	return jr.nativeExportSourceLibrary(record, from)
}

// Native exports expose the unmerged source library even without direct sources.
func (jr *Resolver) nativeExportSourceLibrary(record providerRule, from label.Label) (label.Label, bool) {
	actual := record.facts.kind
	if actual != "java_export" && actual != "kt_jvm_export" {
		return label.NoLabel, false
	}
	if !jr.nativeCompilerContract(record, actual) {
		return label.NoLabel, false
	}
	return label.New(from.Repo, from.Pkg, from.Name+"-lib"), true
}

func kotlinSeed(record providerRule, compiler label.Label) provider.ModuleNameSeed {
	r := record.rule
	if name := r.AttrString("module_name"); name != "" {
		provenance := "explicit"
		if generatedModuleName(r) {
			provenance = "generated"
		}
		return provider.ModuleNameSeed{Name: name, Provenance: provenance}
	}
	pc := configFor(record.config, compiler.Pkg)
	if pc != nil {
		if name := pc.KotlinModuleName(); name != "" {
			return provider.ModuleNameSeed{Name: name, Provenance: "configured"}
		}
		if pc.ModuleGranularity() == "scc" {
			return provider.ModuleNameSeed{Name: strings.ReplaceAll(compiler.Pkg, "/", "_"), Provenance: "scc"}
		}
	}
	if r.Attr("associates") != nil {
		return provider.ModuleNameSeed{}
	}
	if kindSpecs[record.facts.kind].roles&roleExport != 0 {
		if coordinates, ok := literalMavenCoordinates(r); ok {
			parts := strings.Split(coordinates, ":")
			return provider.ModuleNameSeed{Name: parts[1], Provenance: "maven-artifact"}
		}
	}
	name := defaultKotlinModuleName(compiler)
	return provider.ModuleNameSeed{Name: name, Provenance: "label-default"}
}

func defaultKotlinModuleName(lbl label.Label) string {
	name := strings.ReplaceAll(lbl.Name, "/", "_")
	if lbl.Pkg != "" {
		return strings.ReplaceAll(lbl.Pkg, "/", "_") + "-" + name
	}
	return name
}

func kotlinModuleID(pc *javaconfig.Config, lbl label.Label) provider.KotlinIdentity {
	if pc != nil {
		if name := pc.KotlinModuleName(); name != "" {
			return provider.KotlinIdentity("configured:" + name)
		}
		if gran := pc.ModuleGranularity(); gran == "scc" || gran == "module" {
			root := lbl.Pkg
			if pc.SourcesetRoot() != "" {
				root = path.Clean(pc.SourcesetRoot())
			}
			return provider.KotlinIdentity(gran + ":" + root)
		}
	}
	return provider.KotlinIdentity("target:" + lbl.String())
}

// kotlinModuleInfo records the computed Kotlin module identity, effective
// KtJvmInfo.module_name, and whether a generated module_name should be emitted.
type kotlinModuleInfo struct {
	moduleID            provider.KotlinIdentity
	effectiveModuleName string
	emitModuleName      bool
	conflict            error
}

func literalMavenCoordinates(r *rule.Rule) (string, bool) {
	expr := r.Attr("maven_coordinates")
	if formatted, ok := expr.(*build.BinaryExpr); ok && formatted.Op == "%" {
		expr = formatted.X
	}
	value, ok := expr.(*build.StringExpr)
	if !ok {
		return "", false
	}
	parts := strings.Split(value.Value, ":")
	return value.Value, len(parts) >= 3 && parts[0] != "" && parts[1] != "" && !strings.Contains(strings.Join(parts[:2], ":"), "%")
}

// Snapshot merged rules before resolution mutates their attributes.
func (jr *Resolver) ensureProviders(c *config.Config) {
	if jr.components != nil || jr.providersFailed {
		return
	}
	jr.inferredProviderDependencies, jr.providerPublications, jr.forwardedAPIs = nil, nil, nil
	jr.kotlinPublicationDeps = nil
	jr.kotlinModules = nil
	jr.kotlinModuleIterations = 0
	jr.loadFixerTables = nil
	for _, file := range jr.additionalFiles {
		cfg := jr.configs[file.Pkg]
		for _, r := range file.Rules {
			if additionalExportKind(cfg, file.Pkg, r.Kind()) {
				jr.recordProviderRule(cfg, r, file)
			}
		}
	}
	if len(jr.providerRules) == 0 {
		return
	}
	var providers, testHelpers []provider.Provider
	var edges []component.Edge
	labels := make([]label.Label, 0, len(jr.providerRules))
	for lbl := range jr.providerRules {
		labels = append(labels, lbl)
	}
	slices.SortFunc(labels, func(a, b label.Label) int { return strings.Compare(a.String(), b.String()) })
	containment := make(map[label.Label][]label.Label)
	for _, lbl := range labels {
		record := jr.providerRules[lbl]
		r := record.rule
		facts := record.facts
		input, compiler, nativeExport := jr.providerInput(record, lbl)
		if kindSpecs[facts.kind].roles&roleTestSuite != 0 {
			if helper, found := jr.testSuiteHelperProvider(record, lbl); found {
				testHelpers = append(testHelpers, helper)
				edges = append(edges, component.Edge{From: lbl, To: helper.Label(), Kind: component.Containment})
			}
		}
		p, err := provider.NewProvider(input)
		if err != nil {
			jr.lang.logger.Error().Err(err).Msg("could not record JVM provider")
			jr.lang.hasHadErrors = true
			jr.providersFailed = true
			return
		}
		providers = append(providers, p)
		if nativeExport {
			inner := input
			inner.Label = compiler
			inner.Kind = "java_library"
			inner.TopLevelClasses, inner.NestedClasses, inner.Packages, inner.PublicAPIClasses, inner.Embeds = nil, nil, nil, nil, nil
			inner.DirectKotlinCompilation = facts.kind == "kt_jvm_export"
			if inner.DirectKotlinCompilation {
				inner.Kind = "kt_jvm_library"
			}
			p, err := provider.NewProvider(inner)
			if err != nil {
				jr.lang.logger.Error().Err(err).Msg("could not record native export compiler")
				jr.lang.hasHadErrors = true
				jr.providersFailed = true
				return
			}
			providers = append(providers, p)
			edges = append(edges, component.Edge{From: lbl, To: compiler, Kind: component.Containment})
		}
		isBoundary := kindSpecs[facts.kind].roles&roleExport != 0
		isSubtree := isBoundary && isSubtreeExport(record.config, record.file, r)
		for attr, kind := range map[string]component.EdgeKind{"deps": component.Dependency, "exports": component.Export, "runtime_deps": component.Runtime, "associates": component.Associate, "kotlin_associates": component.Associate, "embed": component.Embed} {
			if isSubtree && (attr == "deps" || attr == "exports") {
				continue // Retained membership may be stale; source ownership replaces it.
			}
			for _, to := range ruleLabelAttrs(r, attr, lbl) {
				to = normalizeLabelPreference(to, c.RepoName, lbl)
				edgeKind := kind
				if isBoundary && len(r.AttrStrings("srcs")) == 0 && (attr == "deps" || attr == "exports") {
					target, exists := jr.providerRules[to]
					if exists && kindSpecs[target.facts.kind].roles&roleExport != 0 {
						edgeKind = component.ReExport
					} else if exists && len(target.rule.AttrStrings("srcs")) > 0 {
						containment[to] = append(containment[to], lbl)
					}
				}
				edges = append(edges, component.Edge{From: lbl, To: to, Kind: edgeKind})
			}
		}
	}
	for member, boundaries := range containment {
		slices.SortFunc(boundaries, func(a, b label.Label) int { return strings.Compare(a.String(), b.String()) })
		boundaries = slices.Compact(boundaries)
		// Shared publications remain export edges, without inventing one owner.
		if len(boundaries) == 1 {
			edges = append(edges, component.Edge{From: boundaries[0], To: member, Kind: component.Containment})
		}
	}
	registry, err := registryWithTestSuiteHelpers(providers, testHelpers)
	if err != nil {
		jr.lang.logger.Error().Err(err).Msg("could not build JVM provider registry")
		jr.lang.hasHadErrors = true
		jr.providersFailed = true
		return
	}
	subtreeEdges, err := jr.subtreeExportEdges(registry)
	if err != nil {
		jr.lang.logger.Error().Err(err).Msg("could not determine JVM export ownership")
		jr.lang.hasHadErrors = true
		jr.providersFailed = true
		return
	}
	edges = append(edges, subtreeEdges...)
	reexports, err := jr.forwardAPIEdges(labels)
	if err != nil {
		jr.lang.logger.Error().Err(err).Msg("invalid JVM API forwarding")
		jr.lang.hasHadErrors = true
		jr.providersFailed = true
		return
	}
	edges = append(edges, reexports...)
	for _, p := range registry.Providers() {
		for _, class := range p.PublicAPIClasses() {
			for _, owner := range registry.ProvidersForClass(class) {
				if owner.Label() != p.Label() {
					edges = append(edges, component.Edge{From: p.Label(), To: owner.Label(), Kind: component.PublicAPI})
				}
			}
		}
	}
	graph, err := component.Build(component.BuildRequest{RepoName: c.RepoName, Registry: registry, Edges: edges})
	if err != nil {
		jr.lang.logger.Error().Err(err).Msg("could not build JVM component graph")
		jr.lang.hasHadErrors = true
		jr.providersFailed = true
		return
	}
	jr.components = &graph
	// Exclusions need fresh cross-package imports before Resolve mutates deps.
	// Publish the complete dependency graph before querying bundled ownership.
	inferred := make(map[label.Label][]label.Label)
	for _, lbl := range labels {
		inferred[lbl] = jr.inferProviderDependencies(registry, lbl, jr.providerRules[lbl])
	}
	jr.inferredProviderDependencies = inferred
	jr.forwardedAPIs, err = jr.indexForwardedAPIs(reexports)
	if err != nil {
		jr.lang.logger.Error().Err(err).Msg("invalid JVM API forwarding")
		jr.lang.hasHadErrors = true
		jr.providersFailed = true
		return
	}
	kotlinModules, err := jr.computeKotlinModules(c, labels)
	if err != nil {
		jr.lang.logger.Error().Err(err).Msg("could not compute Kotlin module state")
		jr.lang.hasHadErrors = true
		jr.providersFailed = true
		return
	}
	jr.kotlinModules = kotlinModules
}

func (jr *Resolver) forwardAPIEdges(labels []label.Label) ([]component.Edge, error) {
	var edges []component.Edge
	seen := make(map[string]bool)
	for _, lbl := range labels {
		record := jr.providerRules[lbl]
		file := record.file
		if seen[file.Pkg] {
			continue
		}
		seen[file.Pkg] = true
		for _, directive := range file.Directives {
			if directive.Key != javaconfig.JavaForwardAPI {
				continue
			}
			parts := strings.Fields(directive.Value)
			if len(parts) != 2 {
				return nil, fmt.Errorf("%s in //%s: expected an export target name followed by a provider label", directive.Key, file.Pkg)
			}
			from, err := label.Parse(parts[0])
			if err != nil {
				return nil, fmt.Errorf("%s: invalid export target %q: %w", directive.Key, parts[0], err)
			}
			from = normalizeLabelPreference(from, record.config.RepoName, lbl)
			exporter, found := jr.providerRules[from]
			if !found || from.Repo != "" || from.Pkg != file.Pkg || kindSpecs[exporter.facts.kind].roles&roleExport == 0 {
				return nil, fmt.Errorf("%s: %s must name a JVM export in //%s", directive.Key, from, file.Pkg)
			}
			to, err := label.Parse(parts[1])
			if err != nil {
				return nil, fmt.Errorf("%s: invalid provider label %q: %w", directive.Key, parts[1], err)
			}
			to = normalizeLabelPreference(to, record.config.RepoName, lbl)
			// Scoped runs may not index other generators' providers outside this package.
			if _, found := jr.providerRules[to]; to.Repo == "" && to.Pkg == file.Pkg && !found {
				return nil, fmt.Errorf("%s: unknown JVM provider %s", directive.Key, to)
			}
			if from == to {
				return nil, fmt.Errorf("%s: %s cannot re-export itself", directive.Key, from)
			}
			edges = append(edges, component.Edge{From: from, To: to, Kind: component.ReExport})
		}
	}
	return edges, nil
}

func (jr *Resolver) providerInput(record providerRule, lbl label.Label) (provider.ProviderInput, label.Label, bool) {
	r := record.rule
	facts := record.facts
	if facts.sourceSet == "" {
		facts.sourceSet = productionSourceSet
	}
	input := provider.ProviderInput{Label: lbl, Kind: facts.kind, SourceSet: facts.sourceSet, Provenance: provider.Source,
		ComponentID: facts.component, PublicAPIClasses: slices.Clone(facts.publicAPI)}
	if kindSpecs[facts.kind].roles&roleKotlin != 0 && r.AttrString("module_name") != "" {
		input.ModuleNameSeed = kotlinSeed(record, lbl)
	}
	if pkgs, ok := r.PrivateAttr(packagesKey).([]types.ResolvableJavaPackage); ok {
		for _, pkg := range pkgs {
			input.Packages = append(input.Packages, pkg.PackageName())
		}
	}
	classes, _ := r.PrivateAttr(classesKey).([]types.ClassName)
	if len(facts.sources) > 0 {
		input.Packages, input.PublicAPIClasses = nil, nil
		classes = nil
	}
	for _, source := range facts.sources {
		input.Packages = append(input.Packages, source.PackageName())
		classes = append(classes, source.DeclaredClasses()...)
		input.PublicAPIClasses = append(input.PublicAPIClasses, source.ExportedClasses()...)
		if source.HasInternalDeclarations() {
			input.HasInternalDeclarations = true
		}
		for name := range source.PerClassMetadata() {
			if slices.ContainsFunc(classes, func(class types.ClassName) bool { return class.FullyQualifiedClassName() == name }) {
				continue
			}
			classes = append(classes, types.NewClassName(source.PackageName(), strings.TrimPrefix(name, source.PackageName().Name+".")))
		}
	}
	if kindSpecs[facts.kind].roles&roleTestSuite != 0 {
		classes = nil
	}
	for _, class := range classes {
		if class.FullyQualifiedClassName() == class.FullyQualifiedOuterClassName() {
			input.TopLevelClasses = append(input.TopLevelClasses, class)
		} else {
			input.NestedClasses = append(input.NestedClasses, class)
		}
	}
	for _, embed := range jr.Embeds(r, lbl) {
		if embed != lbl {
			input.Embeds = append(input.Embeds, embed)
		}
	}
	compiler, nativeExport := jr.nativeExportCompiler(record, lbl)
	nativeKind := facts.kind
	input.DirectKotlinCompilation = nativeKind == "kt_jvm_library" && jr.nativeCompilerContract(record, nativeKind) && len(r.AttrStrings("srcs")) > 0
	if input.DirectKotlinCompilation || (nativeExport && facts.kind == "kt_jvm_export") {
		if !nativeExport {
			compiler = lbl
		}
		input.ModuleNameSeed = kotlinSeed(record, compiler)
	}
	if input.DirectKotlinCompilation || (nativeExport && facts.kind == "kt_jvm_export") || kindSpecs[facts.kind].roles&roleKotlin != 0 {
		target := lbl
		if nativeExport {
			target = compiler
		}
		if cfgs, ok := record.config.Exts[languageName].(javaconfig.Configs); ok {
			input.KotlinIdentity = kotlinModuleID(cfgs[target.Pkg], target)
		}
	}
	return input, compiler, nativeExport
}

func (jr *Resolver) owningExportArtifactID(lbl label.Label) (string, bool) {
	if record, ok := jr.providerRules[lbl]; ok && kindSpecs[record.facts.kind].roles&roleExport != 0 {
		if coords, ok := literalMavenCoordinates(record.rule); ok {
			return strings.Split(coords, ":")[1], true
		}
	}
	if jr.components != nil {
		if boundary, ok := jr.components.BoundaryForMember(lbl); ok {
			if owner, exists := jr.providerRules[boundary]; exists {
				if coords, ok := literalMavenCoordinates(owner.rule); ok {
					return strings.Split(coords, ":")[1], true
				}
			}
		}
	}
	return "", false
}

func existingRuleAssociates(r *rule.Rule, repoName string, from label.Label) []label.Label {
	var assoc []label.Label
	for _, attr := range []string{"associates", "kotlin_associates"} {
		for _, to := range ruleLabelAttrs(r, attr, from) {
			assoc = appendLabelOnce(assoc, normalizeLabelPreference(to, repoName, from))
		}
	}
	slices.SortFunc(assoc, func(a, b label.Label) int { return strings.Compare(a.String(), b.String()) })
	return assoc
}

func retainedRuleAssociates(r *rule.Rule, repoName string, from label.Label) []label.Label {
	var assoc []label.Label
	for _, raw := range r.AttrStrings("kotlin_associates") {
		if parsed, err := label.Parse(raw); err == nil {
			assoc = appendLabelOnce(assoc, normalizeLabelPreference(parsed, repoName, from))
		}
	}
	kept, _ := keptKotlinAssociates(r)
	for _, raw := range kept {
		if parsed, err := label.Parse(raw); err == nil {
			assoc = appendLabelOnce(assoc, normalizeLabelPreference(parsed, repoName, from))
		}
	}
	slices.SortFunc(assoc, func(a, b label.Label) int { return strings.Compare(a.String(), b.String()) })
	return assoc
}

func (jr *Resolver) managesResolveAttr(record providerRule, attr string) bool {
	if record.facts.kind != "" {
		if spec, ok := kindSpecs[record.facts.kind]; ok {
			return spec.info.ResolveAttrs[attr]
		}
	}
	if spec, ok := kindSpecs[record.rule.Kind()]; ok {
		return spec.info.ResolveAttrs[attr]
	}
	return false
}

func (jr *Resolver) managesAssociatesAttr(record providerRule) bool {
	return jr.managesResolveAttr(record, "associates")
}

func (jr *Resolver) canEmitKotlinModuleName(record providerRule, pc *javaconfig.Config, requireManaged bool) bool {
	r := record.rule
	if r.ShouldKeep() || !ruleHasKotlinSources(r) || (requireManaged && !isManagedKotlinRule(r)) {
		return false
	}
	if !isKotlinLibrary(record.config, r.Kind()) {
		return false
	}
	if !jr.managesResolveAttr(record, "module_name") || keepsAttribute(r, "module_name") {
		return false
	}
	if name := r.AttrString("module_name"); name != "" && !generatedModuleName(r) {
		return false
	}
	if len(r.AttrStrings("kotlin_associates")) > 0 {
		return false
	}
	if kept, _ := keptKotlinAssociates(r); len(kept) > 0 {
		return false
	}
	isTestRule := isTestRuleKind(record.config, pc, r.Kind()) || ruleIsTestOnly(r)
	return !isTestOrFixtureRole(pc, r, isTestRule)
}

func isManagedKotlinRule(r *rule.Rule) bool {
	if r.ShouldKeep() || !ruleHasKotlinSources(r) {
		return false
	}
	return r.PrivateAttr(providerImportsKey) != nil ||
		r.PrivateAttr(providerFactsKey) != nil ||
		r.PrivateAttr(testPackagesKey) != nil
}

func kotlinRulePackages(record providerRule) []types.PackageName {
	r := record.rule
	if resolveInput, ok := r.PrivateAttr(providerImportsKey).(types.ResolveInput); ok && resolveInput.PackageNames != nil {
		return resolveInput.PackageNames.SortedSlice()
	}
	pkgs := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
	if rawPkgs, ok := r.PrivateAttr(packagesKey).([]types.ResolvableJavaPackage); ok {
		for _, pkg := range rawPkgs {
			pkgs.Add(pkg.PackageName())
		}
	}
	if rawPkgs, ok := r.PrivateAttr(testPackagesKey).([]types.PackageName); ok {
		for _, pkg := range rawPkgs {
			pkgs.Add(pkg)
		}
	}
	for _, source := range record.facts.sources {
		pkgs.Add(source.PackageName())
	}
	return pkgs.SortedSlice()
}

func kotlinModulesEqual(a, b map[label.Label]kotlinModuleInfo) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || va.moduleID != vb.moduleID || va.effectiveModuleName != vb.effectiveModuleName || va.emitModuleName != vb.emitModuleName {
			return false
		}
		if (va.conflict == nil) != (vb.conflict == nil) || (va.conflict != nil && va.conflict.Error() != vb.conflict.Error()) {
			return false
		}
	}
	return true
}

func labelSliceMapsEqual(a, b map[label.Label][]label.Label) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		if !slices.Equal(va, b[k]) {
			return false
		}
	}
	return true
}

func kotlinModuleStateDigest(allLabels []label.Label, modules map[label.Label]kotlinModuleInfo, associates map[label.Label][]label.Label) [sha256.Size]byte {
	h := sha256.New()
	var buf [8]byte
	writeUint64 := func(v uint64) {
		binary.LittleEndian.PutUint64(buf[:], v)
		h.Write(buf[:])
	}
	writeString := func(s string) {
		writeUint64(uint64(len(s)))
		h.Write([]byte(s))
	}
	writeBool := func(v bool) {
		if v {
			h.Write([]byte{1})
		} else {
			h.Write([]byte{0})
		}
	}

	writeUint64(uint64(len(allLabels)))
	for _, lbl := range allLabels {
		writeString(lbl.String())
		info, hasInfo := modules[lbl]
		writeBool(hasInfo)
		if hasInfo {
			writeString(string(info.moduleID))
			writeString(info.effectiveModuleName)
			writeBool(info.emitModuleName)
			writeBool(info.conflict != nil)
			if info.conflict != nil {
				writeString(info.conflict.Error())
			}
		}
		assoc, hasAssoc := associates[lbl]
		writeBool(hasAssoc)
		if hasAssoc {
			writeUint64(uint64(len(assoc)))
			for _, friend := range assoc {
				writeString(friend.String())
			}
		}
	}
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return sum
}

func (jr *Resolver) computeKotlinModules(c *config.Config, labels []label.Label) (map[label.Label]kotlinModuleInfo, error) {
	rules := make(map[label.Label]providerRule, len(labels)+len(jr.kotlinConsumers))
	allLabels := make([]label.Label, 0, len(labels)+len(jr.kotlinConsumers))
	for _, lbl := range labels {
		rules[lbl] = jr.providerRules[lbl]
		allLabels = append(allLabels, lbl)
	}
	for lbl, record := range jr.kotlinConsumers {
		if _, exists := rules[lbl]; !exists {
			rules[lbl] = record
			allLabels = append(allLabels, lbl)
		}
	}
	slices.SortFunc(allLabels, func(a, b label.Label) int { return strings.Compare(a.String(), b.String()) })

	managed := make(map[label.Label]bool, len(allLabels))
	unmanagedAssociates := make(map[label.Label][]label.Label)
	for _, lbl := range allLabels {
		record := rules[lbl]
		r := record.rule
		if isManagedKotlinRule(r) && (jr.managesAssociatesAttr(record) || r.Attr("associates") == nil) {
			managed[lbl] = true
			continue
		}
		if assoc := existingRuleAssociates(r, c.RepoName, lbl); len(assoc) > 0 {
			unmanagedAssociates[lbl] = assoc
		}
	}

	retainedModuleName := func(record providerRule) (string, bool) {
		r := record.rule
		name := r.AttrString("module_name")
		if name == "" {
			return "", false
		}
		if !isManagedKotlinRule(r) || !generatedModuleName(r) || keepsAttribute(r, "module_name") || r.ShouldKeep() || !jr.managesResolveAttr(record, "module_name") {
			return name, true
		}
		return "", false
	}

	resolveModules := func(associates map[label.Label][]label.Label, hasFriendConsumer map[label.Label]bool) map[label.Label]kotlinModuleInfo {
		resolved := make(map[label.Label]string, len(allLabels))
		conflicts := make(map[label.Label]error)
		visiting := make(map[label.Label]bool)

		var resolveEffective func(lbl label.Label) (string, error)
		resolveEffective = func(lbl label.Label) (string, error) {
			if err, hasErr := conflicts[lbl]; hasErr {
				return "", err
			}
			if name, done := resolved[lbl]; done {
				return name, nil
			}
			if visiting[lbl] {
				return defaultKotlinModuleName(lbl), nil
			}
			record, exists := rules[lbl]
			if !exists {
				return defaultKotlinModuleName(lbl), nil
			}
			visiting[lbl] = true
			defer delete(visiting, lbl)

			if name, retained := retainedModuleName(record); retained {
				resolved[lbl] = name
				return name, nil
			}
			if assocs := associates[lbl]; len(assocs) > 0 {
				var inherited string
				for _, assoc := range assocs {
					name, err := resolveEffective(assoc)
					if err != nil {
						conflicts[lbl] = err
						return "", err
					}
					if inherited == "" {
						inherited = name
					} else if name != "" && name != inherited {
						err := fmt.Errorf("kotlin target %s has associates with conflicting module names: %q and %q", lbl, inherited, name)
						conflicts[lbl] = err
						return "", err
					}
				}
				resolved[lbl] = inherited
				return inherited, nil
			}
			var pc *javaconfig.Config
			if cfgs, ok := record.config.Exts[languageName].(javaconfig.Configs); ok {
				pc = cfgs[lbl.Pkg]
			}
			canUseConfiguredModuleName := jr.canEmitKotlinModuleName(record, pc, false)
			if canUseConfiguredModuleName && pc != nil && pc.KotlinModuleName() != "" {
				name := pc.KotlinModuleName()
				resolved[lbl] = name
				return name, nil
			}
			artifactID, hasArtifact := jr.owningExportArtifactID(lbl)
			if canUseConfiguredModuleName && pc != nil && pc.ModuleGranularity() == "scc" {
				name := strings.ReplaceAll(lbl.Pkg, "/", "_")
				if hasArtifact {
					name = artifactID
				}
				resolved[lbl] = name
				return name, nil
			}
			if hasArtifact && hasFriendConsumer[lbl] && jr.canEmitKotlinModuleName(record, pc, true) {
				if p, ok := jr.components.Provider(lbl); ok && p.HasInternalDeclarations() {
					resolved[lbl] = artifactID
					return artifactID, nil
				}
			}
			name := defaultKotlinModuleName(lbl)
			resolved[lbl] = name
			return name, nil
		}

		modules := make(map[label.Label]kotlinModuleInfo, len(allLabels))
		for _, lbl := range allLabels {
			record := rules[lbl]
			var pc *javaconfig.Config
			if cfgs, ok := record.config.Exts[languageName].(javaconfig.Configs); ok {
				pc = cfgs[lbl.Pkg]
			}
			eff, err := resolveEffective(lbl)
			_, retained := retainedModuleName(record)
			emit := false
			if err == nil && !retained && len(associates[lbl]) == 0 {
				if pc != nil && (pc.ModuleGranularity() == "scc" || pc.KotlinModuleName() != "") && jr.canEmitKotlinModuleName(record, pc, false) {
					emit = true
				} else if _, hasArtifact := jr.owningExportArtifactID(lbl); hasArtifact && hasFriendConsumer[lbl] && jr.canEmitKotlinModuleName(record, pc, true) {
					if p, ok := jr.components.Provider(lbl); ok && p.HasInternalDeclarations() {
						emit = true
					}
				}
			}
			modules[lbl] = kotlinModuleInfo{
				moduleID:            kotlinModuleID(pc, lbl),
				effectiveModuleName: eff,
				emitModuleName:      emit,
				conflict:            err,
			}
		}
		return modules
	}

	var registry provider.Registry
	hasRegistry := jr.components != nil
	if hasRegistry {
		registry = jr.components.Registry()
	}

	type managedPlanInputs struct {
		configs    javaconfig.Configs
		isTestRule bool
		pkgs       []types.PackageName
		deps       []string
	}
	planInputs := make(map[label.Label]managedPlanInputs, len(managed))
	for _, lbl := range allLabels {
		if !managed[lbl] {
			continue
		}
		record := rules[lbl]
		configs, _ := record.config.Exts[languageName].(javaconfig.Configs)
		pc := configs[lbl.Pkg]
		isTestRule := isTestRuleKind(record.config, pc, record.rule.Kind()) || ruleIsTestOnly(record.rule)
		pkgs := kotlinRulePackages(record)
		deps := jr.inferKotlinFriendDeps(registry, hasRegistry, lbl, record, pkgs, isTestRule)
		planInputs[lbl] = managedPlanInputs{
			configs:    configs,
			isTestRule: isTestRule,
			pkgs:       pkgs,
			deps:       deps,
		}
	}

	associates := make(map[label.Label][]label.Label, len(unmanagedAssociates)+len(managed))
	hasFriendConsumer := make(map[label.Label]bool)
	for lbl, assoc := range unmanagedAssociates {
		associates[lbl] = assoc
		for _, friend := range assoc {
			hasFriendConsumer[friend] = true
		}
	}
	for _, lbl := range allLabels {
		if !managed[lbl] {
			continue
		}
		if assoc := retainedRuleAssociates(rules[lbl].rule, c.RepoName, lbl); len(assoc) > 0 {
			associates[lbl] = assoc
			for _, friend := range assoc {
				hasFriendConsumer[friend] = true
			}
		}
	}
	if len(managed) == 0 {
		return resolveModules(associates, hasFriendConsumer), nil
	}
	// Seed shared-publication targets that can actually emit a generated
	// module_name with their artifact module name on the initial planning pass
	// (with retained kotlin_associates / # keep associates already seeded above
	// so inherited module names resolve before pruning) so a test or fixture
	// referencing multiple sibling libraries under the same export does not hit
	// a spurious multi-module conflict before those friend edges are discovered.
	// Targets without an actual friend consumer drop back to their default
	// module name on the first real resolution step.
	bootstrapHasFriendConsumer := make(map[label.Label]bool, len(allLabels))
	for _, lbl := range allLabels {
		record := rules[lbl]
		pc := configFor(record.config, lbl.Pkg)
		if hasFriendConsumer[lbl] || jr.canEmitKotlinModuleName(record, pc, true) {
			bootstrapHasFriendConsumer[lbl] = true
		}
	}
	modules := resolveModules(associates, bootstrapHasFriendConsumer)

	packageLookupFor := func(from label.Label) func(types.PackageName) []resolve.FindResult {
		if !hasRegistry {
			return nil
		}
		return func(pkg types.PackageName) []resolve.FindResult {
			var matches []resolve.FindResult
			for _, p := range registry.ProvidersForPackage(pkg) {
				if p.Label() == from || p.SourceSet() != productionSourceSet {
					continue
				}
				matches = append(matches, resolve.FindResult{Label: p.Label()})
			}
			return matches
		}
	}

	maxIterations := len(allLabels) + 2
	seenStates := map[[sha256.Size]byte]int{
		kotlinModuleStateDigest(allLabels, modules, associates): 0,
	}
	for iter := 1; iter <= maxIterations; iter++ {
		nextAssociates := make(map[label.Label][]label.Label, len(unmanagedAssociates)+len(managed))
		nextHasFriendConsumer := make(map[label.Label]bool)
		for lbl, assoc := range unmanagedAssociates {
			nextAssociates[lbl] = assoc
			for _, friend := range assoc {
				nextHasFriendConsumer[friend] = true
			}
		}
		for _, lbl := range allLabels {
			if !managed[lbl] {
				continue
			}
			record := rules[lbl]
			in := planInputs[lbl]
			plan := jr.planKotlinAssociates(kotlinFriendPlanInput{
				config:        record.config,
				configs:       in.configs,
				rule:          record.rule,
				from:          lbl,
				isTestRule:    in.isTestRule,
				deps:          in.deps,
				packages:      in.pkgs,
				packageLookup: packageLookupFor(lbl),
				modules:       modules,
			})
			if !plan.multiModuleConflict && len(plan.plannedFriends) > 0 {
				nextAssociates[lbl] = plan.plannedFriends
				for _, friend := range plan.plannedFriends {
					nextHasFriendConsumer[friend] = true
				}
			}
		}
		nextModules := resolveModules(nextAssociates, nextHasFriendConsumer)
		if kotlinModulesEqual(modules, nextModules) && labelSliceMapsEqual(associates, nextAssociates) {
			jr.kotlinModuleIterations = iter
			return nextModules, nil
		}
		digest := kotlinModuleStateDigest(allLabels, nextModules, nextAssociates)
		if prevIter, seen := seenStates[digest]; seen {
			return nil, fmt.Errorf("Kotlin module planning oscillated between iterations %d and %d", prevIter, iter)
		}
		seenStates[digest] = iter
		associates = nextAssociates
		modules = nextModules
	}
	return nil, fmt.Errorf("Kotlin module planning did not converge after %d iterations", maxIterations)
}

func (jr *Resolver) effectiveKotlinModuleName(lbl label.Label) (string, error) {
	return effectiveKotlinModuleNameFrom(jr.kotlinModules, lbl)
}

func (jr *Resolver) shouldEmitModuleName(lbl label.Label) (string, bool) {
	if info, ok := jr.kotlinModules[lbl]; ok && info.emitModuleName {
		return info.effectiveModuleName, true
	}
	return "", false
}

func (jr *Resolver) testSuiteHelperProvider(record providerRule, lbl label.Label) (provider.Provider, bool) {
	helperClasses, ok := record.rule.PrivateAttr(testSuiteHelperClassesKey).([]types.ClassName)
	if !ok || len(helperClasses) == 0 {
		return provider.Provider{}, false
	}
	helperLabel := label.New(lbl.Repo, lbl.Pkg, testHelperLibname(lbl.Name))
	helper := provider.ProviderInput{Label: helperLabel, Kind: "java_library", SourceSet: supportSourceSet,
		Provenance: provider.Source, TopLevelClasses: helperClasses}
	for _, class := range helperClasses {
		helper.Packages = append(helper.Packages, class.PackageName())
	}
	p, err := provider.NewProvider(helper)
	if err != nil {
		jr.lang.logger.Error().Err(err).Msg("could not record test suite helpers")
		jr.lang.hasHadErrors = true
		return provider.Provider{}, false
	}
	return p, true
}

func (jr *Resolver) subtreeExportEdges(registry provider.Registry) ([]component.Edge, error) {
	roots := make(map[string]label.Label)
	boundaries := make(map[string]bool)
	for lbl, record := range jr.providerRules {
		if classifierFor(record.config).hasRole(record.rule.Kind(), roleExport) {
			boundaries[lbl.Pkg] = true
			if isSubtreeExport(record.config, record.file, record.rule) {
				roots[lbl.Pkg] = lbl
			}
		}
	}
	if len(roots) == 0 {
		return nil, nil
	}
	ownerAt := func(directory string, sourceSet compilation.SourceSet) label.Label {
		for {
			if candidate, found := roots[directory]; found && jr.providerRules[candidate].facts.sourceSet == sourceSet {
				return candidate
			}
			if directory == "" || boundaries[directory] {
				return label.NoLabel
			}
			directory = path.Dir(directory)
			if directory == "." {
				directory = ""
			}
		}
	}
	owners := make(map[compilation.SourceSet]map[string]label.Label)
	for _, set := range []compilation.SourceSet{productionSourceSet, supportSourceSet} {
		owners[set] = make(map[string]label.Label)
		packages := make(map[string]*java.Package)
		dependencies := make(map[string][]string)
		for from, record := range jr.providerRules {
			if record.facts.sourceSet != set {
				continue
			}
			for _, facts := range record.facts.sources {
				directory := facts.Directory()
				imported := sorted_set.NewSortedSetFn(facts.ImportedClasses(), types.ClassNameLess)
				for _, candidate := range facts.DefaultImportSamePackageClasses() {
					imported.Add(candidate)
				}
				pkg := &java.Package{
					Name:                     facts.PackageName(),
					InternalClasses:          sorted_set.NewSortedSetFn(facts.InternalClasses(), types.ClassNameLess),
					ImportedClasses:          imported,
					AmbiguousInternalClasses: sorted_set.NewSortedSetFn(facts.AmbiguousInternalClasses(), types.ClassNameLess),
				}
				if owner := ownerAt(directory, set); owner != label.NoLabel {
					pkg.InternalAccessBoundary = owner.String()
				}
				packages[directory] = pkg
				source := record
				source.facts.sources = []compilation.SourceFacts{facts}
				for _, dependency := range jr.inferProviderDependencies(registry, from, source) {
					target := jr.providerRules[dependency]
					if target.facts.sourceSet == set {
						for _, owned := range target.facts.sources {
							dependencies[directory] = append(dependencies[directory], owned.Directory())
							samePackage := facts.PackageName() == owned.PackageName()
							if jr.siblingFixtureCompiler(source, target, samePackage) {
								if pkg.InternalAccessFriends == nil {
									pkg.InternalAccessFriends = make(map[string]bool)
								}
								pkg.InternalAccessFriends[owned.Directory()] = true
								if !samePackage {
									visibleTo := label.New("", from.Pkg, "__pkg__")
									jr.kotlinFriendVisibility[dependency] = appendLabelOnce(jr.kotlinFriendVisibility[dependency], visibleTo)
								}
							}
						}
					}
				}
			}
		}
		graph, err := scc.NewWithDependencies(packages, dependencies)
		if err != nil {
			return nil, err
		}
		for _, group := range graph.Groups() {
			owner := label.NoLabel
			for _, directory := range group.Dirs {
				if candidate := ownerAt(directory, set); candidate != label.NoLabel {
					if owner != label.NoLabel && owner != candidate {
						return nil, fmt.Errorf("SCC %v crosses java_export ownership boundaries %s and %s", group.Dirs, owner, candidate)
					}
					owner = candidate
				}
			}
			for _, directory := range group.Dirs {
				owners[set][directory] = owner
			}
		}
	}
	var edges []component.Edge
	for lbl, record := range jr.providerRules {
		additional := additionalExportKind(record.config, lbl.Pkg, record.rule.Kind())
		if classifierFor(record.config).hasRole(record.rule.Kind(), roleExport) || (!additional && !classifierFor(record.config).hasRole(record.rule.Kind(), roleSourceLibrary)) {
			continue
		}
		owner := label.NoLabel
		if additional {
			owner = ownerAt(lbl.Pkg, record.facts.sourceSet)
		}
		for _, facts := range record.facts.sources {
			candidate := owners[record.facts.sourceSet][facts.Directory()]
			if candidate == label.NoLabel {
				continue
			}
			if owner != label.NoLabel && owner != candidate {
				return nil, fmt.Errorf("compilation %s spans java_export ownership boundaries %s and %s", lbl, owner, candidate)
			}
			owner = candidate
		}
		if owner != label.NoLabel {
			edges = append(edges, component.Edge{From: owner, To: lbl, Kind: component.Containment}, component.Edge{From: owner, To: lbl, Kind: component.Export})
		}
	}
	return edges, nil
}

func registryWithTestSuiteHelpers(providers, helpers []provider.Provider) (provider.Registry, error) {
	registry, err := provider.NewRegistry(providers)
	if err != nil {
		return provider.Registry{}, err
	}
	count := len(providers)
	for _, helper := range helpers {
		existing, found := registry.Provider(helper.Label())
		sameHelper := found && existing.SourceSet() == supportSourceSet && kindSpecs[existing.Kind()].roles&roleSourceLibrary != 0
		// Retained sources own compiler and declaration facts. A matching name
		// alone cannot establish that cached suite classes describe that library.
		for _, class := range helper.TopLevelClasses() {
			sameHelper = sameHelper && slices.ContainsFunc(registry.ProvidersForClass(class), func(p provider.Provider) bool {
				return p.Label() == helper.Label()
			})
		}
		if !sameHelper {
			providers = append(providers, helper)
		}
	}
	if len(providers) == count {
		return registry, nil
	}
	return provider.NewRegistry(providers)
}

func (jr *Resolver) inferKotlinFriendDeps(registry provider.Registry, hasRegistry bool, from label.Label, record providerRule, pkgs []types.PackageName, isTestRule bool) []string {
	r := record.rule
	depLabels := sorted_set.NewSortedSetFn([]label.Label{}, sorted_set.LabelLess)
	exportLabels := sorted_set.NewSortedSetFn([]label.Label{}, sorted_set.LabelLess)
	var unparsed []string
	seenUnparsed := make(map[string]struct{})
	addLabelTo := func(target *sorted_set.SortedSet[label.Label], lbl label.Label) {
		if lbl == label.NoLabel {
			return
		}
		normalized := normalizeLabelPreference(lbl, record.config.RepoName, from)
		simplified := simplifyLabel(record.config.RepoName, normalized, from)
		if simplified.Relative && simplified.Name == r.Name() {
			return
		}
		target.Add(simplified)
	}
	addRawTo := func(target *sorted_set.SortedSet[label.Label], raw string) {
		if raw == "" {
			return
		}
		parsed, err := label.Parse(raw)
		if err != nil {
			if _, ok := seenUnparsed[raw]; !ok {
				seenUnparsed[raw] = struct{}{}
				unparsed = append(unparsed, raw)
			}
			return
		}
		addLabelTo(target, parsed)
	}

	// ensureKotlinExportsAreCompileDeps copies exports into deps before
	// populateAssociatesAttr runs for Kotlin libraries with sources.
	includesExports := isKotlinLibrary(record.config, r.Kind()) &&
		!(classifierFor(record.config).hasRole(r.Kind(), roleExport) && ruleHasNoSources(r))
	pc := configFor(record.config, from.Pkg)
	pruneCovered := jr.components != nil && pc != nil && pc.ResolveToJavaExports()
	isKotlinFriendConsumer := isTestOrFixtureRole(pc, r, isTestRule) && ruleHasKotlinSources(r)

	if r.PrivateAttr(providerImportsKey) != nil {
		// Generated rules resolve into fresh rules whose deps start from
		// plannedDeps plus resolved deps/exports; # keep entries on the
		// existing BUILD rule's deps/exports are merged only after Resolve
		// (and a # keep dep cannot be moved to associates without duplicating
		// it in both attrs). Mirror only the compile edges Resolve sees.
		for _, dep := range record.facts.plannedDeps {
			addRawTo(depLabels, dep)
		}
	} else {
		for _, dep := range r.AttrStrings("deps") {
			addRawTo(depLabels, dep)
		}
		if includesExports {
			for _, exp := range r.AttrStrings("exports") {
				addRawTo(exportLabels, exp)
			}
		}
	}

	var depOverrides map[label.Label]bool
	var exportOverrides map[label.Label]bool
	if hasRegistry {
		var friendPackages *sorted_set.SortedSet[types.PackageName]
		if isKotlinFriendConsumer {
			friendPackages = sorted_set.NewSortedSetFn(pkgs, types.PackageNameLess)
		}
		inferredDeps, overrides := jr.inferRuleDependenciesWithOverrides(registry, from, record, friendPackages, true)
		depOverrides = overrides
		for _, dep := range inferredDeps {
			addLabelTo(depLabels, dep)
		}
		if includesExports {
			inferredExports, overrides := jr.inferRuleExportDependenciesWithOverrides(registry, from, record, friendPackages)
			exportOverrides = overrides
			for _, exp := range inferredExports {
				addLabelTo(exportLabels, exp)
			}
		}
	}

	// Mirror populateAttr's setProviderLabelAttr pruning: rules without Kotlin
	// test/fixture friendship prune deps before populateAssociatesAttr, and exports
	// always prune before subtree members, re-exports, and ensureKotlinExportsAreCompileDeps.
	if pruneCovered && !isKotlinFriendConsumer {
		depLabels = jr.pruneCoveredProviderLabels(record.config, depLabels, from, depOverrides)
	}
	if includesExports {
		if pruneCovered {
			exportLabels = jr.pruneCoveredProviderLabels(record.config, exportLabels, from, exportOverrides)
		}
		if hasRegistry && jr.components != nil {
			if classifierFor(record.config).hasRole(r.Kind(), roleExport) && isSubtreeExport(record.config, record.file, r) {
				for _, member := range jr.components.Members(from) {
					if _, found := jr.providerRules[member]; found {
						addLabelTo(exportLabels, member)
					}
				}
			}
			if jr.isPublicBoundary(normalizeLabelPreference(from, record.config.RepoName, from)) {
				for _, edge := range jr.components.EdgesFrom(from) {
					if edge.Kind == component.ReExport {
						addLabelTo(exportLabels, edge.To)
					}
				}
			}
		}
		for _, exp := range exportLabels.SortedSlice() {
			depLabels.Add(exp)
		}
	}

	slices.Sort(unparsed)
	deps := make([]string, 0, depLabels.Len()+len(unparsed))
	for _, lbl := range depLabels.SortedSlice() {
		deps = append(deps, lbl.String())
	}
	deps = append(deps, unparsed...)
	return deps
}

// Published fixtures remain production providers, but their sibling main compiler
// is a directional friend. Establish this only for known Kotlin compiler contracts
// and source-set roots; a shared JVM package alone never grants friendship.
func (jr *Resolver) siblingFixtureCompiler(fixture, main providerRule, samePackage bool) bool {
	if !jr.nativeCompilerContract(fixture, "kt_jvm_library") || !jr.nativeCompilerContract(main, "kt_jvm_library") ||
		!ruleHasKotlinSources(fixture.rule) || !ruleHasKotlinSources(main.rule) {
		return false
	}
	fixtureConfig := configFor(fixture.config, fixture.file.Pkg)
	mainConfig := configFor(main.config, main.file.Pkg)
	if fixtureConfig == nil || path.Base(path.Clean(fixtureConfig.SourcesetRoot())) != "testFixtures" {
		return false
	}
	if samePackage {
		return mainConfig != nil && path.Clean(mainConfig.SourcesetRoot()) == siblingMainSourceset(fixtureConfig)
	}
	return crossPackageSiblingKotlinFriend(fixtureConfig, mainConfig)
}

func (jr *Resolver) inferProviderDependencies(registry provider.Registry, from label.Label, record providerRule) []label.Label {
	deps, _ := jr.inferRuleDependenciesWithOverrides(registry, from, record, nil, false)
	return deps
}

func (jr *Resolver) inferRuleDependenciesWithOverrides(registry provider.Registry, from label.Label, record providerRule, friendPackages *sorted_set.SortedSet[types.PackageName], includeResolveInput bool) ([]label.Label, map[label.Label]bool) {
	input := types.ResolveInput{
		ImportedPackageNames:            sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
		ImportedClasses:                 sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
		DefaultImportSamePackageClasses: sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
	}
	for _, source := range record.facts.sources {
		for _, pkg := range source.ImportedPackages() {
			input.ImportedPackageNames.Add(pkg)
		}
		for _, class := range source.ImportedClasses() {
			input.ImportedClasses.Add(class)
		}
		for _, candidate := range source.DefaultImportSamePackageClasses() {
			input.DefaultImportSamePackageClasses.Add(candidate)
		}
	}
	if includeResolveInput {
		if resolveInput, ok := record.rule.PrivateAttr(providerImportsKey).(types.ResolveInput); ok {
			if resolveInput.ImportedPackageNames != nil {
				for _, pkg := range resolveInput.ImportedPackageNames.SortedSlice() {
					input.ImportedPackageNames.Add(pkg)
				}
			}
			if resolveInput.ImportedClasses != nil {
				for _, class := range resolveInput.ImportedClasses.SortedSlice() {
					input.ImportedClasses.Add(class)
				}
			}
			if resolveInput.DefaultImportSamePackageClasses != nil {
				for _, candidate := range resolveInput.DefaultImportSamePackageClasses.SortedSlice() {
					input.DefaultImportSamePackageClasses.Add(candidate)
				}
			}
		}
	}
	return jr.inferDependenciesForInput(registry, from, record, "deps", input, friendPackages)
}

func (jr *Resolver) inferRuleExportDependenciesWithOverrides(registry provider.Registry, from label.Label, record providerRule, friendPackages *sorted_set.SortedSet[types.PackageName]) ([]label.Label, map[label.Label]bool) {
	input := types.ResolveInput{
		ImportedPackageNames:            sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
		ImportedClasses:                 sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
		DefaultImportSamePackageClasses: sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
	}
	for _, source := range record.facts.sources {
		for _, class := range source.ExportedClasses() {
			input.ImportedClasses.Add(class)
		}
		for _, candidate := range source.DefaultImportSamePackageExportedClasses() {
			input.DefaultImportSamePackageClasses.Add(candidate)
		}
	}
	if resolveInput, ok := record.rule.PrivateAttr(providerImportsKey).(types.ResolveInput); ok {
		if resolveInput.ExportedPackageNames != nil {
			for _, pkg := range resolveInput.ExportedPackageNames.SortedSlice() {
				input.ImportedPackageNames.Add(pkg)
			}
		}
		if resolveInput.ExportedClassNames != nil {
			for _, class := range resolveInput.ExportedClassNames.SortedSlice() {
				input.ImportedClasses.Add(class)
			}
		}
		if resolveInput.DefaultImportSamePackageExportedClasses != nil {
			for _, candidate := range resolveInput.DefaultImportSamePackageExportedClasses.SortedSlice() {
				input.DefaultImportSamePackageClasses.Add(candidate)
			}
		}
	}
	if input.ImportedPackageNames.Len() == 0 && input.ImportedClasses.Len() == 0 && input.DefaultImportSamePackageClasses.Len() == 0 {
		return nil, nil
	}
	return jr.inferDependenciesForInput(registry, from, record, "exports", input, friendPackages)
}

func (jr *Resolver) inferDependenciesForInput(registry provider.Registry, from label.Label, record providerRule, attr string, input types.ResolveInput, friendPackages *sorted_set.SortedSet[types.PackageName]) ([]label.Label, map[label.Label]bool) {
	explicit, input := exportDependencies(record.config, from, nil, input)
	overrides := make(map[label.Label]bool, len(explicit))
	for _, lbl := range explicit {
		overrides[normalizeLabelPreference(lbl, record.config.RepoName, from)] = true
	}
	dependencies := sorted_set.NewSortedSetFn(explicit, sorted_set.LabelLess)
	pc := configFor(record.config, from.Pkg)
	if friendPackages != nil && pc != nil && jr.components != nil {
		pc = jr.configWithoutProviderArtifact(pc, from)
		if pc != nil && pc.SourcesetRoot() != "" {
			root := path.Clean(pc.SourcesetRoot())
			if base := path.Base(root); base == "test" || base == "testFixtures" {
				configs, _ := record.config.Exts[languageName].(javaconfig.Configs)
				mainRoot := path.Join(path.Dir(root), "main")
				var pubs []label.Label
				for _, mainLbl := range jr.providersForSourcesetRoot(configs, mainRoot) {
					pubs = append(pubs, jr.publicationsForProvider(mainLbl, true)...)
				}
				pc = jr.excludePublicationArtifacts(pc, pubs)
			}
		}
	}
	var preferences map[label.Label]struct{}
	if record.preferences != nil {
		preferences = record.preferences[attr]
	}
	if preferences == nil && record.rule != nil && record.config != nil {
		preferences = collectExistingLabelPreferences(record.rule, attr, record.config.RepoName, from)
	}
	var plannedLabels map[label.Label]struct{}
	if record.config != nil && len(record.facts.plannedDeps) > 0 {
		plannedLabels = collectLabelPreferences(record.facts.plannedDeps, record.config.RepoName, from)
	}
	addOwner := func(owners []provider.Provider, importedPkg types.PackageName, allowDisambiguation bool) {
		filtered := make([]provider.Provider, 0, len(owners))
		hasSelf := false
		for _, p := range owners {
			if friendPackages != nil {
				if p.Label() == from || p.SourceSet() != productionSourceSet {
					continue
				}
			} else if record.facts.sourceSet == productionSourceSet && p.SourceSet() != productionSourceSet {
				continue
			}
			if p.Label() == from {
				hasSelf = true
			}
			filtered = append(filtered, p)
		}
		if len(filtered) == 0 || hasSelf {
			return
		}
		var owner label.Label
		if len(filtered) == 1 {
			owner = filtered[0].Label()
		} else if allowDisambiguation {
			var planned []label.Label
			if len(plannedLabels) > 0 {
				for _, p := range filtered {
					if _, found := plannedLabels[normalizeLabelPreference(p.Label(), record.config.RepoName, from)]; found {
						planned = append(planned, p.Label())
					}
				}
			}
			if len(planned) == 1 {
				owner = planned[0]
			} else if len(planned) == 0 && len(preferences) > 0 {
				candidateLabels := make([]label.Label, 0, len(filtered))
				for _, p := range filtered {
					candidateLabels = append(candidateLabels, p.Label())
				}
				owner = jr.preferredExistingProviderCandidate(candidateLabels, preferences, record.config, pc, from)
			}
			if owner == label.NoLabel {
				return
			}
		} else {
			if jr.components != nil && pc != nil && pc.ResolveToJavaExports() {
				matches := make([]resolve.FindResult, 0, len(filtered))
				for _, p := range filtered {
					matches = append(matches, resolve.FindResult{Label: p.Label()})
				}
				var projected []resolve.FindResult
				if friendPackages != nil {
					projected = jr.projectImportProviders(record.config, pc, matches, from, friendPackages, importedPkg)
				} else {
					projected = jr.projectProviders(matches, record.config.RepoName, from)
				}
				if len(projected) == 1 && projected[0].Label != from {
					dependencies.Add(projected[0].Label)
				}
			}
			return
		}
		if jr.components != nil && pc != nil && pc.ResolveToJavaExports() {
			if friendPackages != nil {
				projected := jr.projectImportProviders(record.config, pc, []resolve.FindResult{{Label: owner}}, from, friendPackages, importedPkg)
				if len(projected) == 1 {
					owner = projected[0].Label
				}
			} else {
				owner = jr.projectProviders([]resolve.FindResult{{Label: owner}}, record.config.RepoName, from)[0].Label
			}
		}
		dependencies.Add(owner)
	}
	namedPackages := make(map[types.PackageName]bool)
	for _, class := range input.ImportedClasses.SortedSlice() {
		namedPackages[class.PackageName()] = true
		owners := registry.ProvidersForClass(class)
		fromPackageFallback := false
		if len(owners) == 0 {
			// Exact Maven ownership pre-empts an enclosing workspace class.
			if pc != nil {
				if exact, ok := jr.lang.mavenResolverFor(pc).(maven.ExactClassResolver); ok {
					owner, err := exact.ResolveExactClass(class, pc.ExcludedArtifacts(), pc.MavenRepositoryName())
					if err == nil && owner != label.NoLabel {
						continue
					}
				}
			}
			for _, enclosing := range class.EnclosingClassNames() {
				owners = registry.ProvidersForClass(enclosing)
				if len(owners) > 0 {
					break
				}
			}
		}
		if len(owners) == 0 {
			// Package neighbours are a fallback only after Maven ownership misses.
			if pc != nil {
				if mavenResolver := jr.lang.mavenResolverFor(pc); mavenResolver != nil {
					mavenOwner, err := mavenResolver.ResolveClass(class, pc.ExcludedArtifacts(), pc.MavenRepositoryName())
					if err != nil || mavenOwner != label.NoLabel {
						continue
					}
					mavenOwner, err = jr.resolveMavenWholePackageClass(pc, class)
					if err != nil || mavenOwner != label.NoLabel {
						continue
					}
				}
			}
			for _, candidatePkg := range class.CandidatePackageNames() {
				owners = registry.ProvidersForPackage(candidatePkg)
				if len(owners) > 0 {
					break
				}
			}
			fromPackageFallback = true
		}
		addOwner(owners, class.PackageName(), !fromPackageFallback)
	}
	if input.DefaultImportSamePackageClasses != nil {
		for _, candidate := range input.DefaultImportSamePackageClasses.SortedSlice() {
			if owners := registry.ProvidersForClass(candidate); len(owners) > 0 {
				addOwner(owners, candidate.PackageName(), true)
			}
		}
	}
	for _, pkg := range input.ImportedPackageNames.SortedSlice() {
		if !namedPackages[pkg] {
			addOwner(registry.ProvidersForPackage(pkg), pkg, false)
		}
	}
	return dependencies.SortedSlice(), overrides
}

// Gazelle's inverseMapKindResolver passes Imports a shallow copy whose Kind()
// has been unmapped back to the source kind, while record.file.Rules retains
// the mapped kind that FixLoads and Bazel evaluate.
func effectiveRuleKind(record providerRule) string {
	if record.file != nil && record.rule != nil {
		for _, r := range record.file.Rules {
			if r == record.rule {
				return r.Kind()
			}
		}
		if name := record.rule.Name(); name != "" {
			for _, r := range record.file.Rules {
				if r.Name() == name {
					return r.Kind()
				}
			}
		}
	}
	if record.rule != nil {
		return record.rule.Kind()
	}
	return ""
}

type loadFixerTable struct {
	knownFiles    map[string]struct{}
	knownSymbols  map[string]string
	ruleCount     int
	kindMapLen    int
	baseLoadCount int
	rules         map[*rule.Rule]struct{}
}

type loadFixerCacheKey struct {
	file   *rule.File
	config *config.Config
}

func (jr *Resolver) loadFixerTableFor(record providerRule) loadFixerTable {
	var lang *javaLang
	if jr != nil {
		lang = jr.lang
	}
	baseLoads := registeredManagedLoads(record.config, lang)
	kindMapLen := 0
	if record.config != nil {
		kindMapLen = len(record.config.KindMap)
	}
	if jr != nil && record.file != nil {
		key := loadFixerCacheKey{file: record.file, config: record.config}
		entry, ok := jr.loadFixerTables[key]
		if !ok || entry.ruleCount != len(record.file.Rules) || entry.kindMapLen != kindMapLen || entry.baseLoadCount != len(baseLoads) {
			applied, rules := fileAppliedKindMappings(record.file, record.config)
			knownFiles, knownSymbols := effectiveLoadFixerTable(baseLoads, applied)
			entry = loadFixerTable{
				knownFiles:    knownFiles,
				knownSymbols:  knownSymbols,
				ruleCount:     len(record.file.Rules),
				kindMapLen:    kindMapLen,
				baseLoadCount: len(baseLoads),
				rules:         rules,
			}
			if jr.loadFixerTables == nil {
				jr.loadFixerTables = make(map[loadFixerCacheKey]loadFixerTable)
			}
			jr.loadFixerTables[key] = entry
		}
		if kindMapLen == 0 {
			return entry
		}
		if _, inFile := entry.rules[record.rule]; inFile {
			facts, _ := record.rule.PrivateAttr(providerFactsKey).(generatedProviderFacts)
			if record.facts.kind == "" || record.facts.kind == facts.kind {
				return entry
			}
		}
	}
	knownFiles, knownSymbols := effectiveLoadFixerTable(baseLoads, appliedKindMappings(record))
	return loadFixerTable{knownFiles: knownFiles, knownSymbols: knownSymbols}
}

// Only recognised producer contracts establish actual compiler labels. A mapped
// semantic kind may describe an arbitrary macro with different internals.
//
// Gazelle runs merger.FixLoads only at emission time, after Imports and Resolve.
// Evaluate the effective post-FixLoads load so newly generated, transitioned,
// and map_kind-remapped rules agree between pass 1 and pass 2.
func (jr *Resolver) nativeCompilerContract(record providerRule, kind string) bool {
	return nativeCompilerContractWithTable(record, kind, jr.loadFixerTableFor(record))
}

func nativeCompilerContract(record providerRule, kind string) bool {
	baseLoads := registeredManagedLoads(record.config, nil)
	knownFiles, knownSymbols := effectiveLoadFixerTable(baseLoads, appliedKindMappings(record))
	return nativeCompilerContractWithTable(record, kind, loadFixerTable{
		knownFiles:   knownFiles,
		knownSymbols: knownSymbols,
	})
}

func nativeCompilerContractWithTable(record providerRule, kind string, table loadFixerTable) bool {
	ruleKind := effectiveRuleKind(record)
	_, hasFacts := record.rule.PrivateAttr(providerFactsKey).(generatedProviderFacts)
	generated := hasFacts && (record.facts.kind == kind || ruleKind == kind)
	managedLoad, hasManagedLoad := managedLoadForRule(record, kind, ruleKind, table.knownSymbols)

	if record.file != nil {
		for _, load := range record.file.Loads {
			for _, symbol := range load.SymbolPairs() {
				if symbol.To != ruleKind {
					continue
				}
				_, managedFile := table.knownFiles[load.Name()]
				if generated && symbol.From == symbol.To && hasManagedLoad && managedFile {
					return isNativeCompilerLoad(managedLoad, symbol.From, kind)
				}
				return isNativeCompilerLoad(load.Name(), symbol.From, kind)
			}
		}
	}
	// Newly generated or transitioned rules receive their load only when FixLoads runs at emission.
	if generated && hasManagedLoad {
		return isNativeCompilerLoad(managedLoad, ruleKind, kind)
	}
	return false
}

func isNativeCompilerLoad(loadFile, symbolFrom, kind string) bool {
	if symbolFrom != kind {
		return false
	}
	switch loadFile {
	case "@rules_jvm_external//:kt_defs.bzl":
		return kind == "kt_jvm_export"
	case "@contrib_rules_jvm//java:defs.bzl", "@rules_jvm_external//:defs.bzl":
		return kind == "java_export"
	case "@rules_kotlin//kotlin:jvm.bzl":
		return kind == "kt_jvm_library"
	}
	return false
}

func lookupMappedKind(kindMap map[string]config.MappedKind, kind string) (config.MappedKind, bool) {
	if len(kindMap) == 0 {
		return config.MappedKind{}, false
	}
	var last config.MappedKind
	found := false
	for i := 0; i <= len(kindMap); i++ {
		mapped, ok := kindMap[kind]
		if !ok {
			return last, found
		}
		last = mapped
		found = true
		if mapped.KindName == kind {
			return last, true
		}
		kind = mapped.KindName
	}
	return config.MappedKind{}, false
}

// fileAppliedKindMappings collects the KindMap replacements that Gazelle's update
// phase applies to rules in file, in rule order, along with the set of rule pointers
// covered by the file.
func fileAppliedKindMappings(file *rule.File, cfg *config.Config) ([]config.MappedKind, map[*rule.Rule]struct{}) {
	if file == nil || cfg == nil || len(cfg.KindMap) == 0 {
		return nil, nil
	}
	var applied []config.MappedKind
	add := func(kind string) {
		if kind == "" {
			return
		}
		if mapped, ok := lookupMappedKind(cfg.KindMap, kind); ok {
			applied = append(applied, mapped)
		}
	}
	rules := make(map[*rule.Rule]struct{}, len(file.Rules))
	for _, r := range file.Rules {
		rules[r] = struct{}{}
		if facts, ok := r.PrivateAttr(providerFactsKey).(generatedProviderFacts); ok && facts.kind != "" {
			add(facts.kind)
		}
		add(r.Kind())
		if args := r.Args(); len(args) > 0 {
			if ident, ok := args[0].(*build.Ident); ok {
				add(ident.Name)
			}
		}
	}
	return applied, rules
}

// appliedKindMappings collects the KindMap replacements that Gazelle's update
// phase applies to rules in record's BUILD file, in rule order.
func appliedKindMappings(record providerRule) []config.MappedKind {
	if record.config == nil || len(record.config.KindMap) == 0 {
		return nil
	}
	var applied []config.MappedKind
	add := func(kind string) {
		if kind == "" {
			return
		}
		if mapped, ok := lookupMappedKind(record.config.KindMap, kind); ok {
			applied = append(applied, mapped)
		}
	}
	seenRule := false
	if record.file != nil {
		for _, r := range record.file.Rules {
			matchesRecord := r == record.rule || (record.rule != nil && record.rule.Name() != "" && r.Name() == record.rule.Name())
			if matchesRecord {
				seenRule = true
			}
			if facts, ok := r.PrivateAttr(providerFactsKey).(generatedProviderFacts); ok && facts.kind != "" {
				add(facts.kind)
			} else if matchesRecord && record.facts.kind != "" {
				add(record.facts.kind)
			}
			add(r.Kind())
			if matchesRecord && record.rule != nil && record.rule.Kind() != r.Kind() {
				add(record.rule.Kind())
			}
			if args := r.Args(); len(args) > 0 {
				if ident, ok := args[0].(*build.Ident); ok {
					add(ident.Name)
				}
			}
		}
	}
	if !seenRule && record.rule != nil {
		if facts, ok := record.rule.PrivateAttr(providerFactsKey).(generatedProviderFacts); ok && facts.kind != "" {
			add(facts.kind)
		}
		add(record.rule.Kind())
	}
	return applied
}

// effectiveLoadFixerTable models Gazelle's applyKindMappings + merger.NewLoadFixer
// precedence: base loads come from the active languages in registration order,
// each applied KindMap entry merges into an existing LoadInfo at its original
// index or appends a new entry at the end, and later entries win when
// populating knownSymbols.
func effectiveLoadFixerTable(baseLoads []rule.LoadInfo, applied []config.MappedKind) (map[string]struct{}, map[string]string) {
	knownLoads := make([]rule.LoadInfo, 0, len(baseLoads)+len(applied))
	for _, li := range baseLoads {
		knownLoads = append(knownLoads, rule.LoadInfo{
			Name:    li.Name,
			Symbols: append([]string(nil), li.Symbols...),
		})
	}
	for _, mapped := range applied {
		if mapped.KindName == "" {
			continue
		}
		merged := false
		for i := range knownLoads {
			if knownLoads[i].Name == mapped.KindLoad {
				knownLoads[i].Symbols = append(knownLoads[i].Symbols, mapped.KindName)
				merged = true
				break
			}
		}
		if !merged {
			knownLoads = append(knownLoads, rule.LoadInfo{
				Name:    mapped.KindLoad,
				Symbols: []string{mapped.KindName},
			})
		}
	}
	knownFiles := make(map[string]struct{}, len(knownLoads))
	knownSymbols := make(map[string]string)
	for _, li := range knownLoads {
		if li.Name != "" {
			knownFiles[li.Name] = struct{}{}
		}
		for _, sym := range li.Symbols {
			knownSymbols[sym] = li.Name
		}
	}
	return knownFiles, knownSymbols
}

func managedLoadForRule(record providerRule, kind, ruleKind string, knownSymbols map[string]string) (string, bool) {
	// If the rule's generated kind or target kind is mapped in KindMap to a
	// different kind name, do not fall back to the stock load for kind.
	if record.config != nil {
		if record.facts.kind != "" {
			if mapped, ok := lookupMappedKind(record.config.KindMap, record.facts.kind); ok && mapped.KindName != ruleKind {
				return "", false
			}
		}
		if mapped, ok := lookupMappedKind(record.config.KindMap, kind); ok && mapped.KindName != ruleKind {
			return "", false
		}
	}
	managedLoad, ok := knownSymbols[ruleKind]
	if !ok || managedLoad == "" {
		return "", false
	}
	return managedLoad, true
}

func ruleLabelAttrs(r *rule.Rule, attr string, from label.Label) []label.Label {
	var labels []label.Label
	for _, raw := range r.AttrStrings(attr) {
		parsed, err := label.Parse(raw)
		if err == nil {
			labels = append(labels, parsed.Abs(from.Repo, from.Pkg))
		}
	}
	return labels
}
