package gazelle

import (
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/javaconfig"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/compilation"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/java"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/javaparser"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/sorted_set"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/bazelbuild/bazel-gazelle/config"
	"github.com/bazelbuild/bazel-gazelle/label"
	"github.com/bazelbuild/bazel-gazelle/resolve"
)

const (
	productionSourceSet compilation.SourceSet = "production"
	supportSourceSet    compilation.SourceSet = "support"
	testSourceSet       compilation.SourceSet = "test"
)

func sourceSetForPackage(cfg *javaconfig.Config, pkg *java.Package) compilation.SourceSet {
	if pkg.TestPackage {
		return testSourceSet
	}
	if cfg.TestOnly() {
		return supportSourceSet
	}
	return productionSourceSet
}

func (l *javaLang) recordSourceFacts(c *config.Config, rel string, cfg *javaconfig.Config, pkg *java.Package) error {
	sourceSet := sourceSetForPackage(cfg, pkg)
	pkg.InternalAccessBoundary = l.internalAccessBoundary(c, rel, sourceSet)
	facts, err := javaparser.SourceFactsFromPackage(rel, sourceSet, pkg)
	if err != nil {
		return err
	}
	l.sourceFacts[rel] = facts
	return nil
}

func (l *javaLang) internalAccessBoundary(c *config.Config, directory string, sourceSet compilation.SourceSet) string {
	cfgs := c.Exts[languageName].(javaconfig.Configs)
	kinds := classifierFor(c)
	for {
		if file := l.buildFiles[directory]; file != nil {
			if export := subtreeExport(c, directory, file); export != nil {
				exportSourceSet := productionSourceSet
				if cfgs[directory].TestOnly() || ruleIsTestOnly(export) {
					exportSourceSet = supportSourceSet
				}
				if exportSourceSet == sourceSet {
					return label.New("", directory, export.Name()).String()
				}
			}
			for _, r := range file.Rules {
				if kinds.hasRole(r.Kind(), roleExport) {
					return ""
				}
			}
		}
		if directory == "" {
			return ""
		}
		directory = path.Dir(directory)
		if directory == "." {
			directory = ""
		}
	}
}

func (l *javaLang) buildCompilationPlan(c *config.Config, root, granularity string) (compilation.CompilationPlan, error) {
	cfgs := c.Exts[languageName].(javaconfig.Configs)
	var strategy compilation.Strategy
	switch granularity {
	case "package":
		strategy = compilation.PackageStrategy()
	case "module":
		strategy = compilation.ModuleStrategy()
	case "scc":
		strategy = compilation.SCCStrategy()
	default:
		return compilation.CompilationPlan{}, fmt.Errorf("unknown Java module granularity %q", granularity)
	}
	request := compilation.PlanRequest{
		Root: root,
		SourceSets: []compilation.SourceSetInput{
			{Name: productionSourceSet},
			{Name: supportSourceSet, Dependencies: []compilation.SourceSet{productionSourceSet}},
			{Name: testSourceSet, Dependencies: []compilation.SourceSet{productionSourceSet, supportSourceSet}},
		},
	}
	addFacts := func(facts compilation.SourceFacts) {
		request.Facts = append(request.Facts, facts.WithInternalAccessBoundary(l.internalAccessBoundary(c, facts.Directory(), facts.SourceSet())))
	}
	if granularity == "package" {
		if facts, exists := l.sourceFacts[root]; exists {
			addFacts(facts)
		}
	} else {
		for directory, facts := range l.sourceFacts {
			if isOwnedByModuleRoot(cfgs, directory, root) {
				addFacts(facts)
			}
		}
	}
	if cfg := cfgs[root]; cfg != nil && cfg.GenerateResources() && cfg.SourcesetRoot() != "" && c.RepoRoot != "" {
		resourcesPath := path.Join(cfg.SourcesetRoot(), "resources")
		if root == "" || resourcesPath == root || strings.HasPrefix(resourcesPath, root+"/") {
			facts, owned, err := compilation.DiscoverResourceFacts(c.RepoRoot, resourcesPath, resourceSourceSet(cfg))
			if err != nil {
				return compilation.CompilationPlan{}, err
			}
			if owned {
				request.Resources = append(request.Resources, facts)
			}
		}
	}
	return strategy.Plan(request)
}

