package maven

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/bazelbuild/bazel-gazelle/label"
	"github.com/rs/zerolog"
)

func TestResolver(t *testing.T) {
	logger := zerolog.New(zerolog.ConsoleWriter{Out: os.Stderr}).
		With().
		Caller().
		Logger().
		Level(zerolog.DebugLevel)

	m := make(map[string]struct{})
	m["@maven//:com_google_j2objc_j2objc_annotations"] = struct{}{}
	r, err := NewResolver(
		WithInstallFile("testdata/guava_maven_install.json"),
		WithLogger(logger),
	)
	if err != nil {
		t.Fatal(err)
	}

	assertResolves(t, r, m, "com.google.common.collect", "@maven//:com_google_guava_guava")
	assertResolves(t, r, m, "javax.annotation", "@maven//:com_google_code_findbugs_jsr305")
	got, err := r.Resolve(types.NewPackageName("unknown.package"), m, "maven")
	if err == nil {
		t.Errorf("Want error finding label for unknown.package, got %v", got)
	}
	got, err = r.Resolve(types.NewPackageName("com.google.j2objc.annotations"), m, "maven")
	if err == nil {
		t.Errorf("Want error finding label for excluded artifact, got %v", got)
	}

}

func assertResolves(t *testing.T, r Resolver, excludePackages map[string]struct{}, pkg, wantLabelStr string) {
	got, err := r.Resolve(types.NewPackageName(pkg), excludePackages, "maven")
	if err != nil {
		t.Errorf("Error finding label for %v: %v", pkg, err)
	}
	want, _ := label.Parse(wantLabelStr)
	if got != want {
		t.Errorf("Incorrect label for %v; want %v got %v", pkg, want, got)
	}
}

// TestResolverClassifier checks that classes and packages which only exist in a
// Maven classifier jar (e.g. test-fixtures) resolve to a classifier-suffixed
// label, exercising both index sections.
func TestResolverClassifier(t *testing.T) {
	r, err := NewResolver(
		WithInstallFile("testdata/classifier_maven_install.json"),
		WithIndexFile("testdata/classifier_maven_index.json"),
	)
	if err != nil {
		t.Fatal(err)
	}

	none := make(map[string]struct{})

	// A package present only in a classifier jar (non-split, "packages" section).
	assertResolves(t, r, none, "net.sf.json.jdk15", "@maven//:net_sf_json_lib_json_lib_jdk15")
	// The plain jar still resolves to its plain label.
	assertResolves(t, r, none, "net.sf.json", "@maven//:net_sf_json_lib_json_lib")

	// A class present only in a test-fixtures jar, in a package shared with the
	// main jar (split package, "split_package_classes" section), resolves to the
	// test-fixtures label; the main jar's class resolves to the plain label.
	assertResolvesClass(t, r, none, "com.example.fixtures.WidgetFixtures", "@maven//:com_example_lib_test_fixtures")
	assertResolvesClass(t, r, none, "com.example.fixtures.Widget", "@maven//:com_example_lib")
	// Tiebreak: a class listed in BOTH the plain and the test-fixtures jar
	// resolves to the plain label
	assertResolvesClass(t, r, none, "com.example.fixtures.SharedHelper", "@maven//:com_example_lib")
	assertResolvesClass(t, r, map[string]struct{}{"@maven//:com_example_lib": {}},
		"com.example.fixtures.SharedHelper", "@maven//:com_example_lib_test_fixtures")
	// rules_jvm_external omits nested classes from its index. Resolve a nested
	// source-level name through its indexed outer class instead.
	assertResolvesClass(t, r, none, "com.example.fixtures.Widget.Nested",
		"@maven//:com_example_lib")
}

func TestResolverV4WithIndex(t *testing.T) {
	var logBuf bytes.Buffer
	logger := zerolog.New(&logBuf).Level(zerolog.WarnLevel)

	r, err := NewResolver(
		WithInstallFile("testdata/v4_maven_install.json"),
		WithIndexFile("testdata/classifier_maven_index.json"),
		WithLogger(logger),
	)
	if err != nil {
		t.Fatal(err)
	}
	if logBuf.Len() != 0 {
		t.Errorf("unexpected warnings loading v4 lock file with index: %s", logBuf.String())
	}

	none := make(map[string]struct{})
	assertResolves(t, r, none, "net.sf.json.jdk15", "@maven//:net_sf_json_lib_json_lib_jdk15")
	assertResolves(t, r, none, "net.sf.json", "@maven//:net_sf_json_lib_json_lib")
	assertResolvesClass(t, r, none, "com.example.fixtures.WidgetFixtures", "@maven//:com_example_lib_test_fixtures")
	assertResolvesClass(t, r, none, "com.example.fixtures.Widget", "@maven//:com_example_lib")
}

