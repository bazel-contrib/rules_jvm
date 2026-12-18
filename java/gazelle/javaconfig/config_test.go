package javaconfig_test

import (
	"testing"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/javaconfig"
)

func TestWithExcludedArtifactsPreservesSamePackageConfig(t *testing.T) {
	cfg := javaconfig.New(".")
	cfg.SetSourcesetRoot("module/src/main")
	cfg.SetStripResourcesPrefix("resources")
	cfg.SetResolveToJavaExports(false)
	if err := cfg.SetModuleGranularity("scc"); err != nil {
		t.Fatal(err)
	}
	cfg.AddExcludedArtifact("@maven//:existing")
	copy := cfg.WithExcludedArtifacts([]string{"@maven//:publication"})
	if copy.SourcesetRoot() != cfg.SourcesetRoot() || copy.StripResourcesPrefix() != cfg.StripResourcesPrefix() ||
		!copy.IsModuleRoot() || copy.ResolveToJavaExports() {
		t.Fatal("resolution copy lost package-local settings")
	}
	for _, label := range []string{"@maven//:existing", "@maven//:publication"} {
		if _, found := copy.ExcludedArtifacts()[label]; !found {
			t.Errorf("missing excluded artifact %s from resolution copy", label)
		}
	}
	if _, found := cfg.ExcludedArtifacts()["@maven//:publication"]; found {
		t.Error("resolution copy changed the original exclusions")
	}
}

func TestDefaultTestSuffixes(t *testing.T) {
	for file, want := range map[string]bool{
		"":                    false,
		"Foo.java":            false,
		"Foo.class":           false,
		"TestFoo.java":        false,
		"FooTest.java":        true,
		"BarTest.java":        true,
		"FooTestCase.java":    false,
		"FooIT.java":          false,
		"FooTestContext.java": false,
		"Test.java":           true,
		"FooTest.cpp":         false,
	} {
		t.Run(file, func(t *testing.T) {
			config := javaconfig.New("/tmp")
			if got := config.IsJavaTestFile(file); got != want {
				t.Fatalf("%s: want %v got %v", file, want, got)
			}
		})
	}
}

func TestMapLibraryName(t *testing.T) {
	tests := []struct {
		name       string
		convention string
		dirname    string
		want       string
	}{
		{"default", "{dirname}", "hello", "hello"},
		{"prefix", "lib_{dirname}", "hello", "lib_hello"},
		{"suffix", "{dirname}_lib", "hello", "hello_lib"},
		{"no placeholder", "mylib", "hello", "mylib"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := javaconfig.New("/tmp")
			if tt.convention != "{dirname}" {
				config.SetLibraryNamingConvention(tt.convention)
			}
			if got := config.MapLibraryName(tt.dirname); got != tt.want {
				t.Fatalf("MapLibraryName(%q) = %q, want %q", tt.dirname, got, tt.want)
			}
		})
	}
}

func TestMapTestSuiteName(t *testing.T) {
	tests := []struct {
		name       string
		convention string
		dirname    string
		isModule   bool
		want       string
	}{
		{"default package mode", "", "hello", false, "hello"},
		{"default module mode", "", "hello", true, "hello-tests"},
		{"custom package mode", "{dirname}_tests", "hello", false, "hello_tests"},
		{"custom module mode", "{dirname}_tests", "hello", true, "hello_tests"},
		{"no placeholder", "all_tests", "hello", false, "all_tests"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := javaconfig.New("/tmp")
			if tt.convention != "" {
				config.SetTestSuiteNamingConvention(tt.convention)
			}
			if got := config.MapTestSuiteName(tt.dirname, tt.isModule); got != tt.want {
				t.Fatalf("MapTestSuiteName(%q, %v) = %q, want %q", tt.dirname, tt.isModule, got, tt.want)
			}
		})
	}
}

