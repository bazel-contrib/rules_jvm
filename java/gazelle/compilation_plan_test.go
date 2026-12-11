package gazelle

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"testing"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/javaconfig"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/java"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/sorted_set"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/bazelbuild/bazel-gazelle/config"
	"github.com/bazelbuild/bazel-gazelle/label"
	"github.com/bazelbuild/bazel-gazelle/language"
	"github.com/bazelbuild/bazel-gazelle/resolve"
	"github.com/bazelbuild/bazel-gazelle/rule"
)

func TestSCCGenerationEmitsDependencyOnDeclaredSplitPackageOwner(t *testing.T) {
	const root = "module"
	shared := types.NewPackageName("com.example.shared")
	consumer := types.NewPackageName("com.example.consumer")
	one := types.NewClassName(shared, "One")
	two := types.NewClassName(shared, "Two")
	cfg := javaconfig.New(".")
	if err := cfg.SetModuleGranularity("scc"); err != nil {
		t.Fatal(err)
	}
	c := config.New()
	new(resolve.Configurer).RegisterFlags(nil, "fix", c)
	c.Exts[languageName] = javaconfig.Configs{
		root: cfg, root + "/one": cfg.NewChild(), root + "/two": cfg.NewChild(), root + "/consumer": cfg.NewChild(),
	}
	l := NewLanguage().(*javaLang)
	parsedPackages := map[string]*java.Package{
		root + "/one": {
			Name: shared, Files: sorted_set.NewSortedSet([]string{"One.java"}),
			DeclaredClasses: sorted_set.NewSortedSetFn([]types.ClassName{one}, types.ClassNameLess),
		},
		root + "/two": {
			Name: shared, Files: sorted_set.NewSortedSet([]string{"Two.java"}),
			DeclaredClasses: sorted_set.NewSortedSetFn([]types.ClassName{two}, types.ClassNameLess),
		},
		root + "/consumer": {
			Name: consumer, Files: sorted_set.NewSortedSet([]string{"Consumer.java"}),
			ImportedClasses: sorted_set.NewSortedSetFn([]types.ClassName{one}, types.ClassNameLess),
		},
	}
	for directory, pkg := range parsedPackages {
		if err := l.recordSourceFacts(c, directory, cfg, pkg); err != nil {
			t.Fatal(err)
		}
	}
	plan, err := l.buildCompilationPlan(c, root, "scc")
	if err != nil {
		t.Fatal(err)
	}
	names := plannedLibraryNames(cfg, plan)
	res := language.GenerateResult{}
	l.emitPlannedSourceLibraries(language.GenerateArgs{Config: c, Rel: root}, cfg, plan, names, plannedDependencies(c, plan, names), nil, "", &res)
	for _, r := range res.Gen {
		if r.Name() == "consumer" {
			deps := r.AttrStrings("deps")
			if len(deps) != 1 || deps[0] != ":one" {
				t.Fatalf("consumer deps = %v, want [:one]", deps)
			}
			return
		}
	}
	t.Fatal("consumer library was not generated")
}

func TestSCCCompilationPlanRespectsNestedSubtreeExportOverloadBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name         string
		nestedExport string
		ambiguous    bool
		wantTargets  int
	}{
		{
			name:         "nested subtree export keeps overloaded symbol separate",
			nestedExport: `java_export(name = "nested", maven_coordinates = "example:nested:1")`,
			ambiguous:    true,
			wantTargets:  2,
		},
		{
			name:         "same subtree export collapses overloaded symbol",
			nestedExport: "",
			ambiguous:    true,
			wantTargets:  1,
		},
		{
			name:         "unambiguous internal symbol collapses across nested subtree export",
			nestedExport: `java_export(name = "nested", maven_coordinates = "example:nested:1")`,
			ambiguous:    false,
			wantTargets:  1,
		},
		{
			name:         "nested non-subtree export stops parent boundary inheritance",
			nestedExport: `java_export(name = "other", maven_coordinates = "example:other:1")`,
			ambiguous:    true,
			wantTargets:  1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, c, cfg := newGenerationPlanTest(t, "scc")
			rootFile, err := rule.LoadData("module/BUILD.bazel", "module", []byte(`java_export(name = "module", maven_coordinates = "example:module:1")`))
			if err != nil {
				t.Fatal(err)
			}
			l.buildFiles["module"] = rootFile
			if tc.nestedExport != "" {
				nestedFile, err := rule.LoadData("module/nested/BUILD.bazel", "module/nested", []byte(tc.nestedExport))
				if err != nil {
					t.Fatal(err)
				}
				l.buildFiles["module/nested"] = nestedFile
			}
			overload := types.NewClassName(types.NewPackageName("nested"), "initialize")
			nestedPkg := &java.Package{
				Name:                     overload.PackageName(),
				Files:                    sorted_set.NewSortedSet([]string{"Initialize.kt"}),
				DeclaredClasses:          sorted_set.NewSortedSetFn([]types.ClassName{overload}, types.ClassNameLess),
				InternalClasses:          sorted_set.NewSortedSetFn([]types.ClassName{overload}, types.ClassNameLess),
				AmbiguousInternalClasses: sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
			}
			if tc.ambiguous {
				nestedPkg.AmbiguousInternalClasses = nestedPkg.InternalClasses
			}
			recordGenerationPackage(t, l, c, "module/nested", cfg.NewChild(), nestedPkg)
			recordGenerationPackage(t, l, c, "module/app", cfg.NewChild(), &java.Package{
				Name:            types.NewPackageName("app"),
				Files:           sorted_set.NewSortedSet([]string{"App.kt"}),
				DeclaredClasses: sorted_set.NewSortedSetFn([]types.ClassName{types.NewClassName(types.NewPackageName("app"), "App")}, types.ClassNameLess),
				ImportedClasses: sorted_set.NewSortedSetFn([]types.ClassName{overload}, types.ClassNameLess),
			})
			res := generatePlanForTest(t, l, c, cfg)
			if got := len(res.Gen); got != tc.wantTargets {
				t.Fatalf("generated %d libraries, want %d", got, tc.wantTargets)
			}
		})
	}
}

func newGenerationPlanTest(t *testing.T, granularity string) (*javaLang, *config.Config, *javaconfig.Config) {
	t.Helper()
	cfg := javaconfig.New(".")
	if err := cfg.SetModuleGranularity(granularity); err != nil {
		t.Fatal(err)
	}
	c := config.New()
	new(resolve.Configurer).RegisterFlags(nil, "fix", c)
	c.Exts[languageName] = javaconfig.Configs{"module": cfg}
	return NewLanguage().(*javaLang), c, cfg
}

func recordGenerationPackage(t *testing.T, l *javaLang, c *config.Config, directory string, cfg *javaconfig.Config, pkg *java.Package) {
	t.Helper()
	c.Exts[languageName].(javaconfig.Configs)[directory] = cfg
	if err := l.recordSourceFacts(c, directory, cfg, pkg); err != nil {
		t.Fatal(err)
	}
}

func generatePlanForTest(t *testing.T, l *javaLang, c *config.Config, cfg *javaconfig.Config) language.GenerateResult {
	t.Helper()
	plan, err := l.buildCompilationPlan(c, "module", cfg.ModuleGranularity())
	if err != nil {
		t.Fatal(err)
	}
	names := plannedLibraryNames(cfg, plan)
	res := language.GenerateResult{}
	l.emitPlannedSourceLibraries(language.GenerateArgs{Config: c, Rel: "module"}, cfg, plan, names, plannedDependencies(c, plan, names), nil, "", &res)
	return res
}

func TestPlannedDependenciesUseMappedLibraryNamesAndSurviveResolution(t *testing.T) {
	l, c, cfg := newGenerationPlanTest(t, "scc")
	if err := cfg.SetLibraryNamingConvention("lib-{dirname}"); err != nil {
		t.Fatal(err)
	}
	pkg := types.NewPackageName("com.example.provider")
	provided := types.NewClassName(pkg, "Provided")
	recordGenerationPackage(t, l, c, "module/provider", cfg.NewChild(), &java.Package{
		Name: pkg, Files: sorted_set.NewSortedSet([]string{"Provided.java"}),
		DeclaredClasses: sorted_set.NewSortedSetFn([]types.ClassName{provided}, types.ClassNameLess),
	})
	recordGenerationPackage(t, l, c, "module/consumer", cfg.NewChild(), &java.Package{
		Name: types.NewPackageName("com.example.consumer"), Files: sorted_set.NewSortedSet([]string{"Consumer.java"}),
		ImportedClasses: sorted_set.NewSortedSetFn([]types.ClassName{provided}, types.ClassNameLess),
	})
	res := generatePlanForTest(t, l, c, cfg)
	ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return l.Resolver })
	file := rule.EmptyFile("module/BUILD.bazel", "module")
	for _, r := range res.Gen {
		ix.AddRule(c, r, file)
	}
	ix.Finish()
	l.Resolver.ensureProviders(c)
	for i, r := range res.Gen {
		if r.Name() != "lib-consumer" {
			continue
		}
		input := res.Imports[i].(types.ResolveInput)
		l.Resolver.populateAttr(c, cfg, r, "deps", input.ImportedPackageNames, input.ImportedClasses, ix, false, label.New("", "module", r.Name()), input.PackageNames)
		if got := r.AttrStrings("deps"); !reflect.DeepEqual(got, []string{":lib-provider"}) {
			t.Fatalf("resolved deps = %v, want [:lib-provider]", got)
		}
		return
	}
	t.Fatal("mapped consumer library was not generated")
}