func TestResolverV4WithoutIndex(t *testing.T) {
	var logBuf bytes.Buffer
	logger := zerolog.New(&logBuf).Level(zerolog.WarnLevel)

	r, err := NewResolver(
		WithInstallFile("testdata/v4_maven_install.json"),
		WithLogger(logger),
	)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logBuf.String(), "maven_index_file") {
		t.Errorf("expected warning mentioning maven_index_file, got %q", logBuf.String())
	}
	if got, err := r.Resolve(types.NewPackageName("com.google.common.collect"), nil, "maven"); err == nil {
		t.Errorf("expected error resolving without index, got %v", got)
	}
}

func TestResolverIndexOnly(t *testing.T) {
	var logBuf bytes.Buffer
	logger := zerolog.New(&logBuf).Level(zerolog.WarnLevel)

	r, err := NewResolver(
		WithIndexFile("testdata/classifier_maven_index.json"),
		WithLogger(logger),
	)
	if err != nil {
		t.Fatal(err)
	}
	if logBuf.Len() != 0 {
		t.Errorf("unexpected warnings loading index file alone: %s", logBuf.String())
	}

	none := make(map[string]struct{})
	assertResolves(t, r, none, "net.sf.json.jdk15", "@maven//:net_sf_json_lib_json_lib_jdk15")
	assertResolvesClass(t, r, none, "com.example.fixtures.WidgetFixtures", "@maven//:com_example_lib_test_fixtures")
}

func TestResolverRetainsExactClassOwners(t *testing.T) {
	root := t.TempDir()
	install := filepath.Join(root, "maven_install.json")
	if err := os.WriteFile(install, []byte(`{"version":"2","artifacts":{
"javax.inject:javax.inject":{"version":"1"},
"org.jetbrains.kotlin:kotlin-compiler":{"version":"2"}
}}`), 0600); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(root, "maven_index.json")
	if err := os.WriteFile(index, []byte(`{
  "version": 1,
  "split_package_classes": {
    "javax.inject:javax.inject": {"javax.inject": ["Inject"]},
    "javax.inject:javax.inject:jar": {"javax.inject": ["Inject"]},
    "org.jetbrains.kotlin:kotlin-compiler": {"javax.inject": ["Inject"]}
  }
}`), 0600); err != nil {
		t.Fatal(err)
	}
	r, err := NewResolver(WithInstallFile(install), WithIndexFile(index))
	if err != nil {
		t.Fatal(err)
	}
	for _, class := range []string{"javax.inject.Inject", "javax.inject.Inject.Nested"} {
		for name, tc := range map[string]struct {
			excluded map[string]struct{}
			want     label.Label
			owners   []string
		}{
			"distinct owners are ambiguous": {owners: []string{"@maven//:javax_inject_javax_inject", "@maven//:org_jetbrains_kotlin_kotlin_compiler"}},
			"excluding later owner preserves earlier owner": {
				excluded: map[string]struct{}{"@maven//:org_jetbrains_kotlin_kotlin_compiler": {}},
				want:     label.New("maven", "", "javax_inject_javax_inject"),
			},
			"excluding earlier owner preserves later owner": {
				excluded: map[string]struct{}{"@maven//:javax_inject_javax_inject": {}},
				want:     label.New("maven", "", "org_jetbrains_kotlin_kotlin_compiler"),
			},
			"excluding every owner leaves no match": {
				excluded: map[string]struct{}{"@maven//:javax_inject_javax_inject": {}, "@maven//:org_jetbrains_kotlin_kotlin_compiler": {}},
			},
		} {
			t.Run(class+"/"+name, func(t *testing.T) {
				cn, _ := types.ParseClassName(class)
				got, err := r.ResolveClass(*cn, tc.excluded, "maven")
				if got != tc.want {
					t.Errorf("owner = %s, want %s", got, tc.want)
				}
				if tc.owners == nil {
					if err != nil {
						t.Fatal(err)
					}
				} else if ambiguity, ok := err.(*MultipleExternalImportsError); !ok || !reflect.DeepEqual(ambiguity.PossiblePackages, tc.owners) {
					t.Fatalf("error = %v, want owners %v", err, tc.owners)
				}
			})
		}
	}
}

