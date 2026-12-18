// Package compilation turns immutable JVM source facts into compilation units.
package compilation

import (
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/java"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/scc"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/sorted_set"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
)

// PlanRequest contains a snapshot for each directory and source set under Root.
// The caller selects which directories belong to this compilation.
// Resources records files owned by each source set separately from JVM sources.
// Every included fact must belong to a declared source set.
type PlanRequest struct {
	Root       string
	SourceSets []SourceSetInput
	Facts      []SourceFacts
	Resources  []ResourceFacts
}

// Strategy plans compilation units at one granularity.
type Strategy interface {
	Plan(PlanRequest) (CompilationPlan, error)
}

type granularity uint8

const (
	packageGranularity granularity = iota
	moduleGranularity
	sccGranularity
)

type planningStrategy struct {
	granularity granularity
}

func PackageStrategy() Strategy { return planningStrategy{granularity: packageGranularity} }
func ModuleStrategy() Strategy  { return planningStrategy{granularity: moduleGranularity} }
func SCCStrategy() Strategy     { return planningStrategy{granularity: sccGranularity} }

// CompilationUnit is an immutable set of sources compiled together.
type CompilationUnit struct {
	id                      string
	name                    string
	root                    string
	sourceSet               SourceSet
	facts                   []SourceFacts
	dependencies            []string
	files                   []string
	packages                []types.PackageName
	mainClasses             []types.ClassName
	perClassMetadata        map[string]PerClassMetadata
	importedPackages        []types.PackageName
	imported                []types.ClassName
	exported                []types.ClassName
	internal                []types.ClassName
	declared                []types.ClassName
	hasInternalDeclarations bool
}

func (u CompilationUnit) ID() string                     { return u.id }
func (u CompilationUnit) Name() string                   { return u.name }
func (u CompilationUnit) Root() string                   { return u.root }
func (u CompilationUnit) SourceSet() SourceSet           { return u.sourceSet }
func (u CompilationUnit) Facts() []SourceFacts           { return clone(u.facts) }
func (u CompilationUnit) Dependencies() []string         { return clone(u.dependencies) }
func (u CompilationUnit) Files() []string                { return clone(u.files) }
func (u CompilationUnit) Packages() []types.PackageName  { return clone(u.packages) }
func (u CompilationUnit) MainClasses() []types.ClassName { return clone(u.mainClasses) }
func (u CompilationUnit) PerClassMetadata() map[string]PerClassMetadata {
	return cloneMetadataMap(u.perClassMetadata)
}
func (u CompilationUnit) ImportedPackages() []types.PackageName {
	return clone(u.importedPackages)
}
func (u CompilationUnit) ImportedClasses() []types.ClassName { return clone(u.imported) }
func (u CompilationUnit) ExportedClasses() []types.ClassName { return clone(u.exported) }
func (u CompilationUnit) InternalClasses() []types.ClassName { return clone(u.internal) }
func (u CompilationUnit) DeclaredClasses() []types.ClassName { return clone(u.declared) }
func (u CompilationUnit) HasInternalDeclarations() bool      { return u.hasInternalDeclarations }

// SourceSetPlan retains sources, resources and compilation units for one source set.
type SourceSetPlan struct {
	name         SourceSet
	dependencies []SourceSet
	facts        []SourceFacts
	resources    []ResourceFacts
	units        []CompilationUnit
}

func (p SourceSetPlan) Name() SourceSet { return p.name }

// Dependencies retains declared relationships, including resource-only sets.
func (p SourceSetPlan) Dependencies() []SourceSet  { return clone(p.dependencies) }
func (p SourceSetPlan) Facts() []SourceFacts       { return clone(p.facts) }
func (p SourceSetPlan) Resources() []ResourceFacts { return clone(p.resources) }
func (p SourceSetPlan) Units() []CompilationUnit   { return clone(p.units) }