func TestSCCExportIndexUsesPlannedSplitPackageEdges(t *testing.T) {
	l, c, cfg := newGenerationPlanTest(t, "scc")
	cfg.SetResolveToJavaExports(true)
	shared := types.NewPackageName("shared")
	consumer := types.NewClassName(types.NewPackageName("consumer"), "Consumer")
	a := types.NewClassName(shared, "A")
	z := types.NewClassName(shared, "Z")
	for name, pkg := range map[string]*java.Package{
		"a": {Name: shared, Files: sorted_set.NewSortedSet([]string{"A.java"}),
			DeclaredClasses: sorted_set.NewSortedSetFn([]types.ClassName{a}, types.ClassNameLess),
			ImportedClasses: sorted_set.NewSortedSetFn([]types.ClassName{consumer}, types.ClassNameLess)},
		"consumer": {Name: consumer.PackageName(), Files: sorted_set.NewSortedSet([]string{"Consumer.java"}),
			DeclaredClasses: sorted_set.NewSortedSetFn([]types.ClassName{consumer}, types.ClassNameLess),
			ImportedClasses: sorted_set.NewSortedSetFn([]types.ClassName{z}, types.ClassNameLess)},
		"z": {Name: shared, Files: sorted_set.NewSortedSet([]string{"Z.java"}),
			DeclaredClasses: sorted_set.NewSortedSetFn([]types.ClassName{z}, types.ClassNameLess)},
	} {
		recordGenerationPackage(t, l, c, "module/"+name, cfg.NewChild(), pkg)
	}
	export := rule.NewRule("java_export", "published")
	export.SetAttr("exports", []string{":a", ":z"})
	res := generatePlanForTest(t, l, c, cfg)
	if len(res.Gen) != 3 {
		t.Fatalf("generated %d libraries, want three acyclic units", len(res.Gen))
	}
	// Bound stack growth if package lookup reintroduces the false a -> consumer -> a cycle.
	previous := debug.SetMaxStack(256 * 1024)
	defer debug.SetMaxStack(previous)
	file := rule.EmptyFile("module/BUILD.bazel", "module")
	jr := l.Resolver
	jr.Imports(c, export, file)
	for _, r := range res.Gen {
		jr.Imports(c, r, file)
	}
	jr.ensureProviders(c)
	published := label.New("", "module", "published")
	if owners := jr.publicationsForProvider(label.New("", "module", "consumer"), true); !slices.Contains(owners, published) {
		t.Fatalf("consumer publications = %v, want %v", owners, published)
	}
}

func TestModuleBinaryDropsDeletedSupportOwnerAndPreservesOtherRuntimeDependencies(t *testing.T) {
	for _, keptSource := range []bool{false, true} {
		t.Run(fmt.Sprintf("keptSource=%v", keptSource), func(t *testing.T) {
			l, c, cfg := newGenerationPlanTest(t, "module")
			keep := ""
			if keptSource {
				keep = " # keep"
			}
			file, err := rule.LoadData("module/BUILD.bazel", "module", []byte(fmt.Sprintf(`java_library(
    name = "module-test-support",
    srcs = ["support/App.java"],%s
    testonly = True,
)
java_binary(
    name = "App",
    main_class = "support.App",
    runtime_deps = [
        ":module-test-support",
        "//runtime:reviewed", # keep
    ],
)`, keep)))
			if err != nil {
				t.Fatal(err)
			}
			supportCfg := cfg.NewChild()
			supportCfg.SetTestOnly(true)
			main := types.NewClassName(types.NewPackageName("support"), "App")
			recordGenerationPackage(t, l, c, "module/support", supportCfg, &java.Package{
				Name: main.PackageName(), Files: sorted_set.NewSortedSet([]string{"App.java"}),
				Mains: sorted_set.NewSortedSetFn([]types.ClassName{main}, types.ClassNameLess),
			})
			plan, err := l.buildCompilationPlan(c, "module", "module")
			if err != nil {
				t.Fatal(err)
			}
			names := plannedLibraryNames(cfg, plan)
			res := language.GenerateResult{}
			owners, productionLibraries := l.emitPlannedSourceLibraries(language.GenerateArgs{Config: c, File: file, Rel: "module"}, cfg, plan, names, plannedDependencies(c, plan, names), nil, "", &res)
			l.clearProductionLibraryTestOnly(file, &res, classifierFor(c), productionLibraries)
			l.processJavaBinary(file, "module", sorted_set.NewSortedSetFn([]types.ClassName{main}, types.ClassNameLess), nil, owners, &res, cfg)
			markStaleLibrariesForDeletion(file, &res, c.RepoName, classifierFor(c), func(r *rule.Rule) bool { return ruleIsTestOnly(r) })
			if len(res.Empty) != 1 || res.Empty[0].Name() != "module-test-support" {
				t.Fatal("obsolete support library was not marked for deletion")
			}
			for _, generated := range res.Gen {
				if generated.Kind() == "java_binary" {
					rule.MergeRules(generated, file.Rules[1], l.Kinds()["java_binary"].ResolveAttrs, file.Path)
					got := sorted_set.NewSortedSet(file.Rules[1].AttrStrings("runtime_deps")).SortedSlice()
					wanted := []string{":module", "//runtime:reviewed"}
					if keptSource {
						wanted = append(wanted, ":module-test-support")
					}
					want := sorted_set.NewSortedSet(wanted).SortedSlice()
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("runtime_deps = %v, want renamed owner and unrelated runtime dependency", got)
					}
					return
				}
			}
			t.Fatal("support binary was not generated")
		})
	}
}

func TestPlannedProductionTargetsClearOnlyUnkeptAggregateTestOnly(t *testing.T) {
	for _, granularity := range []string{"module", "scc", "package"} {
		for _, extension := range []string{"java", "kt"} {
			for _, keep := range []string{"", " # keep"} {
				t.Run(granularity+"/"+extension+"/"+keep, func(t *testing.T) {
					l, c, cfg := newGenerationPlanTest(t, granularity)
					kind := libraryKindForSources([]string{"Source." + extension})
					file, err := rule.LoadData("module/BUILD.bazel", "module", []byte(fmt.Sprintf(`%s(
    name = "module",
    srcs = ["Source.%s"],
    testonly = True,%s
)
java_binary(
    name = "Source",
    main_class = "production.Source",
    testonly = True,%s
    runtime_deps = [":module"],
)`, kind, extension, keep, keep)))
					if err != nil {
						t.Fatal(err)
					}
					main := types.NewClassName(types.NewPackageName("production"), "Source")
					mains := sorted_set.NewSortedSetFn([]types.ClassName{main}, types.ClassNameLess)
					recordGenerationPackage(t, l, c, "module", cfg, &java.Package{
						Name: types.NewPackageName("production"), Files: sorted_set.NewSortedSet([]string{"Source." + extension}),
						Mains: mains,
					})
					plan, err := l.buildCompilationPlan(c, "module", granularity)
					if err != nil {
						t.Fatal(err)
					}
					names := plannedLibraryNames(cfg, plan)
					for run := 1; run <= 2; run++ {
						res := language.GenerateResult{}
						owners, productionLibraries := l.emitPlannedSourceLibraries(language.GenerateArgs{Config: c, File: file, Rel: "module"}, cfg, plan, names, plannedDependencies(c, plan, names), nil, "", &res)
						l.clearProductionLibraryTestOnly(file, &res, classifierFor(c), productionLibraries)
						l.processJavaBinary(file, "module", mains, nil, owners, &res, cfg)
						if granularity != "package" {
							markStaleLibrariesForDeletion(file, &res, c.RepoName, classifierFor(c), func(*rule.Rule) bool { return false })
						}
						rule.MergeRules(res.Gen[0], file.Rules[0], l.Kinds()[kind].MergeableAttrs, file.Path)
						rule.MergeRules(res.Gen[1], file.Rules[1], l.Kinds()["java_binary"].ResolveAttrs, file.Path)
						for _, target := range file.Rules {
							if got, want := ruleIsTestOnly(target), granularity == "package" || keep != ""; got != want {
								t.Fatalf("run %d: %s testonly = %v, want %v", run, target.Name(), got, want)
							}
						}
					}
				})
			}
		}
	}
}

func TestPlannedDependenciesRespectResolveOverrides(t *testing.T) {
	for _, directive := range []string{
		"# gazelle:resolve java com.example.provider //override:provider",
		"# gazelle:resolve java com.example.provider.Provided //override:provider",
		"# gazelle:resolve_regexp java com\\.example\\.provider.* //override:provider",
	} {
		t.Run(directive, func(t *testing.T) {
			l, c, cfg := newGenerationPlanTest(t, "scc")
			file, err := rule.LoadData("module/BUILD.bazel", "module", []byte(directive+"\n"))
			if err != nil {
				t.Fatal(err)
			}
			new(resolve.Configurer).Configure(c, "module", file)
			pkg := types.NewPackageName("com.example.provider")
			provided := types.NewClassName(pkg, "Provided")
			recordGenerationPackage(t, l, c, "module/provider", cfg.NewChild(), &java.Package{
				Name: pkg, Files: sorted_set.NewSortedSet([]string{"Provided.java"}),
				DeclaredClasses: sorted_set.NewSortedSetFn([]types.ClassName{provided}, types.ClassNameLess),
			})
			recordGenerationPackage(t, l, c, "module/consumer", cfg.NewChild(), &java.Package{
				Name: types.NewPackageName("com.example.consumer"), Files: sorted_set.NewSortedSet([]string{"Consumer.java"}),
				ImportedClasses: sorted_set.NewSortedSetFn([]types.ClassName{provided}, types.ClassNameLess),
				WildcardImports: sorted_set.NewSortedSet([]string{"com.example.provider.Provided.*"}),
			})
			res := generatePlanForTest(t, l, c, cfg)
			for i, r := range res.Gen {
				if r.Name() != "consumer" {
					continue
				}
				if got := r.AttrStrings("deps"); len(got) != 0 {
					t.Fatalf("overridden planned deps = %v, want none", got)
				}
				input := res.Imports[i].(types.ResolveInput)
				ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return l.Resolver })
				file := rule.EmptyFile("module/BUILD.bazel", "module")
				for _, gen := range res.Gen {
					ix.AddRule(c, gen, file)
				}
				ix.Finish()
				l.Resolver.ensureProviders(c)
				l.Resolver.populateAttr(c, cfg, r, "deps", input.ImportedPackageNames, input.ImportedClasses, ix, false, label.New("", "module", r.Name()), input.PackageNames)
				if got := r.AttrStrings("deps"); !reflect.DeepEqual(got, []string{"//override:provider"}) {
					t.Fatalf("resolved deps = %v, want [//override:provider]", got)
				}
				return
			}
			t.Fatal("consumer library was not generated")
		})
	}
}

