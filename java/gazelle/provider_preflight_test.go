package gazelle

import (
	"errors"
	"flag"
	"testing"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/javaconfig"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/maven"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/sorted_set"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/bazelbuild/bazel-gazelle/config"
	"github.com/bazelbuild/bazel-gazelle/label"
	"github.com/bazelbuild/bazel-gazelle/resolve"
	"github.com/bazelbuild/bazel-gazelle/rule"
	"github.com/rs/zerolog"
)

type preflightHarness struct {
	c          *config.Config
	lang       *javaLang
	fatalCalls int
}

func newPreflightHarness(pkgs ...string) *preflightHarness {
	c := config.New()
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	rc := &resolve.Configurer{}
	rc.RegisterFlags(fs, "update", c)
	_ = rc.CheckFlags(fs, c)
	configs := javaconfig.Configs{}
	for _, pkg := range pkgs {
		configs[pkg] = javaconfig.New(".")
	}
	c.Exts[languageName] = configs
	l := NewLanguage().(*javaLang)
	l.logger = zerolog.Nop()
	h := &preflightHarness{c: c, lang: l}
	l.fatalHook = func() { h.fatalCalls++ }
	return h
}

func (h *preflightHarness) recordLibrary(pkg, name string, declared ...types.ClassName) *rule.Rule {
	r := rule.NewRule("java_library", name)
	r.SetPrivateAttr(classesKey, declared)
	h.lang.Resolver.Imports(h.c, r, rule.EmptyFile(pkg+"/BUILD.bazel", pkg))
	return r
}

func (h *preflightHarness) recordJavaConsumer(pkg, name string, input types.ResolveInput) *rule.Rule {
	r := rule.NewRule("java_library", name)
	r.SetAttr("srcs", []string{"Client.java"})
	r.SetPrivateAttr(providerImportsKey, input)
	h.lang.Resolver.Imports(h.c, r, rule.EmptyFile(pkg+"/BUILD.bazel", pkg))
	return r
}

func (h *preflightHarness) recordKotlinConsumer(pkg, name string, input types.ResolveInput) *rule.Rule {
	r := rule.NewRule("kt_jvm_library", name)
	r.SetAttr("srcs", []string{"Client.kt"})
	r.SetPrivateAttr(providerImportsKey, input)
	h.lang.Resolver.Imports(h.c, r, rule.EmptyFile(pkg+"/BUILD.bazel", pkg))
	return r
}

func (h *preflightHarness) runPreflight() {
	ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return h.lang.Resolver })
	ix.Finish()
	h.lang.Resolver.preflightProviders(h.c, ix)
}

func applyResolveDirectives(t *testing.T, c *config.Config, rel, directives string) {
	t.Helper()
	f, err := rule.LoadData(rel+"/BUILD.bazel", rel, []byte(directives))
	if err != nil {
		t.Fatal(err)
	}
	(&resolve.Configurer{}).Configure(c, rel, f)
}

func classSet(classes ...types.ClassName) *sorted_set.SortedSet[types.ClassName] {
	return sorted_set.NewSortedSetFn(classes, types.ClassNameLess)
}

func TestPreflightCleanRunMarksDoneAndSucceeds(t *testing.T) {
	t.Run("unambiguous deps and exports", func(t *testing.T) {
		h := newPreflightHarness("lib", "client")
		shared := types.NewClassName(types.NewPackageName("example"), "Shared")
		h.recordLibrary("lib", "lib", shared)
		h.recordJavaConsumer("client", "client", types.ResolveInput{
			ImportedClasses:    classSet(shared),
			ExportedClassNames: classSet(shared),
		})

		h.runPreflight()

		if h.fatalCalls != 0 {
			t.Fatalf("fatalCalls = %d, want 0", h.fatalCalls)
		}
		if !h.lang.Resolver.preflightDone {
			t.Fatal("preflightDone = false, want true")
		}
	})

	t.Run("no recorded providers still marks preflightDone", func(t *testing.T) {
		h := newPreflightHarness("empty")

		h.runPreflight()

		if h.fatalCalls != 0 {
			t.Fatalf("fatalCalls = %d, want 0", h.fatalCalls)
		}
		if !h.lang.Resolver.preflightDone {
			t.Fatal("preflightDone = false, want true when components is nil")
		}
	})
}

