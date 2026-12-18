package compilation

import (
	"fmt"
	"sort"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
)

// SourceFactsInput contains source facts at the parser boundary. NewSourceFacts
// rejects wildcard imports and copies and canonicalises every accepted collection.
type SourceFactsInput struct {
	Directory        string
	SourceSet        SourceSet
	Files            []string
	WildcardImports  []string
	PackageName      types.PackageName
	MainClasses      []types.ClassName
	PerClassMetadata map[string]PerClassMetadataInput

	ImportedPackages                        []types.PackageName
	ImportedClasses                         []types.ClassName
	ExportedClasses                         []types.ClassName
	DefaultImportSamePackageClasses         []types.ClassName
	DefaultImportSamePackageExportedClasses []types.ClassName
	InternalClasses                         []types.ClassName
	DeclaredClasses                         []types.ClassName

	AmbiguousInternalClasses []types.ClassName
	HasInternalDeclarations  bool
	InternalAccessBoundary   string
}

// PerClassMetadataInput contains annotations attached to a class and its members.
type PerClassMetadataInput struct {
	AnnotationClassNames       []types.ClassName
	MethodAnnotationClassNames map[string][]types.ClassName
	FieldAnnotationClassNames  map[string][]types.ClassName
}

// PerClassMetadata is an immutable annotation view for one class.
type PerClassMetadata struct {
	annotationClassNames       []types.ClassName
	methodAnnotationClassNames map[string][]types.ClassName
	fieldAnnotationClassNames  map[string][]types.ClassName
}

func (m PerClassMetadata) AnnotationClassNames() []types.ClassName {
	return clone(m.annotationClassNames)
}

func (m PerClassMetadata) MethodAnnotationClassNames() map[string][]types.ClassName {
	return cloneClassMap(m.methodAnnotationClassNames)
}

func (m PerClassMetadata) FieldAnnotationClassNames() map[string][]types.ClassName {
	return cloneClassMap(m.fieldAnnotationClassNames)
}

// SourceFacts is an immutable description of one source directory and package.
type SourceFacts struct {
	directory                               string
	sourceSet                               SourceSet
	files                                   []string
	packageName                             types.PackageName
	mainClasses                             []types.ClassName
	perClassMetadata                        map[string]PerClassMetadata
	importedPackages                        []types.PackageName
	importedClasses                         []types.ClassName
	exportedClasses                         []types.ClassName
	defaultImportSamePackageClasses         []types.ClassName
	defaultImportSamePackageExportedClasses []types.ClassName
	internalClasses                         []types.ClassName
	declaredClasses                         []types.ClassName

	ambiguousInternalClasses []types.ClassName
	hasInternalDeclarations  bool
	internalAccessBoundary   string
}

func NewSourceFacts(input SourceFactsInput) (SourceFacts, error) {
	if !input.SourceSet.valid() {
		return SourceFacts{}, fmt.Errorf("compilation: invalid source set %q", input.SourceSet)
	}
	if len(input.WildcardImports) != 0 {
		return SourceFacts{}, fmt.Errorf("compilation: wildcard imports in %q are not supported: %v; use named imports", input.Directory, sortedUniqueStrings(input.WildcardImports))
	}
	return SourceFacts{
		directory:                               normaliseRel(input.Directory),
		sourceSet:                               input.SourceSet,
		files:                                   sortedUniqueStrings(input.Files),
		packageName:                             input.PackageName,
		mainClasses:                             sortedUniqueClasses(input.MainClasses),
		perClassMetadata:                        newPerClassMetadata(input.PerClassMetadata),
		importedPackages:                        sortedUniquePackages(input.ImportedPackages),
		importedClasses:                         sortedUniqueClasses(input.ImportedClasses),
		exportedClasses:                         sortedUniqueClasses(input.ExportedClasses),
		defaultImportSamePackageClasses:         sortedUniqueClasses(input.DefaultImportSamePackageClasses),
		defaultImportSamePackageExportedClasses: sortedUniqueClasses(input.DefaultImportSamePackageExportedClasses),
		internalClasses:                         sortedUniqueClasses(input.InternalClasses),
		declaredClasses:                         sortedUniqueClasses(input.DeclaredClasses),

		ambiguousInternalClasses: sortedUniqueClasses(input.AmbiguousInternalClasses),
		hasInternalDeclarations:  input.HasInternalDeclarations,
		internalAccessBoundary:   input.InternalAccessBoundary,
	}, nil
}