func TestSCCExportOwnershipIncludesLocalResolveOverrides(t *testing.T) {
	for _, imported := range []string{"provided", "provided.Provided", "provided.*", "class before package"} {
		t.Run(imported, func(t *testing.T) {
			l, c, cfg := newGenerationPlanTest(t, "scc")
			cfg.SetResolveToJavaExports(true)
			directive := "resolve"
			if imported == "provided.*" {
				directive = "resolve_regexp"
			}
			text := fmt.Sprintf("# gazelle:%s java %s :replacement\n", directive, imported)
			if imported == "class before package" {
				text = "# gazelle:resolve java provided :original\n# gazelle:resolve java provided.Provided :replacement\n"
			}
			file, err := rule.LoadData("module/BUILD.bazel", "module", []byte(text))
			if err != nil {
				t.Fatal(err)
			}
			new(resolve.Configurer).Configure(c, "module", file)
			provided := types.NewClassName(types.NewPackageName("provided"), "Provided")
			for name, pkg := range map[string]*java.Package{
				"original": {Name: provided.PackageName(), Files: sorted_set.NewSortedSet([]string{"Provided.java"}),
					DeclaredClasses: sorted_set.NewSortedSetFn([]types.ClassName{provided}, types.ClassNameLess)},
				"replacement": {Name: types.NewPackageName("replacement"), Files: sorted_set.NewSortedSet([]string{"Replacement.java"})},
				"consumer": {Name: types.NewPackageName("consumer"), Files: sorted_set.NewSortedSet([]string{"Consumer.java"}),
					ImportedClasses: sorted_set.NewSortedSetFn([]types.ClassName{provided}, types.ClassNameLess)},
			} {
				recordGenerationPackage(t, l, c, "module/"+name, cfg.NewChild(), pkg)
			}
			export := rule.NewRule("java_export", "published")
			export.SetAttr("exports", []string{":consumer"})
			res := generatePlanForTest(t, l, c, cfg)
			jr := l.Resolver
			jr.Imports(c, export, file)
			for _, r := range res.Gen {
				jr.Imports(c, r, file)
			}
			jr.ensureProviders(c)
			published := label.New("", "module", "published")
			if owners := jr.publicationsForProvider(label.New("", "module", "replacement"), true); !slices.Contains(owners, published) {
				t.Fatal("local override target lost its export owner")
			}
			if owners := jr.publicationsForProvider(label.New("", "module", "original"), true); slices.Contains(owners, published) {
				t.Fatal("export claimed the overridden class provider")
			}
		})
	}
}

func TestAggregateBinaryPreservesTestOnlyForRetainedRuntimeDependencies(t *testing.T) {
	for _, granularity := range []string{"module", "scc"} {
		for _, dependency := range []string{"kept owner", "local testonly", "external", "kept expression"} {
			t.Run(granularity+"/"+dependency, func(t *testing.T) {
				l, c, cfg := newGenerationPlanTest(t, granularity)
				keep, extra, runtimeKeep := "", "", ""
				if dependency == "kept owner" {
					keep = " # keep"
				} else if dependency == "local testonly" {
					extra = `, ":manual-test"`
				} else if dependency == "kept expression" {
					extra, runtimeKeep = ", TEST_SUPPORT", " # keep"
				} else {
					extra = `, "//runtime:test-support"`
				}
				file, err := rule.LoadData("module/BUILD.bazel", "module", []byte(fmt.Sprintf(`TEST_SUPPORT = "//runtime:test-support"
java_library(
    name = "module", srcs = ["App.java"],
    testonly = True,%s
)
java_library(name = "manual-test", srcs = ["Manual.java"], testonly = True)
java_binary(
    name = "App", main_class = "production.App", testonly = True,
    runtime_deps = [":module"%s],%s
)`, keep, extra, runtimeKeep)))
				if err != nil {
					t.Fatal(err)
				}
				main := types.NewClassName(types.NewPackageName("production"), "App")
				mains := sorted_set.NewSortedSetFn([]types.ClassName{main}, types.ClassNameLess)
				recordGenerationPackage(t, l, c, "module", cfg, &java.Package{
					Name: main.PackageName(), Files: sorted_set.NewSortedSet([]string{"App.java"}), Mains: mains,
				})
				plan, err := l.buildCompilationPlan(c, "module", granularity)
				if err != nil {
					t.Fatal(err)
				}
				names := plannedLibraryNames(cfg, plan)
				res := language.GenerateResult{}
				owners, productionLibraries := l.emitPlannedSourceLibraries(language.GenerateArgs{Config: c, File: file, Rel: "module"}, cfg, plan, names, plannedDependencies(c, plan, names), nil, "", &res)
				l.clearProductionLibraryTestOnly(file, &res, classifierFor(c), productionLibraries)
				l.processJavaBinary(file, "module", mains, nil, owners, &res, cfg)
				markStaleLibrariesForDeletion(file, &res, c.RepoName, classifierFor(c), func(*rule.Rule) bool { return false })
				foundBinary := false
				for _, generated := range res.Gen {
					if generated.Kind() == "java_binary" {
						foundBinary = true
						rule.MergeRules(generated, file.Rules[2], l.Kinds()["java_binary"].ResolveAttrs, file.Path)
						if !ruleIsTestOnly(file.Rules[2]) {
							t.Fatal("binary lost testonly while retaining a dependency that requires it")
						}
					}
				}
				if !foundBinary {
					t.Fatal("binary was not generated")
				}
			})
		}
	}
}

func TestSCCLibrariesClassifyRetainedDependenciesBeforeClearingTestOnly(t *testing.T) {
	for _, tc := range []struct {
		name              string
		indirect, support bool
	}{
		{"direct support", false, true},
		{"indirect support", true, true},
		{"indirect production", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, c, cfg := newGenerationPlanTest(t, "scc")
			dependency := "z"
			if tc.indirect {
				dependency = "y"
			}
			file, err := rule.LoadData("module/BUILD.bazel", "module", []byte(fmt.Sprintf(`
java_library(name = "a", srcs = ["a/A.java"], testonly = True, runtime_deps = [":%s"])
java_library(name = "y", srcs = ["y/Y.java"], testonly = True, runtime_deps = [":z"])
java_library(name = "z", srcs = ["z/Z.java"])
`, dependency)))
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"a", "y", "z"} {
				child := cfg.NewChild()
				child.SetTestOnly(name == "z" && tc.support)
				recordGenerationPackage(t, l, c, "module/"+name, child, &java.Package{
					Name: types.NewPackageName(name), Files: sorted_set.NewSortedSet([]string{strings.ToUpper(name) + ".java"}),
				})
			}
			plan, err := l.buildCompilationPlan(c, "module", "scc")
			if err != nil {
				t.Fatal(err)
			}
			names := plannedLibraryNames(cfg, plan)
			for run := 1; run <= 2; run++ {
				res := language.GenerateResult{}
				_, productionLibraries := l.emitPlannedSourceLibraries(language.GenerateArgs{Config: c, File: file, Rel: "module"}, cfg, plan, names, plannedDependencies(c, plan, names), nil, "", &res)
				l.clearProductionLibraryTestOnly(file, &res, classifierFor(c), productionLibraries)
				for _, generated := range res.Gen {
					if got := ruleIsTestOnly(generated); got != tc.support {
						t.Errorf("run %d: %s testonly = %v, want %v", run, generated.Name(), got, tc.support)
					}
					for _, pkg := range generated.PrivateAttr(packagesKey).([]types.ResolvableJavaPackage) {
						if got := strings.HasSuffix(pkg.String(), "!testonly"); got != tc.support {
							t.Errorf("run %d: package %s testonly = %v, want %v", run, pkg.String(), got, tc.support)
						}
					}
					for _, existing := range file.Rules {
						if existing.Name() == generated.Name() {
							info := l.Kinds()[generated.Kind()]
							rule.MergeRules(generated, existing, info.MergeableAttrs, file.Path)
							rule.MergeRules(generated, existing, info.ResolveAttrs, file.Path)
							if got := ruleIsTestOnly(existing); got != tc.support {
								t.Errorf("run %d: merged %s testonly = %v, want %v", run, existing.Name(), got, tc.support)
							}
						}
					}
				}
			}
		})
	}
}