func assertResolvesClass(t *testing.T, r Resolver, excludeArtifacts map[string]struct{}, className, wantLabelStr string) {
	t.Helper()
	cn, err := types.ParseClassName(className)
	if err != nil {
		t.Fatalf("parsing class name %q: %v", className, err)
	}
	got, err := r.ResolveClass(*cn, excludeArtifacts, "maven")
	if err != nil {
		t.Errorf("Error finding label for class %v: %v", className, err)
	}
	want, _ := label.Parse(wantLabelStr)
	if got != want {
		t.Errorf("Incorrect label for class %v; want %v got %v", className, want, got)
	}
}

func TestResolverMockKCompileCompanions(t *testing.T) {
	r, err := NewResolver(
		WithInstallFile("testdata/mockk_maven_install.json"),
		WithIndexFile("testdata/mockk_maven_index.json"),
	)
	if err != nil {
		t.Fatal(err)
	}
	compileResolver, ok := r.(CompileResolver)
	if !ok {
		t.Fatal("Maven resolver does not implement CompileResolver")
	}

	none := make(map[string]struct{})
	assertResolvesClass(t, r, none, "io.mockk.every", "@maven//:io_mockk_mockk_jvm")
	assertResolvesClass(t, r, none, "io.mockk.MockKAnnotations", "@maven//:io_mockk_mockk_jvm")
	assertResolvesClass(t, r, none, "io.mockk.Runs", "@maven//:io_mockk_mockk_dsl_jvm")
	assertResolvesClass(t, r, none, "io.mockk.MockKStubScope", "@maven//:io_mockk_mockk_dsl_jvm")
	assertResolvesClass(t, r, none, "io.mockk.junit5.MockKExtension", "@maven//:io_mockk_mockk_jvm")

	mockk := types.NewPackageName("io.mockk")
	t.Run("package-only import has a unique dependency root", func(t *testing.T) {
		got, err := compileResolver.ResolveCompilePackage(mockk, none, "maven")
		if err != nil {
			t.Fatal(err)
		}
		assertLabelStrings(t, got, []string{
			"@maven//:io_mockk_mockk_jvm",
			"@maven//:io_mockk_mockk_dsl_jvm",
		})
	})

	t.Run("jvm symbol gets its dsl compile companion", func(t *testing.T) {
		got := compileResolver.CompileCompanions(mockk, []label.Label{
			mustParseLabel(t, "@maven//:io_mockk_mockk_jvm"),
		}, none, "maven")
		assertLabelStrings(t, got, []string{
			"@maven//:io_mockk_mockk_jvm",
			"@maven//:io_mockk_mockk_dsl_jvm",
		})
	})

	t.Run("dsl symbol does not pull its dependent backwards", func(t *testing.T) {
		got := compileResolver.CompileCompanions(mockk, []label.Label{
			mustParseLabel(t, "@maven//:io_mockk_mockk_dsl_jvm"),
		}, none, "maven")
		assertLabelStrings(t, got, []string{"@maven//:io_mockk_mockk_dsl_jvm"})
	})

	t.Run("unique MockK subpackage stays on jvm", func(t *testing.T) {
		got, err := compileResolver.ResolveCompilePackage(types.NewPackageName("io.mockk.junit5"), none, "maven")
		if err != nil {
			t.Fatal(err)
		}
		assertLabelStrings(t, got, []string{"@maven//:io_mockk_mockk_jvm"})
	})

	t.Run("unique owner must be selected", func(t *testing.T) {
		pkg := types.NewPackageName("io.mockk.junit5")
		for _, selected := range [][]label.Label{
			nil,
			{mustParseLabel(t, "@maven//:io_mockk_mockk_dsl_jvm")},
		} {
			got := compileResolver.CompileCompanions(pkg, selected, none, "maven")
			if len(got) != 0 {
				t.Fatalf("unselected owner with selection %v: got %v", selected, got)
			}
		}
		got := compileResolver.CompileCompanions(pkg, []label.Label{
			mustParseLabel(t, "@maven//:io_mockk_mockk_jvm"),
		}, none, "maven")
		assertLabelStrings(t, got, []string{"@maven//:io_mockk_mockk_jvm"})
	})

	t.Run("excluded companion stays excluded", func(t *testing.T) {
		excluded := map[string]struct{}{
			"@maven//:io_mockk_mockk_dsl_jvm": {},
		}
		got := compileResolver.CompileCompanions(mockk, []label.Label{
			mustParseLabel(t, "@maven//:io_mockk_mockk_jvm"),
		}, excluded, "maven")
		assertLabelStrings(t, got, []string{"@maven//:io_mockk_mockk_jvm"})
	})

	t.Run("unrelated split owners remain ambiguous", func(t *testing.T) {
		got, err := compileResolver.ResolveCompilePackage(types.NewPackageName("com.example.split"), none, "maven")
		if got != nil {
			t.Fatalf("ResolveCompilePackage() = %v, want no labels", got)
		}
		if _, ok := err.(*MultipleExternalImportsError); !ok {
			t.Fatalf("ResolveCompilePackage() error = %T %v, want *MultipleExternalImportsError", err, err)
		}
	})
}