func TestNamingConventionInheritance(t *testing.T) {
	parent := javaconfig.New("/tmp")
	parent.SetLibraryNamingConvention("lib_{dirname}")
	parent.SetTestSuiteNamingConvention("{dirname}_tests")

	child := parent.NewChild()

	if got := child.MapLibraryName("hello"); got != "lib_hello" {
		t.Fatalf("child MapLibraryName = %q, want %q", got, "lib_hello")
	}
	if got := child.MapTestSuiteName("hello", false); got != "hello_tests" {
		t.Fatalf("child MapTestSuiteName = %q, want %q", got, "hello_tests")
	}
}

func TestSetNamingConventionValidation(t *testing.T) {
	config := javaconfig.New("/tmp")

	if err := config.SetLibraryNamingConvention(""); err == nil {
		t.Fatal("expected error for empty library naming convention")
	}
	if err := config.SetTestSuiteNamingConvention(""); err == nil {
		t.Fatal("expected error for empty test suite naming convention")
	}
	if err := config.SetLibraryNamingConvention("lib_{dirname}"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := config.SetTestSuiteNamingConvention("{dirname}_tests"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestOverriddenTestSuffixes(t *testing.T) {
	for file, want := range map[string]bool{
		"":                    false,
		"Foo.java":            false,
		"Foo.class":           false,
		"TestFoo.java":        false,
		"FooTest.java":        true,
		"BarTest.java":        false,
		"FooTestCase.java":    false,
		"AnotherFooIT.java":   true,
		"FooIT.java":          true,
		"FooTestContext.java": false,
		"Test.java":           false,
		"FooTest.cpp":         false,
	} {
		t.Run(file, func(t *testing.T) {
			config := javaconfig.New("/tmp")
			config.SetJavaTestFileSuffixes("FooTest.java,IT.java")
			if got := config.IsJavaTestFile(file); got != want {
				t.Fatalf("%s: want %v got %v", file, want, got)
			}
		})
	}
}

// A child package must inherit its parent's java_generate_proto setting, like
// every other directive. Guards against NewChild() resetting generateProto
// instead of copying it from the parent.
func TestGenerateProtoInheritsToChild(t *testing.T) {
	parent := javaconfig.New("/tmp")
	parent.SetGenerateProto(false)

	if child := parent.NewChild(); child.GenerateProto() {
		t.Fatalf("child did not inherit generateProto=false from parent; got true")
	}
}

func TestKotlinModuleNameInheritsToChild(t *testing.T) {
	parent := javaconfig.New("/tmp")
	if err := parent.SetKotlinModuleName("shared_module"); err != nil {
		t.Fatal(err)
	}

	if got := parent.NewChild().KotlinModuleName(); got != "shared_module" {
		t.Fatalf("child KotlinModuleName() = %q, want shared_module", got)
	}
}

func TestSetKotlinModuleNameValidation(t *testing.T) {
	for _, invalid := range []string{"", " two", "two ", "two modules"} {
		if err := javaconfig.New("/tmp").SetKotlinModuleName(invalid); err == nil {
			t.Errorf("SetKotlinModuleName(%q) unexpectedly succeeded", invalid)
		}
	}
}

func TestResolveToJavaExportsIsInheritedAndCanBeOverridden(t *testing.T) {
	root := javaconfig.New("/tmp")
	if !root.ResolveToJavaExports() || !root.NewChild().ResolveToJavaExports() {
		t.Fatal("default projection must remain enabled")
	}
	root.SetResolveToJavaExports(false)
	child := root.NewChild()
	if child.ResolveToJavaExports() || !child.CanSetResolveToJavaExports() {
		t.Fatal("child must inherit disabled projection and permit its own override")
	}
	child.SetResolveToJavaExports(true)
	grandchild := child.NewChild()
	grandchild.SetResolveToJavaExports(false)
	if root.ResolveToJavaExports() || root.NewChild().ResolveToJavaExports() || !child.ResolveToJavaExports() || !child.NewChild().ResolveToJavaExports() || grandchild.ResolveToJavaExports() {
		t.Fatal("overrides must remain local and descendants must inherit their nearest parent")
	}
	if root.CanSetResolveToJavaExports() || child.CanSetResolveToJavaExports() || grandchild.CanSetResolveToJavaExports() {
		t.Fatal("each package must reject a second initialisation")
	}
}