// DependencyEdge is a directed dependency between compilation units.
type DependencyEdge struct {
	from string
	to   string
}

func (e DependencyEdge) From() string { return e.from }
func (e DependencyEdge) To() string   { return e.to }

// CompilationPlan is the immutable result of applying a strategy to source facts.
type CompilationPlan struct {
	root  string
	sets  []SourceSetPlan
	units []CompilationUnit
	edges []DependencyEdge
}

func (p CompilationPlan) Root() string                { return p.root }
func (p CompilationPlan) SourceSets() []SourceSetPlan { return clone(p.sets) }
func (p CompilationPlan) Units() []CompilationUnit    { return clone(p.units) }
func (p CompilationPlan) Edges() []DependencyEdge     { return clone(p.edges) }

func (p CompilationPlan) SourceSet(name SourceSet) (SourceSetPlan, bool) {
	i := sort.Search(len(p.sets), func(i int) bool { return p.sets[i].name >= name })
	if i == len(p.sets) || p.sets[i].name != name {
		return SourceSetPlan{}, false
	}
	return p.sets[i], true
}

type planFactKey struct {
	directory string
	sourceSet SourceSet
}

func (s planningStrategy) Plan(request PlanRequest) (CompilationPlan, error) {
	root := normaliseRel(request.Root)
	sets, err := planSourceSets(request.SourceSets)
	if err != nil {
		return CompilationPlan{}, err
	}
	plan := CompilationPlan{root: root, sets: sets}
	known := make(map[SourceSet]bool, len(sets))
	for _, set := range sets {
		known[set.name] = true
	}
	seen := make(map[planFactKey]struct{}, len(request.Facts))
	facts := make([]SourceFacts, 0, len(request.Facts))
	for _, fact := range request.Facts {
		if !fact.sourceSet.valid() {
			return CompilationPlan{}, fmt.Errorf("compilation: invalid source facts for %q", fact.directory)
		}
		if isWithin(fact.directory, root) {
			if !known[fact.sourceSet] {
				return CompilationPlan{}, fmt.Errorf("compilation: facts for directory %q belong to undeclared source set %q", fact.directory, fact.sourceSet)
			}
			key := planFactKey{directory: fact.directory, sourceSet: fact.sourceSet}
			if _, duplicate := seen[key]; duplicate {
				return CompilationPlan{}, fmt.Errorf("compilation: duplicate %s facts for directory %q", fact.sourceSet, fact.directory)
			}
			seen[key] = struct{}{}
			facts = append(facts, fact)
		}
	}
	sortFacts(facts)
	resources, err := planResources(root, request.Resources, known)
	if err != nil {
		return CompilationPlan{}, err
	}

	var dependencies map[SourceSet]map[string][]string
	if s.granularity == sccGranularity {
		dependencies = directoryDependencies(facts, sets)
	}
	for i := range plan.sets {
		set := &plan.sets[i]
		set.facts = factsForSourceSet(facts, set.name)
		units, err := s.units(root, set.name, set.facts, dependencies[set.name])
		if err != nil {
			return CompilationPlan{}, err
		}
		set.resources = resources[set.name]
		plan.units = append(plan.units, units...)
	}

	sort.Slice(plan.units, func(i, j int) bool { return plan.units[i].id < plan.units[j].id })
	for i := 1; i < len(plan.units); i++ {
		if plan.units[i-1].id == plan.units[i].id {
			return CompilationPlan{}, fmt.Errorf("compilation: duplicate compilation unit ID %q", plan.units[i].id)
		}
	}
	addDependencies(plan.units, plan.sets)
	for i := range plan.sets {
		kind := plan.sets[i].name
		plan.sets[i].units = unitsForSourceSet(plan.units, kind)
	}
	for _, unit := range plan.units {
		for _, dependency := range unit.dependencies {
			plan.edges = append(plan.edges, DependencyEdge{from: unit.id, to: dependency})
		}
	}
	return plan, nil
}