func mustParseLabel(t *testing.T, value string) label.Label {
	t.Helper()
	l, err := label.Parse(value)
	if err != nil {
		t.Fatalf("parsing label %q: %v", value, err)
	}
	return l
}

func assertLabelStrings(t *testing.T, got []label.Label, want []string) {
	t.Helper()
	gotStrings := make([]string, 0, len(got))
	for _, l := range got {
		gotStrings = append(gotStrings, l.String())
	}
	if !reflect.DeepEqual(gotStrings, want) {
		t.Errorf("labels mismatch:\n got: %v\nwant: %v", gotStrings, want)
	}
}

func TestExactClassLookupDoesNotUseEnclosingClass(t *testing.T) {
	r := &resolver{classIndex: map[string][]string{"example.Outer": {"example:outer"}}}
	nested, _ := types.ParseClassName("example.Outer.Nested")
	got, err := r.ResolveExactClass(*nested, nil, "maven")
	if err != nil || got != label.NoLabel {
		t.Fatalf("exact nested lookup = %s, %v", got, err)
	}
	assertResolvesClass(t, r, nil, "example.Outer.Nested", "@maven//:example_outer")
}

func TestExcludedExactClassDoesNotFallBackToAnotherArtifact(t *testing.T) {
	r := &resolver{classIndex: map[string][]string{"example.Outer": {"example:outer"}, "example.Outer.Nested": {"example:nested"}}}
	excluded := map[string]struct{}{"@maven//:example_nested": {}}
	nested, _ := types.ParseClassName("example.Outer.Nested")
	got, err := r.ResolveClass(*nested, excluded, "maven")
	if err != nil || got != label.NoLabel {
		t.Fatalf("excluded exact class = %s, %v", got, err)
	}
}

func TestSamePackageDependencyArtifactsRepeatedQueries(t *testing.T) {
	r := newDependencyGraphResolver(t)
	for _, tc := range []struct {
		name string
		pkg  string
		root string
		want []string
	}{
		{"root first and sorted companions through a cycle", "example", "z:root", []string{"z:root", "a:companion", "b:companion"}},
		{"different root", "example", "a:companion", []string{"a:companion", "b:companion", "z:root"}},
		{"non-owner root", "example", "hidden:bridge", []string{"b:companion"}},
		{"different package", "other", "z:root", []string{"hidden:bridge"}},
		{"missing package", "missing", "z:root", []string{}},
		{"missing root", "example", "missing", []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for range 2 {
				got := r.samePackageDependencyArtifacts(types.NewPackageName(tc.pkg), tc.root, nil, "maven")
				if !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("dependency artifacts = %v, want %v", got, tc.want)
				}
				if len(got) > 0 {
					got[0] = "corrupted"
				}
			}
		})
	}
}

func TestSamePackageDependencyArtifactsAppliesCurrentExclusions(t *testing.T) {
	r := newDependencyGraphResolver(t)
	pkg := types.NewPackageName("example")
	excluded := map[string]struct{}{}
	for _, tc := range []struct {
		repo string
		add  string
		want []string
	}{
		{"maven", "", []string{"z:root", "a:companion", "b:companion"}},
		{"maven", "@maven//:a_companion", []string{"z:root", "b:companion"}},
		{"maven", "@maven//:hidden_bridge", []string{"z:root", "b:companion"}},
		{"maven", "@maven//:z_root", []string{"b:companion"}},
		{"alternate", "", []string{"z:root", "a:companion", "b:companion"}},
		{"alternate", "@alternate//:b_companion", []string{"z:root", "a:companion"}},
		{"maven", "@maven//:b_companion", []string{}},
	} {
		if tc.add != "" {
			excluded[tc.add] = struct{}{}
		}
		got := r.samePackageDependencyArtifacts(pkg, "z:root", excluded, tc.repo)
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("repo %q, exclusions %v: got %v, want %v", tc.repo, excluded, got, tc.want)
		}
	}
	clear(excluded)
	got := r.samePackageDependencyArtifacts(pkg, "z:root", excluded, "maven")
	if want := []string{"z:root", "a:companion", "b:companion"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("cleared exclusions: got %v, want %v", got, want)
	}
}