func resourceSourceSet(cfg *javaconfig.Config) compilation.SourceSet {
	if cfg != nil && cfg.TestOnly() {
		return supportSourceSet
	}
	return productionSourceSet
}

func sourceSetPlan(plan compilation.CompilationPlan, name compilation.SourceSet) compilation.SourceSetPlan {
	set, _ := plan.SourceSet(name)
	return set
}

// A class override must not suppress another import's edge to the same package.
func hasUnoverriddenPlannedImport(c *config.Config, unit, dependency compilation.CompilationUnit, knownClasses, ownedClasses map[string]bool) bool {
	packages := make(map[types.PackageName]bool)
	for _, pkg := range dependency.Packages() {
		packages[pkg] = true
	}
	needsPackage := func(pkg types.PackageName) bool {
		if !packages[pkg] {
			return false
		}
		_, overridden := resolve.FindRuleWithOverride(c, resolve.ImportSpec{Lang: languageName, Imp: pkg.Name}, languageName)
		return !overridden
	}
	matcher := plannedImportMatcher{
		c:            c,
		needsPackage: needsPackage,
		knownClasses: knownClasses,
		ownedClasses: ownedClasses,
	}
	for _, fact := range unit.Facts() {
		namedPackages := make(map[types.PackageName]bool)
		for _, imported := range fact.ImportedClasses() {
			namedPackages[imported.PackageName()] = true
			if matcher.matches(imported) {
				return true
			}
		}
		for _, pkg := range fact.ImportedPackages() {
			if !namedPackages[pkg] && needsPackage(pkg) {
				return true
			}
		}
	}
	return false
}

type plannedImportMatcher struct {
	c            *config.Config
	needsPackage func(types.PackageName) bool
	knownClasses map[string]bool
	ownedClasses map[string]bool
}

func (m plannedImportMatcher) matches(imported types.ClassName) bool {
	if !anyCandidatePackageMatches(imported, m.needsPackage) {
		return false
	}
	if _, overridden := findClassRuleWithOverride(m.c, imported); overridden {
		return false
	}
	name := resolveKnownEnclosingClassName(imported, m.knownClasses)
	return m.ownedClasses[name] || !m.knownClasses[name]
}

func anyCandidatePackageMatches(imported types.ClassName, predicate func(types.PackageName) bool) bool {
	for _, candidatePkg := range imported.CandidatePackageNames() {
		if predicate(candidatePkg) {
			return true
		}
	}
	return false
}

func resolveKnownEnclosingClassName(imported types.ClassName, knownClasses map[string]bool) string {
	name := imported.FullyQualifiedClassName()
	if knownClasses[name] {
		return name
	}
	for _, enclosing := range imported.EnclosingClassNames() {
		if knownClasses[enclosing.FullyQualifiedClassName()] {
			return enclosing.FullyQualifiedClassName()
		}
	}
	return name
}

// Users maintain kept references, so they do not constrain planned names.
func plannedLibraryNames(cfg *javaconfig.Config, plan compilation.CompilationPlan) map[string]string {
	names := make(map[string]string)
	used := make(map[string]bool)
	for _, unit := range plan.Units() {
		if unit.SourceSet() == testSourceSet {
			continue
		}
		basename := unit.Name()
		if cfg.ModuleGranularity() != "scc" {
			basename = filepath.Base(plan.Root())
		}
		name := cfg.MapLibraryName(basename)
		if unit.SourceSet() == supportSourceSet && used[name] {
			base := name + "-test-support"
			name = base
			for suffix := 2; used[name]; suffix++ {
				name = fmt.Sprintf("%s-%d", base, suffix)
			}
		}
		names[unit.ID()] = name
		used[name] = true
	}
	return names
}