func TestAggregateTargetsPreserveTestOnlyForKeptInputs(t *testing.T) {
	for _, granularity := range []string{"module", "scc"} {
		for _, tc := range []struct {
			name, libraryAttrs, binaryAttrs string
			wantLibrary, wantBinary         bool
		}{
			{"library runtime", `runtime_deps = [":manual-test"],`, "", true, true},
			{"library kept compile", "deps = [\n        \":manual-test\", # keep\n    ],", "", true, true},
			{"library kept support source", "srcs = [\n        \"Fixture.java\", # keep\n    ],", "", true, true},
			{"binary kept compile", "", "deps = [\n        \":manual-test\", # keep\n    ],", false, true},
			{"removed compile dependency", `deps = [":manual-test"],`, "", false, false},
			{"library retained data", `data = [":manual-test"],`, "", true, true},
			{"library retained resources", `resources = [":manual-test"],`, "", true, true},
			{"library retained resource jars", `resource_jars = [":manual-test"],`, "", true, true},
			{"library retained plugins", `plugins = [":manual-test"],`, "", true, true},
			{"library retained exported plugins", `exported_plugins = [":manual-test"],`, "", true, true},
			{"library unknown resources", `resources = RESOURCE_FILES,`, "", true, true},
			{"binary retained data", "", `data = [":manual-test"],`, false, true},
			{"binary unknown data", "", `data = DATA_FILES,`, false, true},
			{"library production data", `data = [":manual-production"],`, "", false, false},
		} {
			t.Run(granularity+"/"+tc.name, func(t *testing.T) {
				l, c, cfg := newGenerationPlanTest(t, granularity)
				file, err := rule.LoadData("module/BUILD.bazel", "module", []byte(fmt.Sprintf(`java_library(
    name = "module", testonly = True,
    %s
)
java_library(name = "manual-test", srcs = ["Manual.java"], testonly = True)
java_binary(
    name = "App", main_class = "production.App", testonly = True,
    runtime_deps = [":module"],
    %s
)
java_library(name = "manual-production", srcs = ["ManualProduction.java"])`, tc.libraryAttrs, tc.binaryAttrs)))
				if err != nil {
					t.Fatal(err)
				}
				main := types.NewClassName(types.NewPackageName("production"), "App")
				mains := sorted_set.NewSortedSetFn([]types.ClassName{main}, types.ClassNameLess)
				recordGenerationPackage(t, l, c, "module", cfg, &java.Package{
					Name: main.PackageName(), Files: sorted_set.NewSortedSet([]string{"App.java"}), Mains: mains,
				})
				plan, err := l.buildCompilationPlan(c, "module", granularity)
				if err != nil {
					t.Fatal(err)
				}
				names := plannedLibraryNames(cfg, plan)
				for run := 1; run <= 2; run++ {
					res := language.GenerateResult{}
					owners, productionLibraries := l.emitPlannedSourceLibraries(language.GenerateArgs{Config: c, File: file, Rel: "module"}, cfg, plan, names, plannedDependencies(c, plan, names), nil, "", &res)
					l.clearProductionLibraryTestOnly(file, &res, classifierFor(c), productionLibraries)
					if got := ruleIsTestOnly(res.Gen[0]); got != tc.wantLibrary {
						t.Errorf("run %d: generated library testonly = %v, want %v", run, got, tc.wantLibrary)
					}
					l.processJavaBinary(file, "module", mains, nil, owners, &res, cfg)
					markStaleLibrariesForDeletion(file, &res, c.RepoName, classifierFor(c), func(*rule.Rule) bool { return false })
					for _, generated := range res.Gen {
						existing := file.Rules[0]
						want := tc.wantLibrary
						if generated.Kind() == "java_binary" {
							existing, want = file.Rules[2], tc.wantBinary
						}
						info := l.Kinds()[generated.Kind()]
						rule.MergeRules(generated, existing, info.MergeableAttrs, file.Path)
						rule.MergeRules(generated, existing, info.ResolveAttrs, file.Path)
						if got := ruleIsTestOnly(existing); got != want {
							t.Errorf("run %d: %s testonly = %v, want %v", run, existing.Name(), got, want)
						}
					}
					switch tc.name {
					case "library runtime":
						if got := file.Rules[0].AttrStrings("runtime_deps"); !reflect.DeepEqual(got, []string{":manual-test"}) {
							t.Errorf("runtime_deps = %v", got)
						}
					case "library kept compile":
						if got := file.Rules[0].AttrStrings("deps"); !reflect.DeepEqual(got, []string{":manual-test"}) {
							t.Errorf("library deps = %v", got)
						}
					case "library kept support source":
						if got := file.Rules[0].AttrStrings("srcs"); !reflect.DeepEqual(got, []string{"Fixture.java", "App.java"}) {
							t.Errorf("srcs = %v", got)
						}
					case "binary kept compile":
						if got := file.Rules[2].AttrStrings("deps"); !reflect.DeepEqual(got, []string{":manual-test"}) {
							t.Errorf("binary deps = %v", got)
						}
					case "removed compile dependency":
						if got := file.Rules[0].AttrStrings("deps"); len(got) != 0 {
							t.Errorf("stale deps = %v", got)
						}
					}
				}
			})
		}
	}
}

func TestBinaryPreservesTestOnlyWhenRuntimeLibraryBecomesSupport(t *testing.T) {
	l, c, _ := newGenerationPlanTest(t, "scc")
	file, err := rule.LoadData("module/BUILD.bazel", "module", []byte(`java_library(name = "support", srcs = ["Support.java"])
java_binary(name = "App", testonly = True, runtime_deps = [":support"])
`))
	if err != nil {
		t.Fatal(err)
	}
	support := rule.NewRule("java_library", "support")
	support.SetAttr("testonly", true)
	binary := rule.NewRule("java_binary", "App")
	binary.SetAttr("runtime_deps", []string{":support"})
	res := language.GenerateResult{Gen: []*rule.Rule{support, binary}}
	clearProductionBinaryTestOnly(file, &res, classifierFor(c))
	rule.MergeRules(binary, file.Rules[1], l.Kinds()["java_binary"].ResolveAttrs, file.Path)
	if !ruleIsTestOnly(file.Rules[1]) {
		t.Fatal("binary lost testonly when its regenerated runtime dependency became support")
	}
}

func TestExportOwnershipRespectsCrossRootResolveOverrides(t *testing.T) {
	for _, tc := range []struct{ name, directives, replacement string }{
		{"class", "# gazelle:resolve java provided.Provided //replacement:replacement\n", "//replacement:replacement"},
		{"package", "# gazelle:resolve java provided //replacement:replacement\n", "//replacement:replacement"},
		{"external", "# gazelle:resolve java provided.Provided @maven//:provided\n", "@maven//:provided"},
		{"class before package", "# gazelle:resolve java provided //other:other\n# gazelle:resolve java provided.Provided //replacement:replacement\n", "//replacement:replacement"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, c, cfg := newGenerationPlanTest(t, "scc")
			cfg.SetResolveToJavaExports(true)
			file, err := rule.LoadData("module/BUILD.bazel", "module", []byte(tc.directives))
			if err != nil {
				t.Fatal(err)
			}
			new(resolve.Configurer).Configure(c, "module", file)
			provided := types.NewClassName(types.NewPackageName("provided"), "Provided")
			consumer := types.NewClassName(types.NewPackageName("consumer"), "Consumer")
			recordGenerationPackage(t, l, c, "module", cfg, &java.Package{
				Name: consumer.PackageName(), Files: sorted_set.NewSortedSet([]string{"Consumer.java"}),
				DeclaredClasses: sorted_set.NewSortedSetFn([]types.ClassName{consumer}, types.ClassNameLess),
				ImportedClasses: sorted_set.NewSortedSetFn([]types.ClassName{provided}, types.ClassNameLess),
			})
			consumerResult := generatePlanForTest(t, l, c, cfg)
			jr := l.Resolver
			for _, root := range []string{"other", "replacement"} {
				otherCfg := javaconfig.New(".")
				if err := otherCfg.SetModuleGranularity("scc"); err != nil {
					t.Fatal(err)
				}
				otherCfg.SetResolveToJavaExports(true)
				pkg := &java.Package{Name: types.NewPackageName(root), Files: sorted_set.NewSortedSet([]string{"Source.java"})}
				if root == "other" {
					pkg.Name = provided.PackageName()
					pkg.DeclaredClasses = sorted_set.NewSortedSetFn([]types.ClassName{provided}, types.ClassNameLess)
					pkg.ImportedClasses = sorted_set.NewSortedSetFn([]types.ClassName{consumer}, types.ClassNameLess)
				}
				recordGenerationPackage(t, l, c, root, otherCfg, pkg)
				plan, err := l.buildCompilationPlan(c, root, "scc")
				if err != nil {
					t.Fatal(err)
				}
				names := plannedLibraryNames(otherCfg, plan)
				res := language.GenerateResult{}
				l.emitPlannedSourceLibraries(language.GenerateArgs{Config: c, Rel: root}, otherCfg, plan, names, plannedDependencies(c, plan, names), nil, "", &res)
				rootFile := rule.EmptyFile(root+"/BUILD.bazel", root)
				for _, r := range res.Gen {
					jr.Imports(c, r, rootFile)
				}
			}
			export := rule.NewRule("java_export", "published")
			export.SetAttr("exports", []string{":module"})
			jr.Imports(c, export, file)
			for _, r := range consumerResult.Gen {
				jr.Imports(c, r, file)
			}
			previous := debug.SetMaxStack(256 * 1024)
			defer debug.SetMaxStack(previous)
			jr.ensureProviders(c)
			ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return l.Resolver })
			ix.Finish()
			input := consumerResult.Imports[0].(types.ResolveInput)
			consumerRule := consumerResult.Gen[0]
			jr.populateAttr(c, cfg, consumerRule, "deps", input.ImportedPackageNames, input.ImportedClasses, ix, false, label.New("", "module", consumerRule.Name()), input.PackageNames)
			got := consumerRule.AttrStrings("deps")
			if len(got) != 1 {
				t.Fatalf("resolved deps = %v, want [%s]", got, tc.replacement)
			}
			actual, err := label.Parse(got[0])
			want, _ := label.Parse(tc.replacement)
			if err != nil || actual.Abs("", "module") != want.Abs("", "module") {
				t.Errorf("resolved deps = %v, want [%s]", got, tc.replacement)
			}
			published := label.New("", "module", "published")
			if owners := jr.publicationsForProvider(label.New("", "other", "other"), true); slices.Contains(owners, published) {
				t.Fatal("export claimed the overridden class owner")
			}
			if tc.replacement == "//replacement:replacement" {
				if owners := jr.publicationsForProvider(label.New("", "replacement", "replacement"), true); !slices.Contains(owners, published) {
					t.Fatal("export lost the replacement owner")
				}
			}
		})
	}
}