func (s planningStrategy) units(root string, kind SourceSet, facts []SourceFacts, dependencies map[string][]string) ([]CompilationUnit, error) {
	if len(facts) == 0 {
		return nil, nil
	}
	switch s.granularity {
	case packageGranularity:
		return packageUnits(kind, facts)
	case moduleGranularity:
		return []CompilationUnit{newCompilationUnit(rootName(root), root, kind, facts)}, nil
	case sccGranularity:
		return sccUnits(root, kind, facts, dependencies)
	default:
		panic("unknown compilation granularity")
	}
}

func planResources(root string, facts []ResourceFacts, known map[SourceSet]bool) (map[SourceSet][]ResourceFacts, error) {
	resources := make(map[SourceSet][]ResourceFacts)
	seen := make(map[planFactKey]struct{}, len(facts))
	for _, fact := range facts {
		if !fact.sourceSet.valid() {
			return resources, fmt.Errorf("compilation: invalid resource facts for %q", fact.directory)
		}
		if !isWithin(fact.directory, root) {
			continue
		}
		if !known[fact.sourceSet] {
			return resources, fmt.Errorf("compilation: resources for directory %q belong to undeclared source set %q", fact.directory, fact.sourceSet)
		}
		key := planFactKey{directory: fact.directory, sourceSet: fact.sourceSet}
		if _, duplicate := seen[key]; duplicate {
			return resources, fmt.Errorf("compilation: duplicate %s resources for directory %q", fact.sourceSet, fact.directory)
		}
		seen[key] = struct{}{}
		resources[fact.sourceSet] = append(resources[fact.sourceSet], fact)
	}
	for _, set := range resources {
		sort.Slice(set, func(i, j int) bool { return set[i].directory < set[j].directory })
	}
	return resources, nil
}

func packageUnits(kind SourceSet, facts []SourceFacts) ([]CompilationUnit, error) {
	byDirectory := factsByDirectory(facts)
	graph, err := sourceGraph(byDirectory, nil, false)
	if err != nil {
		return nil, err
	}
	units := make([]CompilationUnit, 0, len(graph.Groups()))
	for _, group := range graph.Groups() {
		directory := group.Dirs[0]
		units = append(units, newCompilationUnit(group.Name, directory, kind, []SourceFacts{byDirectory[directory]}))
	}
	return units, nil
}

func sccUnits(root string, kind SourceSet, facts []SourceFacts, dependencies map[string][]string) ([]CompilationUnit, error) {
	byDirectory := factsByDirectory(facts)
	graph, err := sourceGraph(byDirectory, dependencies, true)
	if err != nil {
		return nil, err
	}
	units := make([]CompilationUnit, 0, len(graph.Groups()))
	for _, group := range graph.Groups() {
		var componentFacts []SourceFacts
		for _, directory := range group.Dirs {
			componentFacts = append(componentFacts, byDirectory[directory])
		}
		units = append(units, newCompilationUnit(group.Name, root, kind, componentFacts))
	}
	return units, nil
}

// Resolve against all visible sets before retaining same-set grouping edges.
func directoryDependencies(facts []SourceFacts, sets []SourceSetPlan) map[SourceSet]map[string][]string {
	units := make([]CompilationUnit, 0, len(facts))
	byID := make(map[string]planFactKey, len(facts))
	for _, fact := range facts {
		unit := newCompilationUnit(fact.directory, fact.directory, fact.sourceSet, []SourceFacts{fact})
		units = append(units, unit)
		byID[unit.id] = planFactKey{directory: fact.directory, sourceSet: fact.sourceSet}
	}
	addDependencies(units, sets)
	dependencies := make(map[SourceSet]map[string][]string, len(sets))
	for _, unit := range units {
		if dependencies[unit.sourceSet] == nil {
			dependencies[unit.sourceSet] = make(map[string][]string)
		}
		for _, dependency := range unit.dependencies {
			owner := byID[dependency]
			if owner.sourceSet == unit.sourceSet {
				dependencies[unit.sourceSet][unit.root] = append(dependencies[unit.sourceSet][unit.root], owner.directory)
			}
		}
	}
	return dependencies
}

