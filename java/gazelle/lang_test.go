package gazelle

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/javaconfig"
	"github.com/bazelbuild/bazel-gazelle/config"
	"github.com/bazelbuild/bazel-gazelle/rule"
)

func TestObsoleteBuildCleanupPreservesSurvivingContent(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
		removed bool
	}{
		{"empty", "", true},
		{"comments", "# An obsolete intermediate package.\n", true},
		{"directives", "# gazelle:java_generate_binary false\n", true},
		{"proto", `proto_library(name = "example_proto", srcs = ["example.proto"])`, false},
		{"custom proto", `custom_proto_library(name = "custom", srcs = ["example.proto"])`, false},
		{"hand maintained rule", `filegroup(name = "files", srcs = ["data.txt"])`, false},
		{"kept JVM rule", "# keep\njava_library(name = \"kept\", srcs = [\"Shared.java\"])\n", false},
		{"package declaration", `package(default_visibility = ["//visibility:public"])`, false},
		{"assignment", `SOURCES = ["Shared.java"]`, false},
		{"unmanaged load", `load("//:custom.bzl", "custom")`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "BUILD.bazel")
			if err := os.WriteFile(path, []byte(tc.content), 0644); err != nil {
				t.Fatal(err)
			}
			lang := NewLanguage().(*javaLang)
			file, err := rule.LoadData(path, "", []byte(tc.content))
			if err != nil {
				t.Fatal(err)
			}
			lang.Resolver.obsoleteBuildFiles = map[string]*rule.File{path: file}

			lang.AfterResolvingDeps(context.Background())

			got, err := os.ReadFile(path)
			if tc.removed {
				if !os.IsNotExist(err) {
					t.Fatalf("ReadFile() error = %v, want obsolete file removed", err)
				}
			} else if err != nil || string(got) != tc.content {
				t.Fatalf("surviving content changed: got %q, error %v", got, err)
			}
		})
	}
}

func TestKindClassifierClassifiesMappedAndAliasedKinds(t *testing.T) {
	c := &config.Config{
		KindMap: map[string]config.MappedKind{
			"java_library":          {FromKind: "java_library", KindName: "custom_java_library"},
			"custom_java_library":   {FromKind: "custom_java_library", KindName: "final_java_library"},
			"java_export":           {FromKind: "java_export", KindName: "custom_java_export"},
			"custom_java_export":    {FromKind: "custom_java_export", KindName: "final_java_export"},
			"kt_jvm_library":        {FromKind: "kt_jvm_library", KindName: "custom_kotlin_library"},
			"custom_kotlin_library": {FromKind: "custom_kotlin_library", KindName: "final_kotlin_library"},
			"java_proto_library":    {FromKind: "java_proto_library", KindName: "custom_proto_library"},
			"custom_proto_library":  {FromKind: "custom_proto_library", KindName: "final_proto_library"},
			"java_test_suite":       {FromKind: "java_test_suite", KindName: "custom_test_suite"},
			"custom_test_suite":     {FromKind: "custom_test_suite", KindName: "final_test_suite"},
		},
		AliasMap: map[string]string{
			"wrapped_library":    "final_java_library",
			"wrapped_export":     "custom_java_export",
			"wrapped_kotlin":     "final_kotlin_library",
			"wrapped_proto":      "final_proto_library",
			"wrapped_test_suite": "final_test_suite",
		},
	}
	kinds := classifierFor(c)
	for _, tc := range []struct {
		kind string
		role kindRole
	}{
		{"java_library", roleSourceLibrary},
		{"final_java_library", roleJvmLibrary},
		{"wrapped_library", roleSourceLibrary},
		{"wrapped_export", roleExport},
		{"wrapped_kotlin", roleKotlin},
		{"wrapped_proto", roleProto},
		{"wrapped_test_suite", roleTestSuite},
	} {
		if !kinds.hasRole(tc.kind, tc.role) {
			t.Errorf("hasRole(%q, %v) = false", tc.kind, tc.role)
		}
	}
	if got, err := kinds.mappedName("java_library"); err != nil || got != "final_java_library" {
		t.Fatalf("mappedName(java_library) = %q, %v; want final_java_library, nil", got, err)
	}
	if !kinds.isTestRule(javaconfig.New("."), "wrapped_test_suite") {
		t.Fatal("isTestRule did not recognise the mapped alias of java_test_suite")
	}
}