func TestGenerationPreservesLoweredDependenciesFromExistingWildcardImports(t *testing.T) {
	for _, classImport := range []bool{false, true} {
		t.Run(fmt.Sprintf("classImport=%v", classImport), func(t *testing.T) {
			l, c, cfg := newGenerationPlanTest(t, "scc")
			pkg := types.NewPackageName("com.example.provider")
			provided := types.NewClassName(pkg, "Provided")
			recordGenerationPackage(t, l, c, "module/provider", cfg.NewChild(), &java.Package{
				Name: pkg, Files: sorted_set.NewSortedSet([]string{"Provided.java"}),
				DeclaredClasses: sorted_set.NewSortedSetFn([]types.ClassName{provided}, types.ClassNameLess),
			})
			consumer := &java.Package{
				Name: types.NewPackageName("com.example.consumer"), Files: sorted_set.NewSortedSet([]string{"Consumer.java"}),
				ImportedPackagesWithoutSpecificClasses: sorted_set.NewSortedSetFn([]types.PackageName{pkg}, types.PackageNameLess),
				WildcardImports:                        sorted_set.NewSortedSet([]string{"com.example.provider.*"}),
			}
			if classImport {
				consumer.ImportedPackagesWithoutSpecificClasses = nil
				consumer.ImportedClasses = sorted_set.NewSortedSetFn([]types.ClassName{provided}, types.ClassNameLess)
				consumer.WildcardImports = sorted_set.NewSortedSet([]string{"com.example.provider.Provided.*"})
			}
			recordGenerationPackage(t, l, c, "module/consumer", cfg.NewChild(), consumer)
			if consumer.WildcardImports.Len() != 1 {
				t.Fatal("recording facts mutated parser provenance")
			}
			for _, r := range generatePlanForTest(t, l, c, cfg).Gen {
				if r.Name() == "consumer" {
					if got := r.AttrStrings("deps"); !reflect.DeepEqual(got, []string{":provider"}) {
						t.Fatalf("planned deps = %v, want [:provider]", got)
					}
					return
				}
			}
			t.Fatal("consumer library was not generated")
		})
	}
}

func TestPlannedDependenciesKeepLocalImportsAlongsideClassOverrides(t *testing.T) {
	for _, splitOwners := range []bool{false, true} {
		for _, packageOverride := range []bool{false, true} {
			t.Run(fmt.Sprintf("splitOwners=%v/packageOverride=%v", splitOwners, packageOverride), func(t *testing.T) {
				l, c, cfg := newGenerationPlanTest(t, "scc")
				directive := "# gazelle:resolve java com.example.provider.A //override:provider\n"
				if packageOverride {
					directive += "# gazelle:resolve java com.example.provider //override:provider\n"
				}
				file, err := rule.LoadData("module/BUILD.bazel", "module", []byte(directive))
				if err != nil {
					t.Fatal(err)
				}
				new(resolve.Configurer).Configure(c, "module", file)
				pkg := types.NewPackageName("com.example.provider")
				a, b := types.NewClassName(pkg, "A"), types.NewClassName(pkg, "B")
				owners := map[string][]types.ClassName{"provider": {a, b}}
				if splitOwners {
					owners = map[string][]types.ClassName{"overridden": {a}, "provider": {b}}
				}
				for directory, classes := range owners {
					recordGenerationPackage(t, l, c, "module/"+directory, cfg.NewChild(), &java.Package{
						Name: pkg, Files: sorted_set.NewSortedSet([]string{"Source.java"}),
						DeclaredClasses: sorted_set.NewSortedSetFn(classes, types.ClassNameLess),
					})
				}
				recordGenerationPackage(t, l, c, "module/consumer", cfg.NewChild(), &java.Package{
					Name: types.NewPackageName("com.example.consumer"), Files: sorted_set.NewSortedSet([]string{"Consumer.java"}),
					ImportedClasses: sorted_set.NewSortedSetFn([]types.ClassName{a, b}, types.ClassNameLess),
				})
				res := generatePlanForTest(t, l, c, cfg)
				ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return l.Resolver })
				for _, r := range res.Gen {
					ix.AddRule(c, r, file)
				}
				ix.Finish()
				l.Resolver.ensureProviders(c)
				for i, r := range res.Gen {
					if r.Name() != "consumer" {
						continue
					}
					planned := []string{":provider"}
					resolved := []string{":provider", "//override:provider"}
					if packageOverride {
						planned = nil
						resolved = []string{"//override:provider"}
					}
					if got := r.AttrStrings("deps"); !reflect.DeepEqual(got, planned) {
						t.Errorf("planned deps = %v, want %v", got, planned)
					}
					input := res.Imports[i].(types.ResolveInput)
					l.Resolver.populateAttr(c, cfg, r, "deps", input.ImportedPackageNames, input.ImportedClasses, ix, false, label.New("", "module", r.Name()), input.PackageNames)
					if got := r.AttrStrings("deps"); !reflect.DeepEqual(got, resolved) {
						t.Errorf("resolved deps = %v, want %v", got, resolved)
					}
					return
				}
				t.Fatal("consumer library was not generated")
			})
		}
	}
}

func TestModuleGenerationKeepsTestSupportInASeparateTestOnlyUnit(t *testing.T) {
	l, c, cfg := newGenerationPlanTest(t, "module")
	pkg := types.NewPackageName("com.example")
	provided := types.NewClassName(pkg, "Provided")
	recordGenerationPackage(t, l, c, "module/main", cfg.NewChild(), &java.Package{
		Name: pkg, Files: sorted_set.NewSortedSet([]string{"Provided.java"}),
		DeclaredClasses: sorted_set.NewSortedSetFn([]types.ClassName{provided}, types.ClassNameLess),
	})
	supportCfg := cfg.NewChild()
	supportCfg.SetTestOnly(true)
	recordGenerationPackage(t, l, c, "module/support", supportCfg, &java.Package{
		Name: pkg, Files: sorted_set.NewSortedSet([]string{"Support.java"}),
		ImportedClasses: sorted_set.NewSortedSetFn([]types.ClassName{provided}, types.ClassNameLess),
	})
	res := generatePlanForTest(t, l, c, cfg)
	if len(res.Gen) != 2 {
		t.Fatalf("generated %d libraries, want two", len(res.Gen))
	}
	for _, r := range res.Gen {
		switch r.Name() {
		case "module":
			if ruleIsTestOnly(r) || !reflect.DeepEqual(r.AttrStrings("srcs"), []string{"main/Provided.java"}) {
				t.Fatalf("production library includes test support: %s", r.Name())
			}
		case "module-test-support":
			if !ruleIsTestOnly(r) || !reflect.DeepEqual(r.AttrStrings("srcs"), []string{"support/Support.java"}) || !reflect.DeepEqual(r.AttrStrings("deps"), []string{":module"}) {
				t.Fatalf("test support library has incorrect ownership or deps: %s", r.Name())
			}
		default:
			t.Fatalf("unexpected library %s", r.Name())
		}
	}
}

func TestKotlinSupportCanAccessInternalProductionDeclarationsInOtherPackages(t *testing.T) {
	for _, granularity := range []string{"module", "scc"} {
		t.Run(granularity, func(t *testing.T) {
			l, c, cfg := newGenerationPlanTest(t, granularity)
			internal := types.NewClassName(types.NewPackageName("main"), "Internal")
			recordGenerationPackage(t, l, c, "module/main", cfg.NewChild(), &java.Package{
				Name: internal.PackageName(), Files: sorted_set.NewSortedSet([]string{"Internal.kt"}),
				DeclaredClasses: sorted_set.NewSortedSetFn([]types.ClassName{internal}, types.ClassNameLess),
				InternalClasses: sorted_set.NewSortedSetFn([]types.ClassName{internal}, types.ClassNameLess),
			})
			supportCfg := cfg.NewChild()
			supportCfg.SetTestOnly(true)
			recordGenerationPackage(t, l, c, "module/support", supportCfg, &java.Package{
				Name: types.NewPackageName("support"), Files: sorted_set.NewSortedSet([]string{"Fixture.kt"}),
				ImportedClasses: sorted_set.NewSortedSetFn([]types.ClassName{internal}, types.ClassNameLess),
			})
			res := generatePlanForTest(t, l, c, cfg)
			ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return l.Resolver })
			file := rule.EmptyFile("module/BUILD.bazel", "module")
			for _, r := range res.Gen {
				ix.AddRule(c, r, file)
			}
			ix.Finish()
			l.Resolver.ensureProviders(c)
			for i, r := range res.Gen {
				l.Resolve(c, ix, nil, r, res.Imports[i], label.New("", "module", r.Name()))
				if ruleIsTestOnly(r) {
					want := ":module"
					if granularity == "scc" {
						want = ":main"
					}
					if got := r.AttrStrings("associates"); !reflect.DeepEqual(got, []string{want}) {
						t.Errorf("support associates = %v, want [%s]", got, want)
					}
				}
			}
		})
	}
}

func TestAggregateSupportRetainsProductionFriendshipAcrossBazelPackages(t *testing.T) {
	for _, granularity := range []string{"module", "scc"} {
		t.Run(granularity, func(t *testing.T) {
			l, c, cfg := newGenerationPlanTest(t, granularity)
			pkg := types.NewPackageName("com.example")
			supportCfg := cfg.NewChild()
			supportCfg.SetTestOnly(true)
			recordGenerationPackage(t, l, c, "module/support", supportCfg, &java.Package{
				Name: pkg, Files: sorted_set.NewSortedSet([]string{"Fixture.kt"}),
			})
			productionCfg := javaconfig.New(".")
			if err := productionCfg.SetModuleGranularity("scc"); err != nil {
				t.Fatal(err)
			}
			c.Exts[languageName].(javaconfig.Configs)["production"] = productionCfg
			main := rule.NewRule("kt_jvm_library", "main")
			main.SetAttr("srcs", []string{"Internal.kt"})
			main.SetPrivateAttr(packagesKey, []types.ResolvableJavaPackage{*types.NewResolvableJavaPackage(pkg, false, false)})
			l.kotlinLibraries["//production:main"] = true
			ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return l.Resolver })
			ix.AddRule(c, main, rule.EmptyFile("production/BUILD.bazel", "production"))
			ix.Finish()
			res := generatePlanForTest(t, l, c, cfg)
			for i, r := range res.Gen {
				l.Resolver.populateAssociatesAttr(c, ix, res.Imports[i].(types.ResolveInput), r, true, label.New("", "module", r.Name()))
				excludeKotlinAssociatesFromDeps(c, r, label.New("", "module", r.Name()))
				if got := r.AttrStrings("associates"); !reflect.DeepEqual(got, []string{"//production:main"}) {
					t.Errorf("support associates = %v, want [//production:main]", got)
				}
				if got := r.AttrString("module_name"); got != "" {
					t.Errorf("associated support module_name = %q, want inherited identity", got)
				}
			}
		})
	}
}

