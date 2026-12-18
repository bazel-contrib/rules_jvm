package javaparser

import (
	"fmt"
	"path"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/compilation"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/java"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/sorted_set"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
)

// SourceFactsFromPackage is the single adapter from mutable parser output to
// immutable compilation facts. Dependencies are already lowered by the parser;
// raw wildcard syntax is provenance and does not belong in the plan.
func SourceFactsFromPackage(rel string, sourceSet compilation.SourceSet, pkg *java.Package) (compilation.SourceFacts, error) {
	if pkg == nil {
		return compilation.SourceFacts{}, fmt.Errorf("javaparser: nil package for %q", rel)
	}

	files := make([]string, 0, pkg.Files.Len())
	for _, file := range pkg.Files.SortedSlice() {
		files = append(files, path.Join(rel, file))
	}
	metadata := make(map[string]compilation.PerClassMetadataInput, len(pkg.PerClassMetadata))
	for className, classMetadata := range pkg.PerClassMetadata {
		methods := make(map[string][]types.ClassName)
		for _, method := range classMetadata.MethodAnnotationClassNames.Keys() {
			methods[method] = classMetadata.MethodAnnotationClassNames.SortedValues(method)
		}
		fields := make(map[string][]types.ClassName)
		for _, field := range classMetadata.FieldAnnotationClassNames.Keys() {
			fields[field] = classMetadata.FieldAnnotationClassNames.SortedValues(field)
		}
		metadata[className] = compilation.PerClassMetadataInput{
			AnnotationClassNames:       classMetadata.AnnotationClassNames.SortedSlice(),
			MethodAnnotationClassNames: methods,
			FieldAnnotationClassNames:  fields,
		}
	}

	return compilation.NewSourceFacts(compilation.SourceFactsInput{
		Directory:                               rel,
		SourceSet:                               sourceSet,
		Files:                                   files,
		PackageName:                             pkg.Name,
		MainClasses:                             pkg.Mains.SortedSlice(),
		PerClassMetadata:                        metadata,
		ImportedPackages:                        pkg.ImportedPackagesWithoutSpecificClasses.SortedSlice(),
		ImportedClasses:                         pkg.ImportedClasses.SortedSlice(),
		ExportedClasses:                         pkg.ExportedClasses.SortedSlice(),
		DefaultImportSamePackageClasses:         sortedClassSlice(pkg.DefaultImportSamePackageClasses),
		DefaultImportSamePackageExportedClasses: sortedClassSlice(pkg.DefaultImportSamePackageExportedClasses),
		InternalClasses:                         pkg.InternalClasses.SortedSlice(),
		DeclaredClasses:                         pkg.DeclaredClasses.SortedSlice(),

		AmbiguousInternalClasses: pkg.AmbiguousInternalClasses.SortedSlice(),
		HasInternalDeclarations:  pkg.HasInternalDeclarations,
		InternalAccessBoundary:   pkg.InternalAccessBoundary,
	})
}

func sortedClassSlice(set *sorted_set.SortedSet[types.ClassName]) []types.ClassName {
	if set == nil {
		return nil
	}
	return set.SortedSlice()
}