func TestTransitionExistingLibraryKindFollowsAliasAndMapChains(t *testing.T) {
	f, err := rule.LoadData("BUILD.bazel", "pkg", []byte(`
wrapped_library(name = "library")
wrapped_export(name = "export")
`))
	if err != nil {
		t.Fatal(err)
	}
	kinds := kindClassifier{
		kindMap: map[string]config.MappedKind{
			"java_library":          {FromKind: "java_library", KindName: "custom_java_library"},
			"custom_java_library":   {FromKind: "custom_java_library", KindName: "final_java_library"},
			"kt_jvm_library":        {FromKind: "kt_jvm_library", KindName: "custom_kotlin_library"},
			"custom_kotlin_library": {FromKind: "custom_kotlin_library", KindName: "final_kotlin_library"},
			"java_export":           {FromKind: "java_export", KindName: "custom_java_export"},
			"custom_java_export":    {FromKind: "custom_java_export", KindName: "final_java_export"},
			"kt_jvm_export":         {FromKind: "kt_jvm_export", KindName: "custom_kotlin_export"},
			"custom_kotlin_export":  {FromKind: "custom_kotlin_export", KindName: "final_kotlin_export"},
		},
		aliasMap: map[string]string{
			"wrapped_library": "final_java_library",
			"wrapped_export":  "final_java_export",
		},
	}

	transitionExistingLibraryKind(f, "library", "kt_jvm_library", kinds)
	transitionExistingLibraryKind(f, "export", "kt_jvm_export", kinds)

	if got := f.Rules[0].Kind(); got != "final_kotlin_library" {
		t.Errorf("library kind = %q, want final_kotlin_library", got)
	}
	if got := f.Rules[1].Kind(); got != "final_kotlin_export" {
		t.Errorf("export kind = %q, want final_kotlin_export", got)
	}
}

func TestKindClassifierRejectsMappingCycles(t *testing.T) {
	for _, tc := range []struct {
		name  string
		kinds kindClassifier
	}{
		{
			name: "alias cycle",
			kinds: kindClassifier{aliasMap: map[string]string{
				"wrapped_a": "wrapped_b",
				"wrapped_b": "wrapped_a",
			}},
		},
		{
			name: "map kind cycle",
			kinds: kindClassifier{kindMap: map[string]config.MappedKind{
				"java_library": {KindName: "custom_java_library"},
				"custom_java_library": {
					KindName: "java_library",
				},
			}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.kinds.validate(); err == nil || !strings.Contains(err.Error(), "cycle") {
				t.Fatalf("validate() = %v, want a cycle error", err)
			}
		})
	}
}

func TestKindClassifierAcceptsIdentityMapKind(t *testing.T) {
	kinds := kindClassifier{kindMap: map[string]config.MappedKind{
		"java_export": {FromKind: "java_export", KindName: "java_export"},
	}}
	if err := kinds.validate(); err != nil {
		t.Fatalf("validate() = %v, want identity mapping accepted", err)
	}
	if got, err := kinds.mappedName("java_export"); err != nil || got != "java_export" {
		t.Fatalf("mappedName(java_export) = %q, %v; want java_export, nil", got, err)
	}
	if !kinds.hasRole("java_export", roleExport) {
		t.Fatal("identity map lost the java_export role")
	}
}