func TestSCCSupportKeepsSupportDependenciesOutsideProductionAssociates(t *testing.T) {
	l, c, cfg := newGenerationPlanTest(t, "scc")
	internal := types.NewClassName(types.NewPackageName("main"), "Internal")
	fixture := types.NewClassName(types.NewPackageName("external"), "Fixture")
	recordGenerationPackage(t, l, c, "module/main", cfg.NewChild(), &java.Package{
		Name: internal.PackageName(), Files: sorted_set.NewSortedSet([]string{"Internal.kt"}),
		InternalClasses: sorted_set.NewSortedSetFn([]types.ClassName{internal}, types.ClassNameLess),
	})
	supportCfg := cfg.NewChild()
	supportCfg.SetTestOnly(true)
	recordGenerationPackage(t, l, c, "module/fixture", supportCfg, &java.Package{
		Name: fixture.PackageName(), Files: sorted_set.NewSortedSet([]string{"Fixture.kt"}),
		DeclaredClasses: sorted_set.NewSortedSetFn([]types.ClassName{fixture}, types.ClassNameLess),
	})
	recordGenerationPackage(t, l, c, "module/consumer", supportCfg.NewChild(), &java.Package{
		Name: types.NewPackageName("consumer"), Files: sorted_set.NewSortedSet([]string{"Consumer.kt"}),
		ImportedClasses: sorted_set.NewSortedSetFn([]types.ClassName{internal, fixture}, types.ClassNameLess),
	})
	c.Exts[languageName].(javaconfig.Configs)["production"] = cfg.NewChild()
	main := rule.NewRule("kt_jvm_library", "main")
	main.SetAttr("srcs", []string{"External.kt"})
	main.SetPrivateAttr(packagesKey, []types.ResolvableJavaPackage{*types.NewResolvableJavaPackage(fixture.PackageName(), false, false)})
	l.kotlinLibraries["//production:main"] = true
	ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return l.Resolver })
	ix.AddRule(c, main, rule.EmptyFile("production/BUILD.bazel", "production"))
	res := generatePlanForTest(t, l, c, cfg)
	file := rule.EmptyFile("module/BUILD.bazel", "module")
	for _, r := range res.Gen {
		ix.AddRule(c, r, file)
	}
	ix.Finish()
	for _, name := range []string{"fixture", "consumer"} {
		found := false
		for i, r := range res.Gen {
			if r.Name() != name {
				continue
			}
			found = true
			l.Resolver.populateAssociatesAttr(c, ix, res.Imports[i].(types.ResolveInput), r, true, label.New("", "module", name))
			excludeKotlinAssociatesFromDeps(c, r, label.New("", "module", name))
			want := "//production:main"
			if name == "consumer" {
				want = ":main"
				if got := r.AttrStrings("deps"); !reflect.DeepEqual(got, []string{":fixture"}) {
					t.Errorf("consumer deps = %v, want [:fixture]", got)
				}
			}
			if got := r.AttrStrings("associates"); !reflect.DeepEqual(got, []string{want}) {
				t.Errorf("%s associates = %v, want [%s]", name, got, want)
			}
		}
		if !found {
			t.Fatalf("%s library was not generated", name)
		}
	}
}

func TestSCCSupportPreservesCompleteKeptAssociates(t *testing.T) {
	l, c, cfg := newGenerationPlanTest(t, "scc")
	cfg.SetTestOnly(true)
	file, err := rule.LoadData("module/BUILD.bazel", "module", []byte(`kt_jvm_library(
    name = "consumer",
    srcs = ["Consumer.kt"],
    testonly = True,
    associates = [":fixture", ":production"], # keep
)`))
	if err != nil {
		t.Fatal(err)
	}
	consumer := rule.NewRule("kt_jvm_library", "consumer")
	consumer.SetAttr("srcs", []string{"Consumer.kt"})
	consumer.SetAttr("testonly", true)
	consumer.SetAttr("module_name", "module")
	consumer.SetAttr("deps", []string{":fixture", ":production", ":unrelated"})
	copyExistingAssociates(file, consumer)
	input := types.ResolveInput{PackageNames: sorted_set.NewSortedSetFn([]types.PackageName{types.NewPackageName("support")}, types.PackageNameLess)}
	l.Resolver.populateAssociatesAttr(c, nil, input, consumer, true, label.New("", "module", "consumer"))
	excludeKotlinAssociatesFromDeps(c, consumer, label.New("", "module", "consumer"))
	rule.MergeRules(consumer, file.Rules[0], l.Kinds()["kt_jvm_library"].ResolveAttrs, file.Path)
	if got := file.Rules[0].AttrStrings("associates"); !reflect.DeepEqual(got, []string{":fixture", ":production"}) {
		t.Errorf("associates = %v, want [:fixture :production]", got)
	}
	if got := file.Rules[0].AttrStrings("deps"); !reflect.DeepEqual(got, []string{":unrelated"}) {
		t.Errorf("deps = %v, want [:unrelated]", got)
	}
	if got := consumer.AttrString("module_name"); got != "" {
		t.Errorf("module_name = %q, want inherited fixture identity", got)
	}
}

func TestCompilationPlanRetainsFactsAfterParserPackageMutation(t *testing.T) {
	l, c, cfg := newGenerationPlanTest(t, "module")
	pkg := &java.Package{Name: types.NewPackageName("com.example"), Files: sorted_set.NewSortedSet([]string{"Original.java"})}
	recordGenerationPackage(t, l, c, "module/owned", cfg.NewChild(), pkg)
	pkg.Files.Add("Added.java")
	res := generatePlanForTest(t, l, c, cfg)
	if len(res.Gen) != 1 || !reflect.DeepEqual(res.Gen[0].AttrStrings("srcs"), []string{"owned/Original.java"}) {
		t.Fatal("parser mutation changed planned sources")
	}
}

func TestCompilationPlanExcludesPackageAndNestedModuleBoundaries(t *testing.T) {
	l, c, cfg := newGenerationPlanTest(t, "module")
	for _, child := range []struct{ name, granularity string }{
		{"owned", "module"}, {"package", "package"}, {"nested", "scc"},
	} {
		childCfg := cfg.NewChild()
		if child.name != "owned" {
			if err := childCfg.SetModuleGranularity(child.granularity); err != nil {
				t.Fatal(err)
			}
		}
		recordGenerationPackage(t, l, c, "module/"+child.name, childCfg, &java.Package{
			Name: types.NewPackageName("com.example." + child.name), Files: sorted_set.NewSortedSet([]string{"Source.java"}),
		})
	}
	res := generatePlanForTest(t, l, c, cfg)
	if len(res.Gen) != 1 || !reflect.DeepEqual(res.Gen[0].AttrStrings("srcs"), []string{"owned/Source.java"}) {
		t.Fatal("aggregate includes sources owned by another boundary")
	}
}

func TestCoarsePlanPreservesWorkspaceRootLibraryName(t *testing.T) {
	for _, granularity := range []string{"package", "module"} {
		t.Run(granularity, func(t *testing.T) {
			l, c, cfg := newGenerationPlanTest(t, granularity)
			recordGenerationPackage(t, l, c, "", cfg, &java.Package{
				Name: types.NewPackageName("com.example"), Files: sorted_set.NewSortedSet([]string{"Source.java"}),
			})
			plan, err := l.buildCompilationPlan(c, "", granularity)
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range plannedLibraryNames(cfg, plan) {
				if name != "." {
					t.Fatalf("workspace root library name = %q, want existing name %q", name, ".")
				}
			}
		})
	}
}

func TestModuleGenerationPreservesLibraryKindWithKotlinTests(t *testing.T) {
	l, c, cfg := newGenerationPlanTest(t, "module")
	recordGenerationPackage(t, l, c, "module/main", cfg.NewChild(), &java.Package{
		Name: types.NewPackageName("com.example"), Files: sorted_set.NewSortedSet([]string{"Source.java"}),
	})
	recordGenerationPackage(t, l, c, "module/test", cfg.NewChild(), &java.Package{
		Name: types.NewPackageName("com.example.test"), Files: sorted_set.NewSortedSet([]string{"SourceTest.kt"}), TestPackage: true,
	})
	res := generatePlanForTest(t, l, c, cfg)
	if len(res.Gen) != 1 || res.Gen[0].Kind() != "kt_jvm_library" {
		t.Fatal("coarse library kind changed when Kotlin tests are present")
	}
}

func TestBinaryInheritsItsPlannedTestSupportOwnersTestOnlyStatus(t *testing.T) {
	l, c, cfg := newGenerationPlanTest(t, "module")
	pkg := types.NewPackageName("com.example")
	main := types.NewClassName(pkg, "SupportApp")
	supportCfg := cfg.NewChild()
	supportCfg.SetTestOnly(true)
	recordGenerationPackage(t, l, c, "module/support", supportCfg, &java.Package{
		Name: pkg, Files: sorted_set.NewSortedSet([]string{"SupportApp.java"}),
		Mains: sorted_set.NewSortedSetFn([]types.ClassName{main}, types.ClassNameLess),
	})
	plan, err := l.buildCompilationPlan(c, "module", "module")
	if err != nil {
		t.Fatal(err)
	}
	names := plannedLibraryNames(cfg, plan)
	res := language.GenerateResult{}
	owners, productionLibraries := l.emitPlannedSourceLibraries(language.GenerateArgs{Config: c, Rel: "module"}, cfg, plan, names, plannedDependencies(c, plan, names), nil, "", &res)
	l.clearProductionLibraryTestOnly(nil, &res, classifierFor(c), productionLibraries)
	l.processJavaBinary(nil, "module", sorted_set.NewSortedSetFn([]types.ClassName{main}, types.ClassNameLess), nil, owners, &res, cfg)
	for _, r := range res.Gen {
		if r.Kind() == "java_binary" {
			if !ruleIsTestOnly(r) {
				t.Fatal("binary depends on a planned testonly library without being testonly")
			}
			return
		}
	}
	t.Fatal("test support binary was not generated")
}