func plannedDependencies(c *config.Config, plan compilation.CompilationPlan, names map[string]string) map[string][]string {
	units := make(map[string]compilation.CompilationUnit)
	classesByUnit := make(map[string]map[string]bool)
	classesBySourceSet := make(map[compilation.SourceSet]map[string]bool)
	for _, unit := range plan.Units() {
		units[unit.ID()] = unit
		classes := make(map[string]bool)
		for name := range unit.PerClassMetadata() {
			classes[name] = true
		}
		for _, class := range append(unit.DeclaredClasses(), unit.InternalClasses()...) {
			classes[class.FullyQualifiedClassName()] = true
		}
		classesByUnit[unit.ID()] = classes
		if classesBySourceSet[unit.SourceSet()] == nil {
			classesBySourceSet[unit.SourceSet()] = make(map[string]bool)
		}
		for name := range classes {
			classesBySourceSet[unit.SourceSet()][name] = true
		}
	}
	visibleClasses := make(map[compilation.SourceSet]map[string]bool)
	for _, set := range plan.SourceSets() {
		classes := make(map[string]bool)
		for _, visible := range append([]compilation.SourceSet{set.Name()}, set.Dependencies()...) {
			for name := range classesBySourceSet[visible] {
				classes[name] = true
			}
		}
		visibleClasses[set.Name()] = classes
	}
	deps := make(map[string][]string)
	for _, edge := range plan.Edges() {
		name, emitted := names[edge.To()]
		if !emitted {
			continue
		}
		from := units[edge.From()]
		if hasUnoverriddenPlannedImport(c, from, units[edge.To()], visibleClasses[from.SourceSet()], classesByUnit[edge.To()]) {
			deps[edge.From()] = append(deps[edge.From()], ":"+name)
		}
	}
	return deps
}

// Export traversal must see the same override precedence as dependency resolution.
func exportDependencies(c *config.Config, from label.Label, planned []string, input types.ResolveInput) ([]label.Label, types.ResolveInput) {
	dependencies := sorted_set.NewSortedSetFn([]label.Label{}, sorted_set.LabelLess)
	add := func(dependency label.Label) {
		dependency = normalizeLabelPreference(dependency, c.RepoName, from)
		if dependency.Repo == "" && dependency != from {
			dependencies.Add(dependency)
		}
	}
	for _, dependency := range planned {
		parsed, _ := label.Parse(dependency)
		add(parsed)
	}
	packages, classes := input.ImportedPackageNames, input.ImportedClasses
	input.ImportedPackageNames = sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
	input.ImportedClasses = sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
	input.DefaultImportSamePackageClasses = extractDefaultImportOverrides(c, input.DefaultImportSamePackageClasses, add)
	namedPackages := make(map[types.PackageName]bool)
	for _, class := range classes.SortedSlice() {
		namedPackages[class.PackageName()] = true
		if override, found := findClassRuleWithOverride(c, class); found {
			add(override)
		} else if override, found := findPackageRuleWithOverride(c, class); found {
			add(override)
		} else {
			input.ImportedClasses.Add(class)
			input.ImportedPackageNames.Add(class.PackageName())
		}
	}
	for _, pkg := range packages.SortedSlice() {
		if !namedPackages[pkg] {
			if override, found := resolve.FindRuleWithOverride(c, resolve.ImportSpec{Lang: languageName, Imp: pkg.Name}, languageName); found {
				add(override)
			} else {
				input.ImportedPackageNames.Add(pkg)
			}
		}
	}
	return dependencies.SortedSlice(), input
}

func extractDefaultImportOverrides(c *config.Config, candidates *sorted_set.SortedSet[types.ClassName], add func(label.Label)) *sorted_set.SortedSet[types.ClassName] {
	remaining := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
	if candidates == nil {
		return remaining
	}
	for _, class := range candidates.SortedSlice() {
		if override, found := findClassRuleWithOverride(c, class); found {
			add(override)
		} else {
			remaining.Add(class)
		}
	}
	return remaining
}
