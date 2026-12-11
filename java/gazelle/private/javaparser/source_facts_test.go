package javaparser

import (
	"context"
	"reflect"
	"testing"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/compilation"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/java"
	pb "github.com/bazel-contrib/rules_jvm/java/gazelle/private/javaparser/proto/gazelle/java/javaparser/v0"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/sorted_multiset"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/sorted_set"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/rs/zerolog"
	"google.golang.org/grpc"
)

func TestSourceFactsFromPackagePreservesParserFacts(t *testing.T) {
	class := func(name string) types.ClassName {
		t.Helper()
		parsed, err := types.ParseClassName(name)
		if err != nil {
			t.Fatal(err)
		}
		return *parsed
	}
	methods := sorted_multiset.NewSortedMultiSetFn[string, types.ClassName](types.ClassNameLess)
	methods.Add("run", class("example.MethodAnnotation"))
	fields := sorted_multiset.NewSortedMultiSetFn[string, types.ClassName](types.ClassNameLess)
	fields.Add("value", class("example.FieldAnnotation"))
	pkg := &java.Package{
		Name:                                   types.NewPackageName("example.pkg"),
		Files:                                  sorted_set.NewSortedSet([]string{"Source.kt"}),
		ImportedPackagesWithoutSpecificClasses: sorted_set.NewSortedSetFn([]types.PackageName{types.NewPackageName("wildcard.pkg")}, types.PackageNameLess),
		ImportedClasses:                        sorted_set.NewSortedSetFn([]types.ClassName{class("imported.Type.Inner")}, types.ClassNameLess),
		ExportedClasses:                        sorted_set.NewSortedSetFn([]types.ClassName{class("exported.Api")}, types.ClassNameLess),
		InternalClasses:                        sorted_set.NewSortedSetFn([]types.ClassName{class("example.pkg.Internal"), class("example.pkg.overload")}, types.ClassNameLess),
		DeclaredClasses:                        sorted_set.NewSortedSetFn([]types.ClassName{class("example.pkg.Declared")}, types.ClassNameLess),
		Mains:                                  sorted_set.NewSortedSetFn([]types.ClassName{class("example.pkg.Main")}, types.ClassNameLess),
		AmbiguousInternalClasses:               sorted_set.NewSortedSetFn([]types.ClassName{class("example.pkg.overload")}, types.ClassNameLess),
		HasInternalDeclarations:                true,
		PerClassMetadata: map[string]java.PerClassMetadata{
			"example.pkg.Declared": {
				AnnotationClassNames:       sorted_set.NewSortedSetFn([]types.ClassName{class("example.ClassAnnotation")}, types.ClassNameLess),
				MethodAnnotationClassNames: methods,
				FieldAnnotationClassNames:  fields,
			},
		},
	}

	facts, err := SourceFactsFromPackage("src/main/kotlin/example/pkg", "main", pkg)
	if err != nil {
		t.Fatal(err)
	}

	pkg.Name = types.NewPackageName("changed")
	pkg.HasInternalDeclarations = false
	pkg.Files.Add("Changed.kt")
	pkg.ImportedPackagesWithoutSpecificClasses.Add(types.NewPackageName("changed"))
	for _, set := range []*sorted_set.SortedSet[types.ClassName]{pkg.ImportedClasses, pkg.ExportedClasses, pkg.InternalClasses, pkg.AmbiguousInternalClasses, pkg.DeclaredClasses, pkg.Mains} {
		set.Add(class("changed.Class"))
	}
	pkg.PerClassMetadata["example.pkg.Declared"].AnnotationClassNames.Add(class("changed.Annotation"))
	methods.Add("run", class("changed.MethodAnnotation"))
	fields.Add("value", class("changed.FieldAnnotation"))
	delete(pkg.PerClassMetadata, "example.pkg.Declared")

	if got := facts.Directory(); got != "src/main/kotlin/example/pkg" {
		t.Errorf("Directory() = %q", got)
	}
	if got := facts.SourceSet(); got != "main" {
		t.Errorf("SourceSet() = %s, want main", got)
	}
	if got, want := facts.PackageName(), types.NewPackageName("example.pkg"); got != want {
		t.Errorf("PackageName() = %v, want %v", got, want)
	}
	if got, want := facts.ImportedPackages(), []types.PackageName{types.NewPackageName("wildcard.pkg")}; !reflect.DeepEqual(got, want) {
		t.Errorf("ImportedPackages() = %v, want %v", got, want)
	}
	if got, want := facts.Files(), []string{"src/main/kotlin/example/pkg/Source.kt"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Files() = %v, want %v", got, want)
	}
	assertFactClasses(t, "imports", facts.ImportedClasses(), "imported.Type.Inner")
	assertFactClasses(t, "exports", facts.ExportedClasses(), "exported.Api")
	assertFactClasses(t, "internal", facts.InternalClasses(), "example.pkg.Internal", "example.pkg.overload")
	assertFactClasses(t, "ambiguous internal", facts.AmbiguousInternalClasses(), "example.pkg.overload")
	assertFactClasses(t, "declared", facts.DeclaredClasses(), "example.pkg.Declared")
	assertFactClasses(t, "mains", facts.MainClasses(), "example.pkg.Main")
	if !facts.HasInternalDeclarations() {
		t.Error("HasInternalDeclarations() = false, want true")
	}
	metadata := facts.PerClassMetadata()["example.pkg.Declared"]
	assertFactClasses(t, "class annotations", metadata.AnnotationClassNames(), "example.ClassAnnotation")
	assertFactClasses(t, "method annotations", metadata.MethodAnnotationClassNames()["run"], "example.MethodAnnotation")
	assertFactClasses(t, "field annotations", metadata.FieldAnnotationClassNames()["value"], "example.FieldAnnotation")
}