func TestKindClassifierZeroAllocations(t *testing.T) {
	c := &config.Config{
		KindMap: map[string]config.MappedKind{
			"java_library": {FromKind: "java_library", KindName: "custom_java_library"},
		},
		AliasMap: map[string]string{
			"wrapped_library": "custom_java_library",
		},
	}
	kinds := classifierFor(c)

	var result bool
	allocs := testing.AllocsPerRun(100, func() {
		result = kinds.hasRole("java_library", roleJvmLibrary) &&
			kinds.hasRole("custom_java_library", roleJvmLibrary) &&
			kinds.hasRole("wrapped_library", roleJvmLibrary) &&
			!kinds.hasRole("java_binary", roleJvmLibrary)
	})
	if !result {
		t.Fatal("hasRole checks failed")
	}
	if allocs > 0 {
		t.Fatalf("AllocsPerRun = %v, want 0", allocs)
	}
}

func BenchmarkHasRole(b *testing.B) {
	c := &config.Config{
		KindMap: map[string]config.MappedKind{
			"java_library": {FromKind: "java_library", KindName: "custom_java_library"},
		},
		AliasMap: map[string]string{
			"wrapped_library": "custom_java_library",
		},
	}
	kinds := classifierFor(c)
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = kinds.hasRole("java_library", roleJvmLibrary)
		_ = kinds.hasRole("custom_java_library", roleJvmLibrary)
		_ = kinds.hasRole("wrapped_library", roleJvmLibrary)
		_ = kinds.hasRole("java_binary", roleJvmLibrary)
	}
}

func TestDoneGeneratingRules_NilParser(t *testing.T) {
	lang := NewLanguage().(*javaLang)

	// Simulate the case where no Java files were found (parser was never initialized)
	lang.parser = nil

	// This should not panic
	lang.DoneGeneratingRules()
}

func TestEveryJvmKindManagesDepsAndPlugins(t *testing.T) {
	for kind, spec := range kindSpecs {
		if kind == "alias" || kind == "pkg_files" {
			continue
		}
		for _, attr := range []string{"deps", "plugins"} {
			if !spec.info.ResolveAttrs[attr] {
				t.Errorf("%s does not resolve %q, so regeneration would keep a stale value", kind, attr)
			}
		}
	}
}

func TestObsoleteBuildFileWillBeEmptySimulatesPostResolveAndMappedLoads(t *testing.T) {
	for _, tc := range []struct {
		name      string
		content   string
		kindMap   map[string]config.MappedKind
		empty     []*rule.Rule
		wantLabel string
	}{
		{
			name: "post-resolve deps and exports deleted",
			content: `load("@rules_java//java:defs.bzl", "java_library")

java_library(
    name = "sub",
    deps = ["//other"],
    exports = ["//other"],
)
`,
			empty:     []*rule.Rule{rule.NewRule("java_library", "sub")},
			wantLabel: "sub/Shared.java",
		},
		{
			name: "kept dep retains child package",
			content: `load("@rules_java//java:defs.bzl", "java_library")

java_library(
    name = "sub",
    deps = [
        "//other",  # keep
    ],
)
`,
			empty:     []*rule.Rule{rule.NewRule("java_library", "sub")},
			wantLabel: "//a/sub:Shared.java",
		},
		{
			name:    "unused mapped load removed",
			content: "load(\"//:defs.bzl\", \"custom_java_library\")\n",
			kindMap: map[string]config.MappedKind{
				"java_library": {FromKind: "java_library", KindName: "custom_java_library", KindLoad: "//:defs.bzl"},
			},
			wantLabel: "sub/Shared.java",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lang := NewLanguage().(*javaLang)
			file, err := rule.LoadData(filepath.Join(t.TempDir(), "BUILD.bazel"), "a/sub", []byte(tc.content))
			if err != nil {
				t.Fatal(err)
			}
			c := &config.Config{KindMap: tc.kindMap}
			lang.buildFiles["a/sub"] = file
			lang.recordObsoleteBuildFile(file, c, tc.empty)

			got := lang.sourceFileLabel("a", "a/sub/Shared.java")
			if got != tc.wantLabel {
				t.Fatalf("sourceFileLabel() = %q, want %q", got, tc.wantLabel)
			}
		})
	}
}