func TestPreflightFailsOnAmbiguousExports(t *testing.T) {
	h := newPreflightHarness("a", "b", "client")
	shared := types.NewClassName(types.NewPackageName("example"), "Shared")
	h.recordLibrary("a", "a", shared)
	h.recordLibrary("b", "b", shared)
	h.recordJavaConsumer("client", "client", types.ResolveInput{
		ExportedClassNames: classSet(shared),
	})

	h.runPreflight()

	if h.fatalCalls != 1 {
		t.Fatalf("fatalCalls = %d, want 1", h.fatalCalls)
	}
}

func TestPreflightSkipsJavaStdlibClasses(t *testing.T) {
	h := newPreflightHarness("a", "b", "client")
	stdlibClass := types.NewClassName(types.NewPackageName("java.util"), "CustomHelper")
	h.recordLibrary("a", "a", stdlibClass)
	h.recordLibrary("b", "b", stdlibClass)
	h.recordJavaConsumer("client", "client", types.ResolveInput{
		ImportedClasses: classSet(stdlibClass),
	})

	h.runPreflight()

	if h.fatalCalls != 0 {
		t.Fatalf("fatalCalls = %d, want 0 for java.* stdlib class", h.fatalCalls)
	}
}

func TestPreflightSkipsClassAndPackageOverrides(t *testing.T) {
	shared := types.NewClassName(types.NewPackageName("example"), "Shared")

	t.Run("class resolve override", func(t *testing.T) {
		h := newPreflightHarness("a", "b", "client")
		applyResolveDirectives(t, h.c, "client", "# gazelle:resolve java example.Shared //a:a\n")
		h.recordLibrary("a", "a", shared)
		h.recordLibrary("b", "b", shared)
		h.recordJavaConsumer("client", "client", types.ResolveInput{
			ImportedClasses: classSet(shared),
		})

		h.runPreflight()

		if h.fatalCalls != 0 {
			t.Fatalf("fatalCalls = %d, want 0 with class override", h.fatalCalls)
		}
	})

	t.Run("package resolve override", func(t *testing.T) {
		h := newPreflightHarness("a", "b", "client")
		applyResolveDirectives(t, h.c, "client", "# gazelle:resolve java example //a:a\n")
		h.recordLibrary("a", "a", shared)
		h.recordLibrary("b", "b", shared)
		h.recordJavaConsumer("client", "client", types.ResolveInput{
			ImportedClasses: classSet(shared),
		})

		h.runPreflight()

		if h.fatalCalls != 0 {
			t.Fatalf("fatalCalls = %d, want 0 with package override", h.fatalCalls)
		}
	})
}

func TestPreflightSkipsImplicitClasses(t *testing.T) {
	t.Run("kotlin stdlib class for kotlin target", func(t *testing.T) {
		h := newPreflightHarness("a", "b", "client")
		ktList := types.NewClassName(types.NewPackageName("kotlin.collections"), "List")
		h.recordLibrary("a", "a", ktList)
		h.recordLibrary("b", "b", ktList)
		h.recordKotlinConsumer("client", "client", types.ResolveInput{
			ImportedClasses: classSet(ktList),
		})

		h.runPreflight()

		if h.fatalCalls != 0 {
			t.Fatalf("fatalCalls = %d, want 0 for implicit kotlin stdlib", h.fatalCalls)
		}
	})

	t.Run("self-declared class in exports", func(t *testing.T) {
		h := newPreflightHarness("a", "b")
		shared := types.NewClassName(types.NewPackageName("example"), "Shared")
		h.recordLibrary("b", "b", shared)
		r := rule.NewRule("java_library", "a")
		r.SetAttr("srcs", []string{"Shared.java"})
		r.SetPrivateAttr(classesKey, []types.ClassName{shared})
		r.SetPrivateAttr(providerImportsKey, types.ResolveInput{
			ExportedClassNames: classSet(shared),
		})
		h.lang.Resolver.Imports(h.c, r, rule.EmptyFile("a/BUILD.bazel", "a"))

		h.runPreflight()

		if h.fatalCalls != 0 {
			t.Fatalf("fatalCalls = %d, want 0 for self-declared export", h.fatalCalls)
		}
	})
}