func TestPlannedLibrariesPreserveAnnotationImportsByGranularity(t *testing.T) {
	for _, granularity := range []string{"package", "module", "scc"} {
		t.Run(granularity, func(t *testing.T) {
			l, c, cfg := newGenerationPlanTest(t, granularity)
			annotation := types.NewClassName(types.NewPackageName("com.example.annotations"), "Generate")
			processor := types.NewClassName(types.NewPackageName("com.example.processor"), "Processor")
			extra := types.NewClassName(types.NewPackageName("com.example.generated"), "Generated")
			cfg.AddAnnotationProcessorPlugin(annotation, processor)
			cfg.AddAnnotationProcessorExtraImport(annotation, extra)
			recordGenerationPackage(t, l, c, "module", cfg, &java.Package{
				Name: types.NewPackageName("com.example"), Files: sorted_set.NewSortedSet([]string{"Source.java"}),
				PerClassMetadata: map[string]java.PerClassMetadata{
					"com.example.Source": {AnnotationClassNames: sorted_set.NewSortedSetFn([]types.ClassName{annotation}, types.ClassNameLess)},
				},
			})
			res := generatePlanForTest(t, l, c, cfg)
			if len(res.Gen) != 1 {
				t.Fatalf("generated %d libraries, want one", len(res.Gen))
			}
			input := res.Imports[0].(types.ResolveInput)
			if !input.AnnotationProcessors.Contains(processor) {
				t.Fatal("annotation processor was lost")
			}
			if !input.ImportedClasses.Contains(extra) {
				t.Fatal("configured annotation import was lost")
			}
		})
	}
}

func TestModuleGenerationPreservesAnnotationProcessorsFromTests(t *testing.T) {
	l, c, cfg := newGenerationPlanTest(t, "module")
	annotation := types.NewClassName(types.NewPackageName("com.example.annotations"), "Generate")
	processor := types.NewClassName(types.NewPackageName("com.example.processor"), "Processor")
	cfg.AddAnnotationProcessorPlugin(annotation, processor)
	recordGenerationPackage(t, l, c, "module/main", cfg.NewChild(), &java.Package{
		Name: types.NewPackageName("com.example"), Files: sorted_set.NewSortedSet([]string{"Source.java"}),
	})
	recordGenerationPackage(t, l, c, "module/test", cfg.NewChild(), &java.Package{
		Name: types.NewPackageName("com.example.test"), Files: sorted_set.NewSortedSet([]string{"SourceTest.java"}), TestPackage: true,
		PerClassMetadata: map[string]java.PerClassMetadata{
			"com.example.test.SourceTest": {AnnotationClassNames: sorted_set.NewSortedSetFn([]types.ClassName{annotation}, types.ClassNameLess)},
		},
	})
	res := generatePlanForTest(t, l, c, cfg)
	if len(res.Gen) != 1 || !res.Imports[0].(types.ResolveInput).AnnotationProcessors.Contains(processor) {
		t.Fatal("coarse library lost the aggregate's annotation processor")
	}
}

func TestAggregateProductionTargetsPreserveUnevaluatedTestOnly(t *testing.T) {
	for _, expression := range []string{"TEST_ONLY", `select({"//conditions:default": True})`} {
		t.Run(expression, func(t *testing.T) {
			l, c, cfg := newGenerationPlanTest(t, "module")
			file, err := rule.LoadData("module/BUILD.bazel", "module", []byte(fmt.Sprintf(`
java_library(name = "module", srcs = ["App.java"], testonly = %s)
java_binary(name = "App", main_class = "production.App", runtime_deps = [":module"], testonly = %s)
`, expression, expression)))
			if err != nil {
				t.Fatal(err)
			}
			main := types.NewClassName(types.NewPackageName("production"), "App")
			mains := sorted_set.NewSortedSetFn([]types.ClassName{main}, types.ClassNameLess)
			recordGenerationPackage(t, l, c, "module", cfg, &java.Package{
				Name: main.PackageName(), Files: sorted_set.NewSortedSet([]string{"App.java"}), Mains: mains,
			})
			plan, err := l.buildCompilationPlan(c, "module", "module")
			if err != nil {
				t.Fatal(err)
			}
			names := plannedLibraryNames(cfg, plan)
			res := language.GenerateResult{}
			owners, productionLibraries := l.emitPlannedSourceLibraries(language.GenerateArgs{Config: c, File: file, Rel: "module"}, cfg, plan, names, plannedDependencies(c, plan, names), nil, "", &res)
			l.clearProductionLibraryTestOnly(file, &res, classifierFor(c), productionLibraries)
			l.processJavaBinary(file, "module", mains, nil, owners, &res, cfg)
			clearProductionBinaryTestOnly(file, &res, classifierFor(c))
			for i, generated := range res.Gen {
				info := l.Kinds()[generated.Kind()]
				rule.MergeRules(generated, file.Rules[i], info.MergeableAttrs, file.Path)
				rule.MergeRules(generated, file.Rules[i], info.ResolveAttrs, file.Path)
				if file.Rules[i].Attr("testonly") == nil {
					t.Errorf("%s lost unevaluated testonly", generated.Name())
				}
			}
			expected := "testonly = TEST_ONLY"
			if strings.HasPrefix(expression, "select(") {
				expected = "testonly = select({"
			}
			if got := string(file.Format()); strings.Count(got, expected) != 2 {
				t.Fatalf("testonly expressions changed: %s", got)
			}
		})
	}
}

func TestModuleKotlinSuiteFriendsProductionInAnotherLanguagePackage(t *testing.T) {
	l, c, cfg := newGenerationPlanTest(t, "module")
	provided := types.NewClassName(types.NewPackageName("production"), "Provided")
	recordGenerationPackage(t, l, c, "module/main", cfg.NewChild(), &java.Package{
		Name: provided.PackageName(), Files: sorted_set.NewSortedSet([]string{"Provided.kt"}),
		DeclaredClasses: sorted_set.NewSortedSetFn([]types.ClassName{provided}, types.ClassNameLess),
	})
	res := generatePlanForTest(t, l, c, cfg)
	tests := types.NewPackageName("tests")
	suite := rule.NewRule("java_test_suite", "module-test")
	suite.SetAttr("srcs", []string{"test/ProvidedTest.kt"})
	suite.SetAttr("deps", []string{":module"})
	input := types.ResolveInput{
		PackageNames:         sorted_set.NewSortedSetFn([]types.PackageName{tests}, types.PackageNameLess),
		ImportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{provided.PackageName()}, types.PackageNameLess),
		ImportedClasses:      sorted_set.NewSortedSetFn([]types.ClassName{provided}, types.ClassNameLess),
	}
	ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return l.Resolver })
	file := rule.EmptyFile("module/BUILD.bazel", "module")
	for _, r := range res.Gen {
		ix.AddRule(c, r, file)
	}
	ix.Finish()
	l.Resolver.ensureProviders(c)
	l.Resolve(c, ix, nil, suite, input, label.New("", "module", suite.Name()))
	if got := suite.AttrStrings("associates"); !reflect.DeepEqual(got, []string{":module"}) {
		t.Fatalf("suite associates = %v, want [:module]", got)
	}
	if got := suite.AttrStrings("deps"); len(got) != 0 {
		t.Fatalf("production friend remains in deps: %v", got)
	}
}

func TestModuleSupportExportsProductionTypesInTheSameLanguagePackage(t *testing.T) {
	l, c, cfg := newGenerationPlanTest(t, "module")
	pkg := types.NewPackageName("shared")
	provided := types.NewClassName(pkg, "Provided")
	recordGenerationPackage(t, l, c, "module/main", cfg.NewChild(), &java.Package{
		Name: pkg, Files: sorted_set.NewSortedSet([]string{"Provided.java"}),
		DeclaredClasses: sorted_set.NewSortedSetFn([]types.ClassName{provided}, types.ClassNameLess),
	})
	supportCfg := cfg.NewChild()
	supportCfg.SetTestOnly(true)
	recordGenerationPackage(t, l, c, "module/support", supportCfg, &java.Package{
		Name: pkg, Files: sorted_set.NewSortedSet([]string{"Support.java"}),
		ImportedClasses: sorted_set.NewSortedSetFn([]types.ClassName{provided}, types.ClassNameLess),
		ExportedClasses: sorted_set.NewSortedSetFn([]types.ClassName{provided}, types.ClassNameLess),
	})
	res := generatePlanForTest(t, l, c, cfg)
	ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return l.Resolver })
	file := rule.EmptyFile("module/BUILD.bazel", "module")
	for _, r := range res.Gen {
		ix.AddRule(c, r, file)
	}
	ix.Finish()
	l.Resolver.ensureProviders(c)
	for i, r := range res.Gen {
		if !ruleIsTestOnly(r) {
			continue
		}
		input := res.Imports[i].(types.ResolveInput)
		if !input.ExportedClassNames.Contains(provided) {
			t.Error("support API lost production class")
		}
		l.Resolve(c, ix, nil, r, input, label.New("", "module", r.Name()))
		if got := r.AttrStrings("exports"); !reflect.DeepEqual(got, []string{":module"}) {
			t.Errorf("support exports = %v, want [:module]", got)
		}
	}
}

func TestPlannedLibraryOwnsDefaultKotlinFacadeImports(t *testing.T) {
	for _, granularity := range []string{"module", "scc", "package"} {
		t.Run(granularity, func(t *testing.T) {
			l, c, cfg := newGenerationPlanTest(t, granularity)
			pkg := types.NewPackageName("shared")
			facade := types.NewClassName(pkg, "UtilsKt")
			recordGenerationPackage(t, l, c, "module", cfg, &java.Package{
				Name: pkg, Files: sorted_set.NewSortedSet([]string{"Utils.kt", "Consumer.java"}),
				ImportedClasses:  sorted_set.NewSortedSetFn([]types.ClassName{facade}, types.ClassNameLess),
				PerClassMetadata: map[string]java.PerClassMetadata{facade.FullyQualifiedClassName(): {}},
			})
			res := generatePlanForTest(t, l, c, cfg)
			input := res.Imports[0].(types.ResolveInput)
			if input.ImportedClasses.Contains(facade) {
				t.Error("locally compiled Kotlin facade remains an external import")
			}
			found := false
			for _, class := range res.Gen[0].PrivateAttr(classesKey).([]types.ClassName) {
				if class.FullyQualifiedClassName() == facade.FullyQualifiedClassName() {
					found = true
				}
			}
			if !found {
				t.Error("Kotlin facade is not indexed as locally owned")
			}
		})
	}
}