func TestSamePackageDependencyArtifactsSeparatesResolvers(t *testing.T) {
	first := newDependencyGraphResolver(t)
	second := newDependencyGraphResolver(t)
	second.dependencies = nil
	pkg := types.NewPackageName("example")
	first.samePackageDependencyArtifacts(pkg, "z:root", nil, "maven")
	got := second.samePackageDependencyArtifacts(pkg, "z:root", nil, "maven")
	if want := []string{"z:root"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("second resolver: got %v, want %v", got, want)
	}
}

func TestRepeatedDependencyQueriesAvoidGraphAllocations(t *testing.T) {
	r := newLargeDependencyGraphResolver(t, 256)
	for _, tc := range []struct {
		pkg  string
		want int
	}{
		{"example", 2},
		{"missing", 0},
	} {
		t.Run(tc.pkg, func(t *testing.T) {
			allocations := testing.AllocsPerRun(10, func() {
				got := r.samePackageDependencyArtifacts(types.NewPackageName(tc.pkg), "z:root", nil, "maven")
				if len(got) != tc.want {
					t.Fatalf("dependency artifacts = %v, want %d owners", got, tc.want)
				}
			})
			// Repeated queries should allocate the result, without rebuilding graph maps.
			if allocations > 8 {
				t.Fatalf("repeated query allocated %.0f times, want at most 8", allocations)
			}
		})
	}
}

func BenchmarkSamePackageDependencyArtifacts(b *testing.B) {
	for _, size := range []int{32, 256} {
		b.Run(fmt.Sprintf("graph_%d", size), func(b *testing.B) {
			r := newLargeDependencyGraphResolver(b, size)
			pkg := types.NewPackageName("example")
			r.samePackageDependencyArtifacts(pkg, "z:root", nil, "maven")
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				r.samePackageDependencyArtifacts(pkg, "z:root", nil, "maven")
			}
		})
	}
}

func BenchmarkSamePackageDependencyArtifactsCacheMiss(b *testing.B) {
	for _, size := range []int{32, 256} {
		b.Run(fmt.Sprintf("graph_%d", size), func(b *testing.B) {
			r := newLargeDependencyGraphResolver(b, size)
			pkg := types.NewPackageName("example")
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				r.dependencyClosures = nil
				r.samePackageDependencyArtifacts(pkg, "z:root", nil, "maven")
			}
		})
	}
}

func newDependencyGraphResolver(t testing.TB) *resolver {
	t.Helper()
	configured, err := NewResolver()
	if err != nil {
		t.Fatal(err)
	}
	r := configured.(*resolver)
	for _, artifact := range []string{"z:root", "a:companion", "b:companion", "unrelated:owner"} {
		r.data.Add("example", artifact)
	}
	r.data.Add("other", "hidden:bridge")
	r.dependencies = map[string][]string{
		"z:root":        {"hidden:bridge", "a:companion"},
		"a:companion":   {"z:root"},
		"hidden:bridge": {"b:companion"},
	}
	return r
}

func newLargeDependencyGraphResolver(t testing.TB, size int) *resolver {
	t.Helper()
	configured, err := NewResolver()
	if err != nil {
		t.Fatal(err)
	}
	r := configured.(*resolver)
	r.data.Add("example", "z:root")
	r.data.Add("example", "a:companion")
	previous := "z:root"
	for i := range size {
		next := fmt.Sprintf("graph:node%d", i)
		r.dependencies[previous] = []string{next}
		previous = next
	}
	r.dependencies[previous] = []string{"z:root", "a:companion"}
	return r
}

func TestResolveClassMatchesUppercasePackageEnclosingClass(t *testing.T) {
	configured, err := NewResolver()
	if err != nil {
		t.Fatal(err)
	}
	r := configured.(*resolver)
	r.classIndex["com.Example.api.Widget"] = []string{"com.example:widget"}

	nested, err := types.ParseClassName("com.Example.api.Widget.Builder")
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.ResolveClass(*nested, nil, "maven")
	if err != nil {
		t.Fatalf("ResolveClass() err = %v", err)
	}
	want := LabelFromArtifact("maven", "com.example:widget")
	if got != want {
		t.Fatalf("ResolveClass(%q) = %s, want %s", nested.FullyQualifiedClassName(), got, want)
	}
}