func TestPreflightFailsWhenProviderGraphFailed(t *testing.T) {
	t.Run("preflightProviders", func(t *testing.T) {
		h := newPreflightHarness("client")
		h.lang.Resolver.providersFailed = true

		h.runPreflight()

		if h.fatalCalls != 1 {
			t.Fatalf("fatalCalls = %d, want 1", h.fatalCalls)
		}
		if !h.lang.Resolver.preflightDone {
			t.Fatal("preflightDone = false, want true")
		}
	})

	t.Run("ResolveToJavaExport", func(t *testing.T) {
		h := newPreflightHarness("client")
		h.c.Exts[languageName].(javaconfig.Configs)["client"].SetResolveToJavaExports(true)
		h.c.Exts[javaExportResolverKey] = &javaExportResolverService{resolver: h.lang.Resolver}
		h.lang.Resolver.providersFailed = true

		ResolveToJavaExport(h.c, []resolve.FindResult{{Label: label.New("", "lib", "lib")}}, label.New("", "client", "client"))

		if h.fatalCalls != 1 {
			t.Fatalf("fatalCalls = %d, want 1", h.fatalCalls)
		}
	})
}

type classOwnersMavenResolver struct {
	owners map[string][]label.Label
}

func (r classOwnersMavenResolver) Resolve(pkg types.PackageName, _ map[string]struct{}, _ string) (label.Label, error) {
	return label.NoLabel, &maven.NoExternalImportsError{PackageName: pkg.Name}
}

func (r classOwnersMavenResolver) ResolveClass(class types.ClassName, excluded map[string]struct{}, _ string) (label.Label, error) {
	var remaining []label.Label
	for _, owner := range r.owners[class.FullyQualifiedClassName()] {
		if _, skip := excluded[owner.String()]; !skip {
			remaining = append(remaining, owner)
		}
	}
	if len(remaining) == 0 {
		return label.NoLabel, nil
	}
	if len(remaining) == 1 {
		return remaining[0], nil
	}
	return label.NoLabel, errors.New("multiple maven owners")
}

func TestPreflightAppliesFriendArtifactExclusions(t *testing.T) {
	helper := types.NewClassName(types.NewPackageName("dep"), "Helper")
	setup := func(associates []string) *preflightHarness {
		h := newPreflightHarness("pub", "test")
		h.lang.mavenResolver = classOwnersMavenResolver{
			owners: map[string][]label.Label{
				helper.FullyQualifiedClassName(): {
					label.New("maven", "", "g_main"),
					label.New("maven", "", "g_dep"),
				},
			},
		}

		pubFile, err := rule.LoadData("pub/BUILD.bazel", "pub", []byte(`
kt_jvm_library(name = "main", srcs = ["Main.kt"])
java_export(name = "pub_export", maven_coordinates = "g:main:1.0.0", exports = [":main"])
`))
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range pubFile.Rules {
			h.lang.Resolver.Imports(h.c, r, pubFile)
		}

		testRule := rule.NewRule("kt_jvm_library", "test_lib")
		testRule.SetAttr("srcs", []string{"HelperTest.kt"})
		testRule.SetAttr("testonly", true)
		if len(associates) > 0 {
			testRule.SetAttr("associates", associates)
		}
		testRule.SetPrivateAttr(providerImportsKey, types.ResolveInput{
			ImportedClasses: classSet(helper),
		})
		h.lang.Resolver.Imports(h.c, testRule, rule.EmptyFile("test/BUILD.bazel", "test"))
		return h
	}

	t.Run("excludes friend publication artifact", func(t *testing.T) {
		h := setup([]string{"//pub:main"})
		h.runPreflight()
		if h.fatalCalls != 0 {
			t.Fatalf("fatalCalls = %d, want 0 after excluding friend publication artifact", h.fatalCalls)
		}
	})

	t.Run("without friend association remains ambiguous", func(t *testing.T) {
		h := setup(nil)
		h.runPreflight()
		if h.fatalCalls != 1 {
			t.Fatalf("fatalCalls = %d, want 1 without friend exclusion", h.fatalCalls)
		}
	})
}