// Reuse SCC's cycle and internal-symbol coupling rules with locally owned input.
func sourceGraph(byDirectory map[string]SourceFacts, dependencies map[string][]string, includeInternal bool) (*scc.Graph, error) {
	packages := make(map[string]*java.Package, len(byDirectory))
	for directory, fact := range byDirectory {
		pkg := &java.Package{
			Name:                   fact.packageName,
			InternalAccessBoundary: fact.internalAccessBoundary,
		}
		if includeInternal {
			imported := sorted_set.NewSortedSetFn(fact.importedClasses, types.ClassNameLess)
			for _, candidate := range fact.defaultImportSamePackageClasses {
				imported.Add(candidate)
			}
			pkg.ImportedClasses = imported
			pkg.InternalClasses = sorted_set.NewSortedSetFn(fact.internalClasses, types.ClassNameLess)
			pkg.AmbiguousInternalClasses = sorted_set.NewSortedSetFn(fact.ambiguousInternalClasses, types.ClassNameLess)
		}
		packages[directory] = pkg
	}
	return scc.NewWithDependencies(packages, dependencies)
}

func newCompilationUnit(name, root string, kind SourceSet, facts []SourceFacts) CompilationUnit {
	unit := CompilationUnit{
		id:               string(kind) + ":" + name,
		name:             name,
		root:             root,
		sourceSet:        kind,
		facts:            clone(facts),
		perClassMetadata: make(map[string]PerClassMetadata),
	}
	for _, fact := range facts {
		unit.files = append(unit.files, fact.files...)
		unit.packages = append(unit.packages, fact.packageName)
		unit.mainClasses = append(unit.mainClasses, fact.mainClasses...)
		for className, metadata := range fact.perClassMetadata {
			unit.perClassMetadata[className] = mergePerClassMetadata(unit.perClassMetadata[className], metadata)
		}
		unit.importedPackages = append(unit.importedPackages, fact.importedPackages...)
		unit.imported = append(unit.imported, fact.importedClasses...)
		unit.exported = append(unit.exported, fact.exportedClasses...)
		unit.internal = append(unit.internal, fact.internalClasses...)
		unit.declared = append(unit.declared, fact.declaredClasses...)
		unit.hasInternalDeclarations = unit.hasInternalDeclarations || fact.hasInternalDeclarations
	}
	unit.files = sortedUniqueStrings(unit.files)
	unit.packages = sortedUniquePackages(unit.packages)
	unit.mainClasses = sortedUniqueClasses(unit.mainClasses)
	unit.importedPackages = sortedUniquePackages(unit.importedPackages)
	unit.imported = sortedUniqueClasses(unit.imported)
	unit.exported = sortedUniqueClasses(unit.exported)
	unit.internal = sortedUniqueClasses(unit.internal)
	unit.declared = sortedUniqueClasses(unit.declared)
	return unit
}