func TestSourceFactsFromParserPreservesDependenciesAlongsideWildcardImports(t *testing.T) {
	for _, wildcards := range [][]string{nil, {"shared.*"}, {"shared.Helpers.*"}} {
		runner := Runner{logger: zerolog.Nop(), rpc: &sourceFactsTestClient{response: &pb.Package{
			Name: "consumer", ImportedClasses: []string{"shared.function"},
			ImportedPackagesWithoutSpecificClasses: []string{"shared"}, WildcardImports: wildcards,
			HasInternalDeclarations: true,
		}}}
		pkg, err := runner.ParsePackage(context.Background(), &ParsePackageRequest{Rel: "src/consumer", Files: []string{"Consumer.kt"}})
		if err != nil {
			t.Fatal(err)
		}
		originalWildcards := pkg.WildcardImports.SortedSlice()
		facts, err := SourceFactsFromPackage("src/consumer", "main", pkg)
		if err != nil {
			t.Errorf("SourceFactsFromPackage() rejected parser dependencies: %v", err)
			continue
		}
		assertFactClasses(t, "imports", facts.ImportedClasses(), "shared.function")
		if !facts.HasInternalDeclarations() {
			t.Error("HasInternalDeclarations() = false, want true")
		}
		if got, want := facts.ImportedPackages(), []types.PackageName{types.NewPackageName("shared")}; !reflect.DeepEqual(got, want) {
			t.Errorf("ImportedPackages() = %v, want %v", got, want)
		}
		if got := pkg.WildcardImports.SortedSlice(); !reflect.DeepEqual(got, originalWildcards) {
			t.Errorf("parser wildcard imports = %v, want %v", got, originalWildcards)
		}
	}
}

type sourceFactsTestClient struct {
	pb.JavaParserClient
	response *pb.Package
}

func (c *sourceFactsTestClient) ParsePackage(context.Context, *pb.ParsePackageRequest, ...grpc.CallOption) (*pb.Package, error) {
	return c.response, nil
}

func TestSourceFactsFromPackageUsesTheExplicitSourceSet(t *testing.T) {
	for _, tc := range []struct {
		directory string
		name      compilation.SourceSet
	}{
		{directory: ".", name: "testFixtures"},
		{directory: "java/src/org/example", name: "main"},
		{directory: "java/test/org/example", name: "integrationTest"},
	} {
		facts, err := SourceFactsFromPackage(tc.directory, tc.name, &java.Package{TestPackage: true})
		if err != nil {
			t.Fatal(err)
		}
		if got := facts.SourceSet(); got != tc.name {
			t.Errorf("SourceSet() = %s, want %s", got, tc.name)
		}
		wantDirectory := tc.directory
		if wantDirectory == "." {
			wantDirectory = ""
		}
		if got := facts.Directory(); got != wantDirectory {
			t.Errorf("Directory() = %q, want %q", got, wantDirectory)
		}
		if got := facts.Files(); len(got) != 0 {
			t.Errorf("Files() = %v, want none", got)
		}
	}
}

func TestSourceFactsFromPackageRejectsNilPackagesAndInvalidSourceSets(t *testing.T) {
	if _, err := SourceFactsFromPackage("m", "main", nil); err == nil {
		t.Error("SourceFactsFromPackage() accepted a nil package")
	}
	if _, err := SourceFactsFromPackage("m", "", &java.Package{}); err == nil {
		t.Error("SourceFactsFromPackage() accepted an invalid source set")
	}
}

func assertFactClasses(t *testing.T, field string, got []types.ClassName, want ...string) {
	t.Helper()
	names := make([]string, 0, len(got))
	for _, class := range got {
		names = append(names, class.FullyQualifiedClassName())
	}
	if !reflect.DeepEqual(names, want) {
		t.Errorf("%s = %v, want %v", field, names, want)
	}
}