func TestPlannedLibraryUsesParsedKotlinFacadeOwnership(t *testing.T) {
	for _, tc := range []struct{ filename, facade, imported string }{
		{"Utils.kt", "LocalUtils", "UtilsKt"},
		{"utils.kt", "UtilsKt", "utilsKt"},
		{"ClassOnly.kt", "ClassOnly", "ClassOnlyKt"},
	} {
		t.Run(tc.filename+"/"+tc.facade, func(t *testing.T) {
			l, c, cfg := newGenerationPlanTest(t, "module")
			file, err := rule.LoadData("module/BUILD.bazel", "module", []byte("# gazelle:resolve java shared."+tc.imported+" //external:utils\n"))
			if err != nil {
				t.Fatal(err)
			}
			new(resolve.Configurer).Configure(c, "module", file)
			pkg := types.NewPackageName("shared")
			facade := types.NewClassName(pkg, tc.facade)
			imported := types.NewClassName(pkg, tc.imported)
			recordGenerationPackage(t, l, c, "module", cfg, &java.Package{
				Name: pkg, Files: sorted_set.NewSortedSet([]string{tc.filename, "Consumer.java"}),
				ImportedClasses:  sorted_set.NewSortedSetFn([]types.ClassName{imported}, types.ClassNameLess),
				PerClassMetadata: map[string]java.PerClassMetadata{facade.FullyQualifiedClassName(): {}},
			})
			res := generatePlanForTest(t, l, c, cfg)
			input := res.Imports[0].(types.ResolveInput)
			if !input.ImportedClasses.Contains(imported) {
				t.Error("external facade import was removed")
			}
			classes := sorted_set.NewSortedSetFn(res.Gen[0].PrivateAttr(classesKey).([]types.ClassName), types.ClassNameLess)
			if !classes.Contains(facade) || classes.Contains(imported) {
				t.Errorf("owned classes = %v, want actual facade without invented owner", classes.SortedSlice())
			}
			ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return l.Resolver })
			ix.Finish()
			l.Resolver.populateAttr(c, cfg, res.Gen[0], "deps", input.ImportedPackageNames, input.ImportedClasses, ix, false, label.New("", "module", res.Gen[0].Name()), input.PackageNames)
			if got := res.Gen[0].AttrStrings("deps"); !reflect.DeepEqual(got, []string{"//external:utils"}) {
				t.Errorf("resolved deps = %v, want external facade provider", got)
			}
		})
	}
}

func TestPlannedSourceLibrariesRespectOwningPackageVisibility(t *testing.T) {
	for _, granularity := range []string{"package", "module", "scc"} {
		for _, tc := range []struct {
			name         string
			declarations string
			want         []string
		}{
			{"package default", `package(default_visibility = ["//application:__subpackages__"])`, nil},
			{"explicit rule grant", `package(default_visibility = ["//application:__subpackages__"])
java_library(name = "lib", visibility = ["//visibility:public"])`, []string{"//visibility:public"}},
			{"no package default", "", []string{"//:__subpackages__"}},
		} {
			t.Run(granularity+"/"+tc.name, func(t *testing.T) {
				l, c, cfg := newGenerationPlanTest(t, granularity)
				if err := cfg.SetLibraryNamingConvention("lib"); err != nil {
					t.Fatal(err)
				}
				recordGenerationPackage(t, l, c, "module", cfg, &java.Package{
					Name: types.NewPackageName("example"), Files: sorted_set.NewSortedSet([]string{"Example.java"}),
				})
				file, err := rule.LoadData("module/BUILD.bazel", "module", []byte(tc.declarations))
				if err != nil {
					t.Fatal(err)
				}
				plan, err := l.buildCompilationPlan(c, "module", granularity)
				if err != nil {
					t.Fatal(err)
				}
				names := plannedLibraryNames(cfg, plan)
				result := language.GenerateResult{}
				l.emitPlannedSourceLibraries(language.GenerateArgs{Config: c, Rel: "module", File: file}, cfg, plan, names, plannedDependencies(c, plan, names), nil, "", &result)
				if len(result.Gen) != 1 {
					t.Fatalf("generated %d rules, want one source library", len(result.Gen))
				}
				copyExistingVisibility(file, result.Gen[0])
				if got := result.Gen[0].AttrStrings("visibility"); !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("visibility = %v, want %v", got, tc.want)
				}
			})
		}
	}
}

func TestAggregateSourcesRespectNewGeneratedPackages(t *testing.T) {
	for _, granularity := range []string{"module", "scc"} {
		t.Run(granularity, func(t *testing.T) {
			l, c, cfg := newGenerationPlanTest(t, granularity)
			c.RepoRoot = t.TempDir()
			const directory = "module/generated"
			recordGenerationPackage(t, l, c, directory, cfg.NewChild(), &java.Package{
				Name: types.NewPackageName("example"), Files: sorted_set.NewSortedSet([]string{"Source.java"}),
			})
			l.GenerateRules(language.GenerateArgs{
				Config: c, Rel: directory, Dir: filepath.Join(c.RepoRoot, directory),
				OtherGen: []*rule.Rule{rule.NewRule("custom_jvm_library", "generated")},
			})
			res := generatePlanForTest(t, l, c, cfg)
			if len(res.Gen) != 1 {
				t.Fatalf("generated %d rules, want one source library", len(res.Gen))
			}
			if got := res.Gen[0].AttrStrings("srcs"); !reflect.DeepEqual(got, []string{"//module/generated:Source.java"}) {
				t.Errorf("srcs = %v, want [//module/generated:Source.java]", got)
			}
		})
	}
}

func TestAggregateSourcesRespectSurvivingBuildPackages(t *testing.T) {
	for _, granularity := range []string{"module", "scc"} {
		for _, tc := range []struct {
			name, retained, want string
			emptyRetained        bool
			retainedLoad         string
		}{
			{"retained ancestor", "module/child", "//module/child:nested/Source.java", false, ""},
			{"nearest retained package", "module/child/nested", "//module/child/nested:Source.java", false, ""},
			{"unscheduled empty package", "module/child/nested", "//module/child/nested:Source.java", true, ""},
			{"unknown load file", "module/child/nested", "//module/child/nested:Source.java", false, "load(\"//custom:rules.bzl\", \"custom_library\")\n"},
			{"unknown loaded symbol", "module/child/nested", "//module/child/nested:Source.java", false, "load(\"@rules_java//java:defs.bzl\", \"custom_library\")\n"},
			{"removed packages", "", "child/nested/Source.java", false, ""},
		} {
			t.Run(granularity+"/"+tc.name, func(t *testing.T) {
				l, c, cfg := newGenerationPlanTest(t, granularity)
				c.RepoRoot = t.TempDir()
				jr := l.Resolver
				jr.obsoleteBuildFiles = make(map[string]*rule.File)
				retained := fmt.Sprintf(`package(default_visibility = ["//application:__subpackages__"])
exports_files(["%s"], visibility = ["//module:__pkg__"])
alias(name = "compat", actual = "//module:lib")
`, strings.TrimPrefix("module/child/nested/Source.java", tc.retained+"/"))
				if tc.emptyRetained {
					retained = ""
				}
				if tc.retainedLoad != "" {
					retained = tc.retainedLoad
				}
				var retainedFile *rule.File
				var retainedBefore string
				for _, directory := range []string{"module/child/nested", "module/child"} {
					content := "# obsolete generated package\n"
					if directory == tc.retained {
						content = retained
					}
					filename := filepath.Join(c.RepoRoot, directory, "BUILD.bazel")
					if err := os.MkdirAll(filepath.Dir(filename), 0755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filename, []byte(content), 0644); err != nil {
						t.Fatal(err)
					}
					file, err := rule.LoadData(filename, directory, []byte(content))
					if err != nil {
						t.Fatal(err)
					}
					if directory == tc.retained {
						retainedFile, retainedBefore = file, string(file.Format())
					}
					child := cfg.NewChild()
					child.SetExtensionEnabled(false)
					c.Exts[languageName].(javaconfig.Configs)[directory] = child
					l.GenerateRules(language.GenerateArgs{Config: c, Rel: directory, File: file})
					// Cleanup may retain nonempty packages scheduled by aggregate generation.
					if !tc.emptyRetained || directory != tc.retained {
						jr.obsoleteBuildFiles[filename] = file
					}
				}
				recordGenerationPackage(t, l, c, "module/child/nested", cfg.NewChild(), &java.Package{
					Name: types.NewPackageName("example"), Files: sorted_set.NewSortedSet([]string{"Source.java"}),
				})
				res := generatePlanForTest(t, l, c, cfg)
				if len(res.Gen) != 1 {
					t.Fatalf("generated %d rules, want one source library", len(res.Gen))
				}
				if got := res.Gen[0].AttrStrings("srcs"); !reflect.DeepEqual(got, []string{tc.want}) {
					t.Errorf("srcs = %v, want [%s]", got, tc.want)
				}
				l.AfterResolvingDeps(context.Background())
				if retainedFile != nil && string(retainedFile.Format()) != retainedBefore {
					t.Fatal("retained package declarations changed in memory")
				}
				for _, directory := range []string{"module/child/nested", "module/child"} {
					data, err := os.ReadFile(filepath.Join(c.RepoRoot, directory, "BUILD.bazel"))
					if directory == tc.retained {
						if err != nil || string(data) != retained {
							t.Fatalf("retained package declarations changed: %s, %v", data, err)
						}
					} else if !os.IsNotExist(err) {
						t.Fatalf("obsolete BUILD still exists: %s, %v", directory, err)
					}
				}
			})
		}
	}
}