func (f SourceFacts) Directory() string              { return f.directory }
func (f SourceFacts) SourceSet() SourceSet           { return f.sourceSet }
func (f SourceFacts) Files() []string                { return clone(f.files) }
func (f SourceFacts) PackageName() types.PackageName { return f.packageName }
func (f SourceFacts) MainClasses() []types.ClassName { return clone(f.mainClasses) }
func (f SourceFacts) PerClassMetadata() map[string]PerClassMetadata {
	return cloneMetadataMap(f.perClassMetadata)
}
func (f SourceFacts) ImportedPackages() []types.PackageName { return clone(f.importedPackages) }
func (f SourceFacts) ImportedClasses() []types.ClassName    { return clone(f.importedClasses) }
func (f SourceFacts) ExportedClasses() []types.ClassName    { return clone(f.exportedClasses) }
func (f SourceFacts) DefaultImportSamePackageClasses() []types.ClassName {
	return clone(f.defaultImportSamePackageClasses)
}
func (f SourceFacts) DefaultImportSamePackageExportedClasses() []types.ClassName {
	return clone(f.defaultImportSamePackageExportedClasses)
}
func (f SourceFacts) InternalClasses() []types.ClassName { return clone(f.internalClasses) }
func (f SourceFacts) DeclaredClasses() []types.ClassName { return clone(f.declaredClasses) }

func (f SourceFacts) AmbiguousInternalClasses() []types.ClassName {
	return clone(f.ambiguousInternalClasses)
}

func (f SourceFacts) HasInternalDeclarations() bool { return f.hasInternalDeclarations }

func (f SourceFacts) InternalAccessBoundary() string { return f.internalAccessBoundary }

func (f SourceFacts) WithInternalAccessBoundary(boundary string) SourceFacts {
	f.internalAccessBoundary = boundary
	return f
}

func sortedUniqueStrings(values []string) []string {
	result := clone(values)
	sort.Strings(result)
	return compact(result, func(left, right string) bool { return left == right })
}

func sortedUniquePackages(values []types.PackageName) []types.PackageName {
	result := clone(values)
	sort.Slice(result, func(i, j int) bool { return types.PackageNameLess(result[i], result[j]) })
	return compact(result, func(left, right types.PackageName) bool { return left == right })
}

func sortedUniqueClasses(values []types.ClassName) []types.ClassName {
	result := clone(values)
	sort.Slice(result, func(i, j int) bool { return types.ClassNameLess(result[i], result[j]) })
	return compact(result, func(left, right types.ClassName) bool {
		return left.FullyQualifiedClassName() == right.FullyQualifiedClassName()
	})
}

func newPerClassMetadata(input map[string]PerClassMetadataInput) map[string]PerClassMetadata {
	if len(input) == 0 {
		return nil
	}
	result := make(map[string]PerClassMetadata, len(input))
	for className, metadata := range input {
		result[className] = PerClassMetadata{
			annotationClassNames:       sortedUniqueClasses(metadata.AnnotationClassNames),
			methodAnnotationClassNames: canonicalClassMap(metadata.MethodAnnotationClassNames),
			fieldAnnotationClassNames:  canonicalClassMap(metadata.FieldAnnotationClassNames),
		}
	}
	return result
}

func mergePerClassMetadata(left, right PerClassMetadata) PerClassMetadata {
	return PerClassMetadata{
		annotationClassNames:       sortedUniqueClasses(append(clone(left.annotationClassNames), right.annotationClassNames...)),
		methodAnnotationClassNames: mergeClassMaps(left.methodAnnotationClassNames, right.methodAnnotationClassNames),
		fieldAnnotationClassNames:  mergeClassMaps(left.fieldAnnotationClassNames, right.fieldAnnotationClassNames),
	}
}

func canonicalClassMap(input map[string][]types.ClassName) map[string][]types.ClassName {
	if len(input) == 0 {
		return nil
	}
	result := make(map[string][]types.ClassName, len(input))
	for name, classes := range input {
		result[name] = sortedUniqueClasses(classes)
	}
	return result
}

func mergeClassMaps(left, right map[string][]types.ClassName) map[string][]types.ClassName {
	if len(left) == 0 && len(right) == 0 {
		return nil
	}
	result := cloneClassMap(left)
	if result == nil {
		result = make(map[string][]types.ClassName, len(right))
	}
	for name, classes := range right {
		result[name] = sortedUniqueClasses(append(result[name], classes...))
	}
	return result
}

func cloneClassMap(input map[string][]types.ClassName) map[string][]types.ClassName {
	if input == nil {
		return nil
	}
	result := make(map[string][]types.ClassName, len(input))
	for name, classes := range input {
		result[name] = clone(classes)
	}
	return result
}

func cloneMetadataMap(input map[string]PerClassMetadata) map[string]PerClassMetadata {
	if input == nil {
		return nil
	}
	result := make(map[string]PerClassMetadata, len(input))
	for name, metadata := range input {
		result[name] = metadata
	}
	return result
}

func compact[T any](values []T, equal func(T, T) bool) []T {
	if len(values) == 0 {
		return values
	}
	result := values[:1]
	for _, value := range values[1:] {
		if !equal(result[len(result)-1], value) {
			result = append(result, value)
		}
	}
	return result
}

func clone[T any](values []T) []T {
	return append([]T(nil), values...)
}
