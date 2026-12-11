package gazelle

import (
	"testing"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/javaconfig"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/bazelbuild/bazel-gazelle/config"
	"github.com/bazelbuild/bazel-gazelle/label"
	"github.com/bazelbuild/bazel-gazelle/resolve"
	"github.com/bazelbuild/bazel-gazelle/rule"
)

func TestExactProviderSelectionDiagnosesSelfBeforeSuppressingIt(t *testing.T) {
	c := config.New()
	pc := javaconfig.New(".")
	c.Exts[languageName] = javaconfig.Configs{"module": pc}
	l := NewLanguage().(*javaLang)
	jr := l.Resolver
	f := rule.EmptyFile("module/BUILD.bazel", "module")
	class := types.NewClassName(types.NewPackageName("example"), "Owner")
	for _, name := range []string{"owner", "other"} {
		r := rule.NewRule("java_library", name)
		r.SetPrivateAttr(classesKey, []types.ClassName{class})
		jr.Imports(c, r, f)
	}
	jr.ensureProviders(c)
	ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return jr })
	ix.Finish()
	from := label.New("", "module", "owner")
	if _, err := jr.selectProviderImport(c, pc, class, ix, from, false, false, map[label.Label]struct{}{from: {}}); err == nil {
		t.Fatal("self owner hid a competing exact owner")
	}
}

func TestDuplicateOwnerEvidenceRetainsAllExplicitEmbeds(t *testing.T) {
	owner := label.New("", "generated", "owner")
	one := label.New("", "generated", "one")
	two := label.New("", "generated", "two")
	results := dedupeFindResults([]resolve.FindResult{
		{Label: owner, Embeds: []label.Label{one}},
		{Label: owner, Embeds: []label.Label{two}},
	}, "", label.New("", "consumer", "consumer"))
	if len(results) != 1 || len(results[0].Embeds) != 2 {
		t.Fatalf("owner evidence = %#v, want both explicit embeds", results)
	}
}

func TestKeptTestOnlyRuleIsInvisibleToProductionImports(t *testing.T) {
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
	jr.ensureProviders(c)
	ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return jr })
	ix.Finish()
	selected, err := jr.selectProviderImport(c, pc, class, ix, label.New("", "consumer", "consumer"), false, false, nil)
	if err != nil || selected.Owner.Label != label.NoLabel {
		t.Fatalf("production selected kept testonly provider: %#v, %v", selected, err)
	}
}

func TestSelectProviderImportPackageFallbackRespectsOwnPackageAndMaven(t *testing.T) {
	c := config.New()
	pc := javaconfig.New(".")
	c.Exts[languageName] = javaconfig.Configs{"module": pc}
	l := NewLanguage().(*javaLang)
	jr := l.Resolver
	pkg := types.NewPackageName("example.shared")
	r := rule.NewRule("java_library", "local")
	r.SetPrivateAttr(packagesKey, []types.ResolvableJavaPackage{*types.NewResolvableJavaPackage(pkg, false, false)})
	r.SetPrivateAttr(classesKey, []types.ClassName{types.NewClassName(pkg, "Declared")})
	jr.Imports(c, r, rule.EmptyFile("module/BUILD.bazel", "module"))
	jr.ensureProviders(c)
	ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return jr })
	ix.Finish()

	topLevel := types.NewClassName(pkg, "topLevelFunction")
	selected, err := jr.selectProviderImport(c, pc, topLevel, ix, label.New("", "consumer", "consumer"), false, false, nil)
	if err != nil || selected.Owner.Label != label.New("", "module", "local") {
		t.Fatalf("non-own package fallback = (%#v, %v), want //module:local", selected, err)
	}

	ownSelected, err := jr.selectProviderImport(c, pc, topLevel, ix, label.New("", "consumer", "consumer"), false, true, nil)
	if err != nil || ownSelected.Owner.Label != label.NoLabel {
		t.Fatalf("own-package fallback = (%#v, %v), want NoLabel", ownSelected, err)
	}
}

type packageCrossResolver struct {
	results map[string][]resolve.FindResult
}

func (r *packageCrossResolver) CrossResolve(_ *config.Config, _ *resolve.RuleIndex, imp resolve.ImportSpec, _ string) []resolve.FindResult {
	if imp.Lang != languageName {
		return nil
	}
	return r.results[imp.Imp]
}

func TestSelectProviderImportPackageFallbackDeduplicatesAndProjects(t *testing.T) {
	t.Run("deduplicates current-repo aliases from CrossResolver", func(t *testing.T) {
		c := config.New()
		c.RepoName = "workspace"
		pc := javaconfig.New(".")
		c.Exts[languageName] = javaconfig.Configs{"consumer": pc}
		l := NewLanguage().(*javaLang)
		jr := l.Resolver
		pkg := types.NewPackageName("example.generated")
		cross := &packageCrossResolver{
			results: map[string][]resolve.FindResult{
				types.NewResolvableJavaPackage(pkg, false, false).String(): {
					{Label: label.New("", "generated", "lib")},
					{Label: label.New("workspace", "generated", "lib")},
				},
			},
		}
		ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return jr }, cross)
		ix.Finish()

		selected, err := jr.selectProviderImport(c, pc, types.NewClassName(pkg, "Generated"), ix, label.New("", "consumer", "consumer"), false, false, nil)
		if err != nil || selected.Owner.Label != label.New("", "generated", "lib") {
			t.Fatalf("CrossResolver package fallback = (%#v, %v), want //generated:lib", selected, err)
		}
	})

	t.Run("projects bundled package providers onto shared java_export", func(t *testing.T) {
		c := config.New()
		pc := javaconfig.New(".")
		pc.SetResolveToJavaExports(true)
		c.Exts[languageName] = javaconfig.Configs{"module": pc, "consumer": pc}
		l := NewLanguage().(*javaLang)
		jr := l.Resolver
		pkg := types.NewPackageName("example.bundled")
		f, err := rule.LoadData("module/BUILD.bazel", "module", []byte(`
java_library(name = "one", srcs = ["One.java"])
java_library(name = "two", srcs = ["Two.java"])
java_export(name = "bundle", exports = [":one", ":two"])
`))
		if err != nil {
			t.Fatal(err)
		}
		for i, name := range []string{"One", "Two"} {
			f.Rules[i].SetPrivateAttr(packagesKey, []types.ResolvableJavaPackage{*types.NewResolvableJavaPackage(pkg, false, false)})
			f.Rules[i].SetPrivateAttr(classesKey, []types.ClassName{types.NewClassName(pkg, name)})
		}
		for _, r := range f.Rules {
			jr.Imports(c, r, f)
		}
		jr.ensureProviders(c)
		ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return jr })
		ix.Finish()

		selected, err := jr.selectProviderImport(c, pc, types.NewClassName(pkg, "topLevelFunction"), ix, label.New("", "consumer", "consumer"), false, false, nil)
		if err != nil || selected.Owner.Label != label.New("", "module", "bundle") {
			t.Fatalf("projected package fallback = (%#v, %v), want //module:bundle", selected, err)
		}
	})
}