func addDependencies(units []CompilationUnit, sets []SourceSetPlan) {
	visible := make(map[SourceSet]map[SourceSet]bool, len(sets))
	for _, set := range sets {
		visible[set.name] = map[SourceSet]bool{set.name: true}
		for _, dependency := range set.dependencies {
			visible[set.name][dependency] = true
		}
	}
	packageOwners := make(map[types.PackageName][]int)
	classOwners := make(map[string][]int)
	for i := range units {
		for _, fact := range units[i].facts {
			packageOwners[fact.packageName] = appendUniqueInt(packageOwners[fact.packageName], i)
			for className := range fact.perClassMetadata {
				classOwners[className] = appendUniqueInt(classOwners[className], i)
			}
			for _, className := range append(clone(fact.declaredClasses), fact.internalClasses...) {
				key := className.FullyQualifiedClassName()
				classOwners[key] = appendUniqueInt(classOwners[key], i)
			}
		}
	}

	for i := range units {
		dependencies := make(map[string]struct{})
		visibleOwners := func(owners []int) []int {
			var result []int
			for _, owner := range owners {
				if visible[units[i].sourceSet][units[owner].sourceSet] {
					result = append(result, owner)
				}
			}
			return result
		}
		addOwners := func(owners []int) {
			for _, owner := range owners {
				if owner != i {
					dependencies[units[owner].id] = struct{}{}
				}
			}
		}
		for _, fact := range units[i].facts {
			// Named Kotlin imports also carry their package as a fallback hint.
			namedPackages := make(map[types.PackageName]bool)
			for _, importedClass := range fact.importedClasses {
				namedPackages[importedClass.PackageName()] = true
			}
			for _, importedPackage := range fact.importedPackages {
				if !namedPackages[importedPackage] {
					addOwners(visibleOwners(packageOwners[importedPackage]))
				}
			}
			for _, importedClass := range fact.importedClasses {
				owners := visibleOwners(classOwners[importedClass.FullyQualifiedClassName()])
				if len(owners) == 0 {
					for _, enclosing := range importedClass.EnclosingClassNames() {
						owners = visibleOwners(classOwners[enclosing.FullyQualifiedClassName()])
						if len(owners) > 0 {
							break
						}
					}
				}
				if len(owners) == 0 {
					// TODO: Supply exact provider ownership before this fallback. Maven and
					// generated classes can otherwise add local edges and force SCC merges
					// that later resolution cannot undo.
					for _, candidatePkg := range importedClass.CandidatePackageNames() {
						owners = visibleOwners(packageOwners[candidatePkg])
						if len(owners) > 0 {
							break
						}
					}
				}
				addOwners(owners)
			}
			for _, candidate := range fact.defaultImportSamePackageClasses {
				addOwners(visibleOwners(classOwners[candidate.FullyQualifiedClassName()]))
			}
		}
		for dependency := range dependencies {
			units[i].dependencies = append(units[i].dependencies, dependency)
		}
		sort.Strings(units[i].dependencies)
	}
}

func factsByDirectory(facts []SourceFacts) map[string]SourceFacts {
	result := make(map[string]SourceFacts)
	for _, fact := range facts {
		result[fact.directory] = fact
	}
	return result
}

func factsForSourceSet(facts []SourceFacts, kind SourceSet) []SourceFacts {
	var result []SourceFacts
	for _, fact := range facts {
		if fact.sourceSet == kind {
			result = append(result, fact)
		}
	}
	return result
}

func unitsForSourceSet(units []CompilationUnit, kind SourceSet) []CompilationUnit {
	var result []CompilationUnit
	for _, unit := range units {
		if unit.sourceSet == kind {
			result = append(result, unit)
		}
	}
	return result
}

func rootName(root string) string {
	if root == "" {
		return "root"
	}
	return path.Base(root)
}

func isWithin(candidate, root string) bool {
	return root == "" || candidate == root || strings.HasPrefix(candidate, root+"/")
}

func normaliseRel(rel string) string {
	if rel == "" || rel == "." {
		return ""
	}
	return strings.TrimPrefix(path.Clean(rel), "./")
}

func sortFacts(facts []SourceFacts) {
	sort.Slice(facts, func(i, j int) bool {
		if facts[i].sourceSet != facts[j].sourceSet {
			return facts[i].sourceSet < facts[j].sourceSet
		}
		if facts[i].directory != facts[j].directory {
			return facts[i].directory < facts[j].directory
		}
		return facts[i].packageName.Name < facts[j].packageName.Name
	})
}

func appendUniqueInt(values []int, value int) []int {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}
