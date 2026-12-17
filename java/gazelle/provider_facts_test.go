package gazelle

import (
	"testing"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/javaconfig"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/compilation"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/bazelbuild/bazel-gazelle/config"
	"github.com/bazelbuild/bazel-gazelle/label"
	"github.com/bazelbuild/bazel-gazelle/rule"
)

func TestProviderFactsUseFinalMergedSources(t *testing.T) {
	c := config.New()
	c.RepoName = "main"
	pc := javaconfig.New(".")
	c.Exts[languageName] = javaconfig.Configs{"module": pc}
	outer := types.NewClassName(types.NewPackageName("example"), "Kept")
	nested, _ := types.ParseClassName("example.Kept.Nested")
	api := types.NewClassName(types.NewPackageName("external"), "Api")
	facts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
		Directory: "module", SourceSet: productionSourceSet, Files: []string{"module/Kept.kt"},
		PackageName: outer.PackageName(), DeclaredClasses: []types.ClassName{outer, *nested}, ExportedClasses: []types.ClassName{api},
	})
	if err != nil {
		t.Fatal(err)
	}
	l := NewLanguage().(*javaLang)
	l.sourceFacts["module"] = facts
	jr := l.Resolver
	f := rule.EmptyFile("module/BUILD.bazel", "module")
	for _, tc := range []struct {
		src  string
		want bool
	}{
		{"Kept.kt", true},
		{":Kept.kt", true},
		{"//module:Kept.kt", true},
		{"@main//module:Kept.kt", true},
		{"@external//module:Kept.kt", false},
		{":source_group", false},
	} {
		t.Run(tc.src, func(t *testing.T) {
			r := rule.NewRule("java_library", "kept")
			r.SetAttr("srcs", []string{tc.src})
			r.SetPrivateAttr(classesKey, []types.ClassName{types.NewClassName(outer.PackageName(), "Stale")})
			jr.Imports(c, r, f)
			recorded := jr.providerRules[label.New("", "module", "kept")].facts
			if !tc.want {
				if len(recorded.sources) != 0 {
					t.Fatalf("unexpected source facts = %v", recorded.sources)
				}
				return
			}
			if len(recorded.sources) != 1 || len(recorded.sources[0].DeclaredClasses()) != 2 || len(recorded.sources[0].ExportedClasses()) != 1 {
				t.Fatalf("retained source facts = %v", recorded.sources)
			}
		})
	}
}

func TestIndexedKotlinTestsContributeFriendPackages(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		testonly   bool
		want       bool
	}{
		{name: "test suite", kind: "java_test_suite", want: true},
		{name: "individual test", kind: "java_test", want: true},
		{name: "mapped Kotlin test", kind: "kt_jvm_test", want: true},
		{name: "test support", kind: "kt_jvm_library", testonly: true, want: true},
		{name: "production", kind: "kt_jvm_library"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := config.New()
			c.KindMap = map[string]config.MappedKind{"java_test": {FromKind: "java_test", KindName: "kt_jvm_test"}}
			c.Exts[languageName] = javaconfig.Configs{"tests": javaconfig.New(".")}
			pkg := types.NewPackageName("example")
			facts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
				Directory: "tests", SourceSet: testSourceSet, Files: []string{"tests/Example.kt"}, PackageName: pkg,
			})
			if err != nil {
				t.Fatal(err)
			}
			l := NewLanguage().(*javaLang)
			l.sourceFacts["tests"] = facts
			jr := l.Resolver
			r := rule.NewRule(tc.kind, "tests")
			r.SetAttr("srcs", []string{"Example.kt"})
			if tc.testonly {
				r.SetAttr("testonly", true)
			}
			jr.Imports(c, r, rule.EmptyFile("tests/BUILD.bazel", "tests"))
			got := jr.kotlinTestPackages[pkg]
			if tc.want {
				if len(got) != 1 || got[0] != label.New("", "tests", "__pkg__") {
					t.Fatalf("test packages = %v, want indexed test package", got)
				}
			} else if len(got) != 0 {
				t.Fatalf("production rule contributes test packages: %v", got)
			}
		})
	}
}

func TestProviderFactsRetainMergedTestOnlyAttribute(t *testing.T) {
	c := config.New()
	pc := javaconfig.New(".")
	c.Exts[languageName] = javaconfig.Configs{"module": pc}
	l := NewLanguage().(*javaLang)
	jr := l.Resolver
	class := types.NewClassName(types.NewPackageName("example"), "Support")
	r := rule.NewRule("java_library", "support")
	r.SetAttr("testonly", true)
	r.SetPrivateAttr(classesKey, []types.ClassName{class})
	r.SetPrivateAttr(providerFactsKey, generatedProviderFacts{kind: "java_library", sourceSet: productionSourceSet})
	jr.Imports(c, r, rule.EmptyFile("module/BUILD.bazel", "module"))
	if got := jr.providerRules[label.New("", "module", "support")].facts.sourceSet; got != supportSourceSet {
		t.Fatalf("source set = %s, want test support", got)
	}
}
