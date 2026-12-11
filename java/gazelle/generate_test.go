package gazelle

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/javaconfig"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/java"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/javaparser"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/sorted_set"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/bazelbuild/bazel-gazelle/config"
	"github.com/bazelbuild/bazel-gazelle/label"
	"github.com/bazelbuild/bazel-gazelle/language"
	"github.com/bazelbuild/bazel-gazelle/merger"
	"github.com/bazelbuild/bazel-gazelle/resolve"
	"github.com/bazelbuild/bazel-gazelle/rule"
	"github.com/bazelbuild/bazel-gazelle/walk"
	bzl "github.com/bazelbuild/buildtools/build"
	"github.com/google/go-cmp/cmp"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestPrefetchPreservesGeneratedRulesForSelectedSources(t *testing.T) {
	root := t.TempDir()
	for name, source := range map[string]string{
		"BUILD.bazel":        "# gazelle:exclude excluded\n# gazelle:exclude **/Skip.java\n",
		"src/Keep.java":      "package example; public class Keep {}",
		"src/Skip.java":      "invalid excluded Java",
		"excluded/Skip.java": "invalid excluded Java",
	} {
		file := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0755))
		require.NoError(t, os.WriteFile(file, []byte(source), 0600))
	}
	generate := func(batchSize string) map[string]string {
		c, langs, configurers := testConfig(t, "-repo_root="+root, "-java-batch-size="+batchSize, "-java-parser-cache-size=0")
		lang := langs[1].(*javaLang)
		lang.Configurer.javaSourceRoots = []javaparser.SourceRoot{{Recursive: true}}
		generated := make(map[string]string)
		err := walk.Walk2(c, configurers, []string{c.RepoRoot}, walk.UpdateSubdirsMode, func(args walk.Walk2FuncArgs) walk.Walk2FuncResult {
			if args.Update {
				result := lang.GenerateRules(language.GenerateArgs{
					Config: args.Config, Dir: args.Dir, Rel: args.Rel, File: args.File,
					Subdirs: args.Subdirs, RegularFiles: args.RegularFiles, GenFiles: args.GenFiles,
				})
				if len(result.Gen) > 0 {
					file := rule.EmptyFile(filepath.Join(args.Dir, "BUILD.bazel"), args.Rel)
					for _, r := range result.Gen {
						r.Insert(file)
					}
					generated[args.Rel] = string(file.Format())
				}
			}
			return walk.Walk2FuncResult{}
		})
		require.NoError(t, err)
		lang.DoneGeneratingRules()
		require.False(t, lang.hasHadErrors)
		return generated
	}
	onDemand := generate("0")
	require.Len(t, onDemand, 1)
	require.Contains(t, onDemand["src"], "Keep.java")
	require.Equal(t, onDemand, generate("512"))
}

func TestMatchingJvmExportReplacesGeneratedLibrary(t *testing.T) {
	f, err := rule.LoadData("BUILD.bazel", "example", []byte(`java_export(name = "example")`))
	require.NoError(t, err)

	require.Equal(t, "java_export", generatedLibraryKind(f, "example", "java_library", kindClassifier{}))
	require.Equal(t, "java_library", generatedLibraryKind(f, "other", "java_library", kindClassifier{}))
	require.Equal(t, "kt_jvm_export", generatedLibraryKind(f, "example", "kt_jvm_library", kindClassifier{}))

	kotlin, err := rule.LoadData("BUILD.bazel", "example", []byte(`kt_jvm_export(name = "example")`))
	require.NoError(t, err)
	require.Equal(t, "java_export", generatedLibraryKind(kotlin, "example", "java_library", kindClassifier{}))
	require.Equal(t, "kt_jvm_export", generatedLibraryKind(kotlin, "example", "kt_jvm_library", kindClassifier{}))

	mapped, err := rule.LoadData("BUILD.bazel", "example", []byte(`
custom_java_export(name = "java")
custom_kotlin_export(name = "kotlin")
`))
	require.NoError(t, err)
	kindMap := map[string]config.MappedKind{
		"java_export":   {FromKind: "java_export", KindName: "custom_java_export"},
		"kt_jvm_export": {FromKind: "kt_jvm_export", KindName: "custom_kotlin_export"},
	}
	kinds := kindClassifier{kindMap: kindMap}
	require.Equal(t, "java_export", generatedLibraryKind(mapped, "java", "java_library", kinds))
	require.Equal(t, "kt_jvm_export", generatedLibraryKind(mapped, "kotlin", "kt_jvm_library", kinds))

	aliased, err := rule.LoadData("BUILD.bazel", "example", []byte(`wrapped_export(name = "example")`))
	require.NoError(t, err)
	kinds.aliasMap = map[string]string{"wrapped_export": "custom_java_export"}
	require.Equal(t, "java_export", generatedLibraryKind(aliased, "example", "java_library", kinds))
}

func TestSourceFreeSubtreeExportIsGenerated(t *testing.T) {
	for _, convention := range []string{"{dirname}", "lib_{dirname}"} {
		t.Run(convention, func(t *testing.T) {
			l, c, cfg := configuredAggregateForTest(t, "package")
			require.NoError(t, cfg.SetLibraryNamingConvention(convention))
			name := cfg.MapLibraryName("module")
			f, err := rule.LoadData("module/BUILD.bazel", "module", []byte(`java_export(name = "`+name+`", maven_coordinates = "example:module:1", runtime_deps = ["@manifests//:client"])`))
			require.NoError(t, err)
			res := l.GenerateRules(language.GenerateArgs{Config: c, Dir: filepath.Join(c.RepoRoot, "module"), Rel: "module", File: f})
			require.Len(t, res.Gen, 1, "source-free exports still need dependency resolution")
			require.Equal(t, "java_export", res.Gen[0].Kind())
			require.Equal(t, name, res.Gen[0].Name())
			require.Equal(t, []string{"@manifests//:client"}, res.Gen[0].AttrStrings("runtime_deps"))
			require.Len(t, res.Imports, 1)
		})
	}
}

func TestSourceFreeSubtreeExportPreservesRuntimeExpressions(t *testing.T) {
	l, c, _ := configuredAggregateForTest(t, "package")
	f, err := rule.LoadData("module/BUILD.bazel", "module", []byte(`java_export(name = "module", runtime_deps = select({"//:enabled": ["@manifests//:client"], "//conditions:default": []}))`))
	require.NoError(t, err)
	res := l.GenerateRules(language.GenerateArgs{Config: c, Dir: filepath.Join(c.RepoRoot, "module"), Rel: "module", File: f})
	require.Len(t, res.Gen, 1)
	require.Equal(t, bzl.FormatString(f.Rules[0].Attr("runtime_deps")), bzl.FormatString(res.Gen[0].Attr("runtime_deps")))
}

func TestSourceFreeSubtreeExportPreservesWrapperVisibilityDefault(t *testing.T) {
	l, c, _ := configuredAggregateForTest(t, "package")
	f, err := rule.LoadData("module/BUILD.bazel", "module", []byte(`kt_jvm_export(name = "module")`))
	require.NoError(t, err)
	res := l.GenerateRules(language.GenerateArgs{Config: c, Dir: filepath.Join(c.RepoRoot, "module"), Rel: "module", File: f})
	require.Len(t, res.Gen, 1)
	require.Nil(t, res.Gen[0].Attr("visibility"), "an omitted attribute must retain the wrapper's default")
}

func TestSourceFreeSubtreeExportInheritsTestOnly(t *testing.T) {
	l, c, cfg := configuredAggregateForTest(t, "package")
	cfg.SetTestOnly(true)
	f, err := rule.LoadData("module/BUILD.bazel", "module", []byte(`java_export(name = "module")`))
	require.NoError(t, err)
	res := l.GenerateRules(language.GenerateArgs{Config: c, Dir: filepath.Join(c.RepoRoot, "module"), Rel: "module", File: f})
	require.Len(t, res.Gen, 1)
	require.True(t, ruleIsTestOnly(res.Gen[0]), "aggregate must share its support libraries' source set")
}

func TestModuleCleanupRemovesObsoleteSplitCompiler(t *testing.T) {
	l, c, _ := configuredAggregateForTest(t, "module")
	f, err := rule.LoadData("module/BUILD.bazel", "module", []byte(`
java_export(name = "module")
java_library(name = "module-sources", srcs = ["Deleted.java"])
`))
	require.NoError(t, err)
	res := l.GenerateRules(language.GenerateArgs{Config: c, Dir: filepath.Join(c.RepoRoot, "module"), Rel: "module", File: f})
	require.Len(t, res.Empty, 1)
	require.Equal(t, "module-sources", res.Empty[0].Name())
}

func TestSplitKotlinCompilerModuleNamesTrackArtifactChanges(t *testing.T) {
	for _, granularity := range []string{"package", "module"} {
		for _, kind := range []string{"java_export", "kt_jvm_export"} {
			t.Run(granularity+"/"+kind, func(t *testing.T) {
				l, c, _ := configuredAggregateForTest(t, granularity)
				require.NoError(t, os.WriteFile(filepath.Join(c.RepoRoot, "module/Root.kt"), []byte("package example\nclass Root"), 0644))
				f, err := rule.LoadData("module/BUILD.bazel", "module", []byte(kind+`(name = "module", srcs = ["Root.kt"], maven_coordinates = "example:first:1")`))
				require.NoError(t, err)
				for _, artifact := range []string{"first", "second"} {
					for _, r := range f.Rules {
						if r.Name() == "module" {
							r.SetAttr("maven_coordinates", "example:"+artifact+":1")
						}
					}
					res := l.GenerateRules(language.GenerateArgs{Config: c, Dir: filepath.Join(c.RepoRoot, "module"), Rel: "module", File: f, RegularFiles: []string{"Root.kt"}})
					for _, r := range res.Gen {
						if r.Name() == "module-sources" {
							require.Equal(t, artifact, r.AttrString("module_name"))
							require.True(t, generatedModuleName(r), "inferred compiler inputs must remain managed")
						}
					}
					for _, phase := range []merger.Phase{merger.PreResolve, merger.PostResolve} {
						merger.MergeFile(f, res.Empty, res.Gen, phase, l.Kinds(), nil)
					}
					f, err = rule.LoadData(f.Path, f.Pkg, f.Format())
					require.NoError(t, err)
				}
			})
		}
	}
}

func TestGeneratedCompilerModuleNameAllowsInferredKotlinFriends(t *testing.T) {
	c := config.New()
	pc := javaconfig.New(".")
	require.NoError(t, pc.SetModuleGranularity("scc"))
	c.Exts[languageName] = javaconfig.Configs{"module": pc}
	l := NewLanguage().(*javaLang)
	l.kotlinLibraries["//module:base"] = true
	f, err := rule.LoadData("module/BUILD.bazel", "module", []byte(`
kt_jvm_library(
    name = "module-sources",
    srcs = ["Root.kt"],
    deps = [":base"],
    module_name = "module", # gazelle:generated module_name
)
`))
	require.NoError(t, err)
	r := f.Rules[0]
	retained, err := rule.LoadData(f.Path, f.Pkg, f.Format())
	require.NoError(t, err)
	merger.MergeFile(retained, nil, []*rule.Rule{r}, merger.PreResolve, l.Kinds(), nil)
	l.Resolver.populateAssociatesAttr(c, nil, types.ResolveInput{}, r, false, label.New("", "module", r.Name()))
	excludeKotlinAssociatesFromDeps(c, r, label.New("", "module", r.Name()))
	require.Equal(t, []string{":base"}, r.AttrStrings("associates"))
	require.Nil(t, r.Attr("module_name"), "friends supply the compiler's module identity")
	merger.MergeFile(retained, nil, []*rule.Rule{r}, merger.PostResolve, l.Kinds(), nil)
	require.Equal(t, []string{":base"}, retained.Rules[0].AttrStrings("associates"))
	require.Nil(t, retained.Rules[0].Attr("module_name"), "BUILD emission must remove the fallback when friends supply the identity")
}

func TestKotlinTestSuiteFriendsReplaceGeneratedModuleName(t *testing.T) {
	retained, err := rule.LoadData("tests/BUILD.bazel", "tests", []byte(`
java_test_suite(
    name = "tests",
    srcs = ["ExampleTest.kt"],
    module_name = "tests", # gazelle:generated module_name
)
`))
	require.NoError(t, err)
	resolved := rule.NewRule("java_test_suite", "tests")
	resolved.SetAttr("srcs", []string{"ExampleTest.kt"})
	resolved.SetAttr("associates", []string{"//module:library"})
	merger.MergeFile(retained, nil, []*rule.Rule{resolved}, merger.PostResolve, NewLanguage().Kinds(), nil)
	require.Equal(t, []string{"//module:library"}, retained.Rules[0].AttrStrings("associates"))
	require.Nil(t, retained.Rules[0].Attr("module_name"), "rules_kotlin rejects module_name alongside associates")
}

func TestKotlinTestSuiteRegenerationPreservesExplicitModuleName(t *testing.T) {
	l, c, cfg := configuredAggregateForTest(t, "package")
	rel := "module/src/test/kotlin/example"
	require.NoError(t, os.MkdirAll(filepath.Join(c.RepoRoot, rel), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(c.RepoRoot, rel, "ExampleTest.kt"), []byte("package example\nclass ExampleTest"), 0644))
	c.Exts[languageName].(javaconfig.Configs)[rel] = cfg.NewChild()
	f, err := rule.LoadData(rel+"/BUILD.bazel", rel, []byte(`java_test_suite(name = "example", srcs = ["ExampleTest.kt"], module_name = "custom")`))
	require.NoError(t, err)
	res := l.GenerateRules(language.GenerateArgs{Config: c, Dir: filepath.Join(c.RepoRoot, rel), Rel: rel, File: f, RegularFiles: []string{"ExampleTest.kt"}})
	for _, phase := range []merger.Phase{merger.PreResolve, merger.PostResolve} {
		merger.MergeFile(f, res.Empty, res.Gen, phase, l.Kinds(), nil)
	}
	require.Equal(t, "custom", f.Rules[0].AttrString("module_name"))
}

func TestSccCleanupRetainsRegeneratedLibraries(t *testing.T) {
	f, err := rule.LoadData("BUILD.bazel", "", []byte(`
kt_jvm_library(name = "live", srcs = ["Live.kt"], associates = [":dependency"])
java_library(name = "removed", srcs = ["Removed.java"])
`))
	require.NoError(t, err)
	live := rule.NewRule("kt_jvm_library", "live")
	live.SetAttr("srcs", []string{"Live.kt"})
	res := language.GenerateResult{Gen: []*rule.Rule{live}}

	markStaleSCCLibrariesForDeletion(f, &res, "", kindClassifier{})

	require.Len(t, res.Empty, 1)
	require.Equal(t, "removed", res.Empty[0].Name())
}

func configuredAggregateForTest(t *testing.T, granularity string) (*javaLang, *config.Config, *javaconfig.Config) {
	t.Helper()
	c, langs, _ := testConfig(t, "-java-batch-size=0")
	c.RepoRoot = t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(c.RepoRoot, "module"), 0755))
	l := langs[1].(*javaLang)
	cfg := javaconfig.New(c.RepoRoot)
	require.NoError(t, cfg.SetModuleGranularity(granularity))
	cfg.SetGenerateProto(false)
	cfg.SetGenerateBinary(false)
	c.Exts[languageName].(javaconfig.Configs)["module"] = cfg
	l.Configure(c, "module", nil)
	t.Cleanup(l.parser.ServerManager().Shutdown)
	return l, c, cfg
}

func recordAggregatePackageForTest(t *testing.T, l *javaLang, c *config.Config, directory string, cfg *javaconfig.Config, pkg *java.Package) {
	t.Helper()
	c.Exts[languageName].(javaconfig.Configs)[directory] = cfg
	require.NoError(t, l.recordSourceFacts(c, directory, cfg, pkg))
}

func TestHelperOnlyTestPackageGeneratesTestOnlyLibrary(t *testing.T) {
	for _, tc := range []struct {
		filename string
		source   string
		kind     string
	}{
		{"Helper.java", "package example; import external.Api; public abstract class Helper { public abstract Api value(); }", "java_library"},
		{"Helper.kt", "package example\nclass Helper(val value: external.Api)", "kt_jvm_library"},
	} {
		t.Run(tc.filename, func(t *testing.T) {
			l, c, cfg := configuredAggregateForTest(t, "package")
			const rel = "module/src/test/java/example"
			c.Exts[languageName].(javaconfig.Configs)[rel] = cfg.NewChild()
			dir := filepath.Join(c.RepoRoot, rel)
			require.NoError(t, os.MkdirAll(dir, 0755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, tc.filename), []byte(tc.source), 0600))
			file, err := rule.LoadData(filepath.Join(dir, "BUILD.bazel"), rel, []byte("# gazelle:resolve java external.Api //external:api\n"))
			require.NoError(t, err)
			new(resolve.Configurer).Configure(c, rel, file)
			args := language.GenerateArgs{Config: c, Dir: dir, Rel: rel, File: file, RegularFiles: []string{tc.filename}}
			result := l.GenerateRules(args)
			require.Len(t, result.Gen, 2)
			library := result.Gen[0]
			require.Equal(t, tc.kind, library.Kind())
			require.Equal(t, cfg.MapLibraryName("example"), library.Name())
			require.True(t, ruleIsTestOnly(library))
			require.Equal(t, []string{tc.filename}, library.AttrStrings("srcs"))
			input := result.Imports[0].(types.ResolveInput)
			require.Contains(t, input.ExportedClassNames.SortedSlice(), types.NewClassName(types.NewPackageName("external"), "Api"))
			ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return l.Resolver })
			ix.Finish()
			l.Resolver.populateAttr(c, cfg, library, "exports", input.ExportedPackageNames, input.ExportedClassNames, ix, true, label.New("", rel, library.Name()), input.PackageNames)
			require.Equal(t, []string{"//external:api"}, library.AttrStrings("exports"))
			require.NotContains(t, library.PrivateAttr(classesKey), types.NewClassName(types.NewPackageName("external"), "Api"))
			alias := result.Gen[1]
			require.Equal(t, "alias", alias.Kind())
			require.Equal(t, "example-test-lib", alias.Name())
			require.Equal(t, ":"+library.Name(), alias.AttrString("actual"))
			require.Contains(t, alias.AttrString("deprecation"), ":"+library.Name())
			require.True(t, ruleIsTestOnly(alias))
			require.Equal(t, library.AttrStrings("visibility"), alias.AttrStrings("visibility"))
			// Dependency resolution narrows library visibility after generation.
			library.SetAttr("visibility", []string{"//consumer:__pkg__"})
			for _, generated := range result.Gen {
				generated.Insert(file)
			}
			args.File = file
			first := string(file.Format())
			next := l.GenerateRules(args)
			nextInput := next.Imports[0].(types.ResolveInput)
			l.Resolver.populateAttr(c, cfg, next.Gen[0], "exports", nextInput.ExportedPackageNames, nextInput.ExportedClassNames, ix, true, label.New("", rel, library.Name()), nextInput.PackageNames)
			for _, phase := range []merger.Phase{merger.PreResolve, merger.PostResolve} {
				merger.MergeFile(file, next.Empty, next.Gen, phase, l.Kinds(), nil)
			}
			require.Equal(t, first, string(file.Format()))
		})
	}
}

func TestMatchingTestsRetainSuiteGeneration(t *testing.T) {
	for _, tc := range []struct {
		name     string
		filename string
		source   string
		suffixes string
	}{
		{"Java", "ExampleTest.java", "package example; public class ExampleTest { @org.junit.Test public void test() {} }", "Test.java"},
		{"Kotlin", "ExampleTest.kt", "package example\nclass ExampleTest { @org.junit.Test fun test() {} }", "Test.java,Test.kt"},
		{"inherited", "ExampleTest.java", "package example; public class ExampleTest extends TestBase {}", "Test.java"},
		{"custom suffix", "ExampleIT.java", "package example; public class ExampleIT extends TestBase {}", "IT.java"},
	} {
		for _, mixed := range []bool{false, true} {
			t.Run(tc.name+"/mixed="+fmt.Sprint(mixed), func(t *testing.T) {
				l, c, cfg := configuredAggregateForTest(t, "package")
				require.NoError(t, cfg.SetJavaTestFileSuffixes(tc.suffixes))
				const rel = "module/src/test/java/example"
				c.Exts[languageName].(javaconfig.Configs)[rel] = cfg.NewChild()
				dir := filepath.Join(c.RepoRoot, rel)
				require.NoError(t, os.MkdirAll(dir, 0755))
				require.NoError(t, os.WriteFile(filepath.Join(dir, tc.filename), []byte(tc.source), 0600))
				srcs := []string{tc.filename}
				if mixed {
					require.NoError(t, os.WriteFile(filepath.Join(dir, "TestBase.java"), []byte("package example; public abstract class TestBase { @org.junit.Test public void inheritedTest() {} }"), 0600))
					srcs = append(srcs, "TestBase.java")
				}
				result := l.GenerateRules(language.GenerateArgs{Config: c, Dir: dir, Rel: rel, RegularFiles: srcs})
				require.Len(t, result.Gen, 1)
				require.Equal(t, "java_test_suite", result.Gen[0].Kind())
				require.ElementsMatch(t, srcs, result.Gen[0].AttrStrings("srcs"))
			})
		}
	}
}

func TestHelperOnlySuiteIsReplacedByLibraryAcrossRuns(t *testing.T) {
	for _, tc := range []struct {
		ext, helper, test, libraryKind, suiteKind string
	}{
		{"java", "package example; public class Helper {}", "package example; public class ExampleTest {}", "java_library", "java_test_suite"},
		{"kt", "package example\nclass Helper", "package example\nclass ExampleTest", "kt_jvm_library", "custom_test_suite"},
	} {
		for _, name := range []string{"example", "lib"} {
			t.Run(tc.ext+"/"+name, func(t *testing.T) {
				l, c, cfg := configuredAggregateForTest(t, "package")
				require.NoError(t, cfg.SetLibraryNamingConvention(name))
				require.NoError(t, cfg.SetJavaTestFileSuffixes("Test.java,Test.kt"))
				c.KindMap = map[string]config.MappedKind{"java_test_suite": {FromKind: "java_test_suite", KindName: tc.suiteKind}}
				kinds := l.Kinds()
				kinds[tc.suiteKind] = kinds["java_test_suite"]
				const rel = "module/src/test/java/example"
				c.Exts[languageName].(javaconfig.Configs)[rel] = cfg.NewChild()
				dir := filepath.Join(c.RepoRoot, rel)
				require.NoError(t, os.MkdirAll(dir, 0755))
				helper := "Helper." + tc.ext
				test := "ExampleTest." + tc.ext
				require.NoError(t, os.WriteFile(filepath.Join(dir, helper), []byte(tc.helper), 0600))
				file, err := rule.LoadData(filepath.Join(dir, "BUILD.bazel"), rel, []byte(tc.suiteKind+`(
    name = "example",
    srcs = ["`+helper+`"],
    tags = ["lint-fixture"],  # keep
    deps = [
        "//external:api",
        "//external:resources",  # keep
    ],
)`))
				require.NoError(t, err)
				var first string
				for run := range 2 {
					result := l.GenerateRules(language.GenerateArgs{Config: c, Dir: dir, Rel: rel, File: file, RegularFiles: []string{helper}})
					for _, phase := range []merger.Phase{merger.PreResolve, merger.PostResolve} {
						merger.MergeFile(file, result.Empty, result.Gen, phase, kinds, nil)
					}
					file, err = rule.LoadData(file.Path, file.Pkg, file.Format())
					require.NoError(t, err)
					require.Len(t, file.Rules, 2)
					require.Equal(t, tc.libraryKind, file.Rules[0].Kind())
					require.Equal(t, name, file.Rules[0].Name())
					require.Equal(t, []string{helper}, file.Rules[0].AttrStrings("srcs"))
					require.Equal(t, []string{"//external:resources"}, file.Rules[0].AttrStrings("deps"))
					require.Equal(t, []string{"lint-fixture"}, file.Rules[0].AttrStrings("tags"))
					require.True(t, rule.ShouldKeep(&bzl.AssignExpr{Comments: *file.Rules[0].AttrComments("tags")}), "%s", file.Format())
					require.Equal(t, "alias", file.Rules[1].Kind())
					require.Equal(t, "example-test-lib", file.Rules[1].Name())
					require.Equal(t, ":"+name, file.Rules[1].AttrString("actual"))
					require.NotEmpty(t, file.Rules[1].AttrString("deprecation"))
					if run == 0 {
						first = string(file.Format())
					} else {
						require.Equal(t, first, string(file.Format()))
					}
				}
				require.NoError(t, os.WriteFile(filepath.Join(dir, test), []byte(tc.test), 0600))
				for run := range 2 {
					result := l.GenerateRules(language.GenerateArgs{Config: c, Dir: dir, Rel: rel, File: file, RegularFiles: []string{helper, test}})
					for _, generated := range result.Gen {
						mapped, err := classifierFor(c).mappedName(generated.Kind())
						require.NoError(t, err)
						generated.SetKind(mapped)
					}
					for _, phase := range []merger.Phase{merger.PreResolve, merger.PostResolve} {
						merger.MergeFile(file, result.Empty, result.Gen, phase, kinds, nil)
					}
					file, err = rule.LoadData(file.Path, file.Pkg, file.Format())
					require.NoError(t, err)
					require.Len(t, file.Rules, 1)
					require.Equal(t, tc.suiteKind, file.Rules[0].Kind())
					require.ElementsMatch(t, []string{helper, test}, file.Rules[0].AttrStrings("srcs"))
					require.Equal(t, []string{"//external:resources"}, file.Rules[0].AttrStrings("deps"))
					require.Equal(t, []string{"lint-fixture"}, file.Rules[0].AttrStrings("tags"))
					if run == 0 {
						first = string(file.Format())
					} else {
						require.Equal(t, first, string(file.Format()))
					}
				}
			})
		}
	}
}

func TestHelperCompatibilityAliasIsRemovedDuringAggregation(t *testing.T) {
	l, c, cfg := configuredAggregateForTest(t, "module")
	const rel = "module/src/test/java/example"
	c.Exts[languageName].(javaconfig.Configs)[rel] = cfg.NewChild()
	dir := filepath.Join(c.RepoRoot, rel)
	require.NoError(t, os.MkdirAll(dir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Helper.java"), []byte("package example; public class Helper {}"), 0600))
	file, err := rule.LoadData(filepath.Join(dir, "BUILD.bazel"), rel, []byte(`
java_library(name = "example", testonly = True, srcs = ["Helper.java"])
alias(
    name = "example-test-lib",
    testonly = True,
    actual = ":example",
    deprecation = "This test helper alias is deprecated; use :example instead.",
)
`))
	require.NoError(t, err)
	result := l.GenerateRules(language.GenerateArgs{Config: c, Dir: dir, Rel: rel, File: file, RegularFiles: []string{"Helper.java"}})
	for _, phase := range []merger.Phase{merger.PreResolve, merger.PostResolve} {
		merger.MergeFile(file, result.Empty, result.Gen, phase, l.Kinds(), nil)
	}
	require.Empty(t, file.Rules)
}

func TestHelperOnlyAggregateKeepsProductionAndResourcesSeparate(t *testing.T) {
	for _, granularity := range []string{"module", "scc"} {
		for _, production := range []bool{false, true} {
			t.Run(granularity+"/production="+fmt.Sprint(production), func(t *testing.T) {
				l, c, cfg := configuredAggregateForTest(t, granularity)
				cfg.SetSourcesetRoot("module/src/test")
				resourceDir := filepath.Join(c.RepoRoot, "module/src/test/resources")
				require.NoError(t, os.MkdirAll(resourceDir, 0755))
				require.NoError(t, os.WriteFile(filepath.Join(resourceDir, "fixture.txt"), []byte("fixture"), 0600))
				recordAggregatePackageForTest(t, l, c, "module/test", cfg.NewChild(), &java.Package{
					Name: types.NewPackageName("example"), TestPackage: true, Files: sorted_set.NewSortedSet([]string{"Helper.java"}),
				})
				if production {
					recordAggregatePackageForTest(t, l, c, "module/main", cfg.NewChild(), &java.Package{
						Name: types.NewPackageName("production"), Files: sorted_set.NewSortedSet([]string{"Main.java"}),
					})
				}
				result := l.GenerateRules(language.GenerateArgs{Config: c, Dir: filepath.Join(c.RepoRoot, "module"), Rel: "module"})
				names := make(map[string]bool)
				var helper *rule.Rule
				for _, r := range result.Gen {
					require.False(t, names[r.Name()], "duplicate target %s", r.Name())
					names[r.Name()] = true
					if r.Kind() == "alias" {
						require.Equal(t, ":"+cfg.MapLibraryName("module"), r.AttrString("actual"))
						require.NotEqual(t, ":"+r.Name(), r.AttrString("actual"))
						continue
					}
					require.Equal(t, "java_library", r.Kind())
					if ruleIsTestOnly(r) {
						helper = r
					}
				}
				require.NotNil(t, helper)
				require.Equal(t, []string{"test/Helper.java"}, helper.AttrStrings("srcs"))
				require.Equal(t, []string{"//module/src/test/resources"}, helper.AttrStrings("resources"))
			})
		}
	}
}

func TestKotlinHelperLibraryDoesNotClaimItsFilenameAsAClass(t *testing.T) {
	l, c, cfg := configuredAggregateForTest(t, "module")
	pkg := types.NewPackageName("com.example.scenarios")
	declared := types.NewClassName(pkg, "ScenarioUtilities")
	recordAggregatePackageForTest(t, l, c, "module/test", cfg.NewChild(), &java.Package{
		Name: pkg, TestPackage: true,
		Files:           sorted_set.NewSortedSet([]string{"ScenarioFixtureGenerator.kt"}),
		DeclaredClasses: sorted_set.NewSortedSetFn([]types.ClassName{declared}, types.ClassNameLess),
	})
	res := l.GenerateRules(language.GenerateArgs{Config: c, Dir: filepath.Join(c.RepoRoot, "module"), Rel: "module"})
	var helperClasses []types.ClassName
	for _, r := range res.Gen {
		if r.Name() == cfg.MapLibraryName("module") {
			helperClasses, _ = r.PrivateAttr(classesKey).([]types.ClassName)
		}
	}
	classes := sorted_set.NewSortedSetFn(helperClasses, types.ClassNameLess)
	require.Contains(t, classes.SortedSlice(), declared)
	require.NotContains(t, classes.SortedSlice(), types.NewClassName(pkg, "ScenarioFixtureGenerator"))
}

func TestKotlinHelperLibraryIndexesParsedDeclarationsAndFacades(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source string
		want   []string
		main   string
	}{
		{
			name:   "top-level main and additional declarations",
			source: "package com.example.scenarios\nfun main() {}\nobject ScenarioUtilities\nclass CompressionUtils",
			want:   []string{"CompressionUtils", "ScenarioFixtureGeneratorKt", "ScenarioUtilities", "main"},
			main:   "ScenarioFixtureGeneratorKt",
		},
		{
			name:   "named facade with main",
			source: "@file:JvmName(\"FixtureTools\")\npackage com.example.scenarios\nfun main() {}\nobject ScenarioUtilities",
			want:   []string{"FixtureTools", "ScenarioUtilities", "main"},
			main:   "FixtureTools",
		},
		{
			name:   "class matching the filename",
			source: "package com.example.scenarios\nclass ScenarioFixtureGenerator\nclass AdditionalHelper",
			want:   []string{"AdditionalHelper", "ScenarioFixtureGenerator"},
		},
		{
			name:   "type aliases",
			source: "package com.example.scenarios\ntypealias ScenarioFixtureGenerator = String\ntypealias AdditionalHelper = String",
			want:   []string{"AdditionalHelper", "ScenarioFixtureGenerator", "ScenarioFixtureGeneratorKt"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, c, cfg := configuredAggregateForTest(t, "module")
			directory := "module/test"
			require.NoError(t, os.MkdirAll(filepath.Join(c.RepoRoot, directory), 0755))
			require.NoError(t, os.WriteFile(filepath.Join(c.RepoRoot, directory, "ScenarioFixtureGenerator.kt"), []byte(tc.source), 0644))
			pkg, err := l.parser.ParsePackage(context.Background(), &javaparser.ParsePackageRequest{
				Rel: directory, Files: []string{"ScenarioFixtureGenerator.kt"},
			})
			require.NoError(t, err)
			if tc.main != "" {
				require.Equal(t, []types.ClassName{types.NewClassName(pkg.Name, tc.main)}, pkg.Mains.SortedSlice())
			}
			recordAggregatePackageForTest(t, l, c, directory, cfg.NewChild(), pkg)
			res := l.GenerateRules(language.GenerateArgs{Config: c, Dir: filepath.Join(c.RepoRoot, "module"), Rel: "module"})

			var got []string
			for _, r := range res.Gen {
				if r.Name() == cfg.MapLibraryName("module") {
					classes, _ := r.PrivateAttr(classesKey).([]types.ClassName)
					for _, class := range classes {
						got = append(got, class.BareOuterClassName())
					}
				}
			}
			require.Equal(t, tc.want, got)
		})
	}
}

func TestKotlinSuiteHelperExcludesTestFileDeclarationsAndFacades(t *testing.T) {
	for _, annotation := range []string{"", "@file:JvmName(\"TestFacade\")\n"} {
		t.Run(annotation, func(t *testing.T) {
			l, c, cfg := configuredAggregateForTest(t, "module")
			require.NoError(t, cfg.SetJavaTestFileSuffixes("Test.java,Test.kt"))
			directory := "module/test"
			require.NoError(t, os.MkdirAll(filepath.Join(c.RepoRoot, directory), 0755))
			require.NoError(t, os.WriteFile(filepath.Join(c.RepoRoot, directory, "Helper.kt"), []byte("package com.example\nobject Helper"), 0644))
			require.NoError(t, os.WriteFile(filepath.Join(c.RepoRoot, directory, "ExampleTest.kt"), []byte(annotation+"package com.example\nclass ExampleTest\nfun testOnly() {}\nclass TestOnlyHelper"), 0644))
			pkg, err := l.parser.ParsePackage(context.Background(), &javaparser.ParsePackageRequest{
				Rel: directory, Files: []string{"Helper.kt", "ExampleTest.kt"},
			})
			require.NoError(t, err)
			recordAggregatePackageForTest(t, l, c, directory, cfg.NewChild(), pkg)
			res := l.GenerateRules(language.GenerateArgs{Config: c, Dir: filepath.Join(c.RepoRoot, "module"), Rel: "module"})
			var suiteRule *rule.Rule
			for _, r := range res.Gen {
				if r.Name() == cfg.MapTestSuiteName("module", true) {
					suiteRule = r
				}
			}
			require.NotNil(t, suiteRule)
			require.Equal(t, []types.ClassName{types.NewClassName(pkg.Name, "Helper")}, suiteRule.PrivateAttr(testSuiteHelperClassesKey))
		})
	}
}

func TestJavaHelperLibraryRetainsDeclaredClassOwnership(t *testing.T) {
	l, c, cfg := configuredAggregateForTest(t, "module")
	pkg := types.NewPackageName("com.example")
	recordAggregatePackageForTest(t, l, c, "module/test", cfg.NewChild(), &java.Package{
		Name: pkg, TestPackage: true,
		Files:           sorted_set.NewSortedSet([]string{"Helper.java"}),
		DeclaredClasses: sorted_set.NewSortedSetFn([]types.ClassName{types.NewClassName(pkg, "Helper")}, types.ClassNameLess),
	})
	res := l.GenerateRules(language.GenerateArgs{Config: c, Dir: filepath.Join(c.RepoRoot, "module"), Rel: "module"})
	var helperClasses []types.ClassName
	for _, r := range res.Gen {
		if r.Name() == cfg.MapLibraryName("module") {
			helperClasses, _ = r.PrivateAttr(classesKey).([]types.ClassName)
		}
	}
	require.Equal(t, []types.ClassName{types.NewClassName(pkg, "Helper")}, helperClasses)
}

func TestAggregateTestDependenciesDoNotLeakIntoProduction(t *testing.T) {
	for _, granularity := range []string{"module", "scc"} {
		t.Run(granularity, func(t *testing.T) {
			l, c, cfg := configuredAggregateForTest(t, granularity)
			main := types.NewClassName(types.NewPackageName("app"), "Main")
			provider := types.NewClassName(types.NewPackageName("provider"), "Provider")
			for dir, pkg := range map[string]*java.Package{
				"module/module":   {Name: main.PackageName(), Files: sorted_set.NewSortedSet([]string{"Main.java"}), DeclaredClasses: sorted_set.NewSortedSetFn([]types.ClassName{main}, types.ClassNameLess)},
				"module/provider": {Name: provider.PackageName(), Files: sorted_set.NewSortedSet([]string{"Provider.java"}), DeclaredClasses: sorted_set.NewSortedSetFn([]types.ClassName{provider}, types.ClassNameLess), ImportedClasses: sorted_set.NewSortedSetFn([]types.ClassName{main}, types.ClassNameLess)},
				"module/test":     {Name: types.NewPackageName("tests"), TestPackage: true, Files: sorted_set.NewSortedSet([]string{"ConsumerTest.java", "Helper.java"}), ImportedClasses: sorted_set.NewSortedSetFn([]types.ClassName{provider}, types.ClassNameLess)},
			} {
				child := cfg.NewChild()
				c.Exts[languageName].(javaconfig.Configs)[dir] = child
				require.NoError(t, l.recordSourceFacts(c, dir, child, pkg))
			}
			res := l.GenerateRules(language.GenerateArgs{Config: c, Dir: filepath.Join(c.RepoRoot, "module"), Rel: "module"})
			found := false
			for _, r := range res.Gen {
				if r.Name() == "module" && !ruleIsTestOnly(r) {
					found = true
					require.Empty(t, r.AttrStrings("deps"), "production acquired test dependencies")
				}
			}
			require.True(t, found, "production rule was not generated")
		})
	}
}

func TestModuleGenerationRemovesObsoleteSupportLibrary(t *testing.T) {
	for _, change := range []string{"deleted", "production", "all deleted"} {
		t.Run(change, func(t *testing.T) {
			l, c, cfg := configuredAggregateForTest(t, "module")
			main := &java.Package{Name: types.NewPackageName("app"), Files: sorted_set.NewSortedSet([]string{"Main.java"})}
			support := &java.Package{Name: types.NewPackageName("support"), Files: sorted_set.NewSortedSet([]string{"Support.java"})}
			c.Exts[languageName].(javaconfig.Configs)["module/main"] = cfg.NewChild()
			supportCfg := cfg.NewChild()
			supportCfg.SetTestOnly(true)
			c.Exts[languageName].(javaconfig.Configs)["module/support"] = supportCfg
			require.NoError(t, l.recordSourceFacts(c, "module/main", cfg, main))
			require.NoError(t, l.recordSourceFacts(c, "module/support", supportCfg, support))
			args := language.GenerateArgs{Config: c, Dir: filepath.Join(c.RepoRoot, "module"), Rel: "module"}
			first := l.GenerateRules(args)
			file := rule.EmptyFile("module/BUILD.bazel", "module")
			for _, r := range first.Gen {
				r.Insert(file)
			}
			manual := rule.NewRule("java_library", "manual-support")
			manual.SetAttr("srcs", []string{"Manual.java"})
			manual.SetAttr("testonly", true)
			manual.Insert(file)
			file.Sync()
			delete(l.sourceFacts, "module/support")
			if change == "production" {
				supportCfg.SetTestOnly(false)
				require.NoError(t, l.recordSourceFacts(c, "module/support", supportCfg, support))
			} else if change == "all deleted" {
				delete(l.sourceFacts, "module/main")
			}
			args.File = file
			second := l.GenerateRules(args)
			for _, phase := range []merger.Phase{merger.PreResolve, merger.PostResolve} {
				merger.MergeFile(file, second.Empty, second.Gen, phase, l.Kinds(), nil)
			}
			file.Sync()
			for _, r := range file.Rules {
				require.NotEqual(t, "module-test-support", r.Name(), "obsolete support rule survived generation")
			}
			require.Contains(t, string(file.Format()), "manual-support")
		})
	}
}

func TestAggregateCleanupRetainsRegeneratedTestHelpers(t *testing.T) {
	for _, granularity := range []string{"module", "scc"} {
		t.Run(granularity, func(t *testing.T) {
			l, c, cfg := configuredAggregateForTest(t, granularity)
			require.NoError(t, cfg.SetTestMode("file"))
			child := cfg.NewChild()
			c.Exts[languageName].(javaconfig.Configs)["module/test"] = child
			require.NoError(t, l.recordSourceFacts(c, "module/test", child, &java.Package{
				Name: types.NewPackageName("tests"), TestPackage: true, Files: sorted_set.NewSortedSet([]string{"Helper.java"}),
			}))
			file, err := rule.LoadData("module/BUILD.bazel", "module", []byte(`
java_library(name = "module", srcs = ["Deleted.java"], testonly = True)
`))
			require.NoError(t, err)
			res := l.GenerateRules(language.GenerateArgs{Config: c, Dir: filepath.Join(c.RepoRoot, "module"), Rel: "module", File: file})
			require.Len(t, res.Gen, 1)
			require.Equal(t, "module", res.Gen[0].Name())
			require.Empty(t, res.Empty, "cleanup would erase the regenerated helper's dependencies after resolution")
		})
	}
}

func TestSccCleanupDeletesAliasedLibraries(t *testing.T) {
	for _, tc := range []struct {
		name     string
		kind     string
		aliasMap map[string]string
		kindMap  map[string]config.MappedKind
	}{
		{
			name: "one-hop alias",
			kind: "wrapped_library",
			aliasMap: map[string]string{
				"wrapped_library": "java_library",
			},
		},
		{
			name: "two-hop alias",
			kind: "wrapped_two",
			aliasMap: map[string]string{
				"wrapped_two": "wrapped_one",
				"wrapped_one": "java_library",
			},
		},
		{
			name: "three-hop alias",
			kind: "wrapped_three",
			aliasMap: map[string]string{
				"wrapped_three": "wrapped_two",
				"wrapped_two":   "wrapped_one",
				"wrapped_one":   "java_library",
			},
		},
		{
			name: "chained alias to mapped kind",
			kind: "wrapped_two",
			aliasMap: map[string]string{
				"wrapped_two": "wrapped_one",
				"wrapped_one": "custom_java_library",
			},
			kindMap: map[string]config.MappedKind{
				"java_library": {FromKind: "java_library", KindName: "custom_java_library"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file, err := rule.LoadData("BUILD.bazel", "", []byte(tc.kind+`(name = "removed", srcs = ["Removed.java"])`))
			require.NoError(t, err)

			kinds := kindClassifier{
				aliasMap: tc.aliasMap,
				kindMap:  tc.kindMap,
			}

			res := language.GenerateResult{}
			markStaleSCCLibrariesForDeletion(file, &res, "", kinds)

			lang := NewLanguage().(*javaLang)
			mergeKinds := lang.Kinds()
			for base, mapped := range tc.kindMap {
				mergeKinds[mapped.KindName] = mergeKinds[base]
			}
			for _, phase := range []merger.Phase{merger.PreResolve, merger.PostResolve} {
				merger.MergeFile(file, res.Empty, res.Gen, phase, mergeKinds, tc.aliasMap)
			}
			file.Sync()

			require.Empty(t, file.Rules)
		})
	}
}

func TestSccCleanupPreservesKeptAliasedLibraries(t *testing.T) {
	file, err := rule.LoadData("BUILD.bazel", "", []byte(`
# keep
wrapped_library(name = "kept", srcs = ["Kept.java"])
`))
	require.NoError(t, err)
	require.True(t, file.Rules[0].ShouldKeep())

	kinds := kindClassifier{aliasMap: map[string]string{"wrapped_library": "java_library"}}
	res := language.GenerateResult{}
	markStaleSCCLibrariesForDeletion(file, &res, "", kinds)

	lang := NewLanguage().(*javaLang)
	for _, phase := range []merger.Phase{merger.PreResolve, merger.PostResolve} {
		merger.MergeFile(file, res.Empty, res.Gen, phase, lang.Kinds(), kinds.aliasMap)
	}
	file.Sync()

	require.Len(t, file.Rules, 1)
	require.Equal(t, "wrapped_library", file.Rules[0].Kind())
	require.Equal(t, []string{"Kept.java"}, file.Rules[0].AttrStrings("srcs"))
}

func TestSccCleanupPreservesAliasesWithKeptValues(t *testing.T) {
	for _, alias := range []struct {
		name     string
		aliasMap map[string]string
		kindMap  map[string]config.MappedKind
	}{
		{
			name:     "java alias",
			aliasMap: map[string]string{"wrapped_library": "java_library"},
		},
		{
			name: "chained mapped java alias",
			aliasMap: map[string]string{
				"wrapped_library": "inner_library",
				"inner_library":   "custom_java_library",
			},
			kindMap: map[string]config.MappedKind{
				"java_library": {FromKind: "java_library", KindName: "custom_java_library"},
			},
		},
		{
			name: "chained kotlin alias",
			aliasMap: map[string]string{
				"wrapped_library": "inner_library",
				"inner_library":   "kt_jvm_library",
			},
		},
	} {
		t.Run(alias.name, func(t *testing.T) {
			for _, tc := range []struct {
				name  string
				attrs string
				srcs  []string
				deps  []string
			}{
				{
					name: "kept srcs attribute",
					attrs: `srcs = ["Kept.java", "Removed.java"],  # keep
    deps = [":removed"],`,
					srcs: []string{"Kept.java", "Removed.java"},
				},
				{
					name: "kept srcs entry",
					attrs: `srcs = [
        "Kept.java",  # keep
        "Removed.java",
    ],
    deps = [":removed"],`,
					srcs: []string{"Kept.java"},
				},
				{
					name: "kept deps attribute",
					attrs: `srcs = ["Removed.java"],
    deps = [":kept", ":removed"],  # keep`,
					deps: []string{":kept", ":removed"},
				},
				{
					name: "kept deps entry",
					attrs: `srcs = ["Removed.java"],
    deps = [
        ":kept",  # keep
        ":removed",
    ],`,
					deps: []string{":kept"},
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					file, err := rule.LoadData("BUILD.bazel", "", []byte("wrapped_library(\n    name = \"kept\",\n    "+tc.attrs+"\n)"))
					require.NoError(t, err)
					require.False(t, file.Rules[0].ShouldKeep())
					kinds := kindClassifier{aliasMap: alias.aliasMap, kindMap: alias.kindMap}
					res := language.GenerateResult{}
					markStaleSCCLibrariesForDeletion(file, &res, "", kinds)

					mergeKinds := NewLanguage().(*javaLang).Kinds()
					for base, mapped := range alias.kindMap {
						mergeKinds[mapped.KindName] = mergeKinds[base]
					}
					for _, phase := range []merger.Phase{merger.PreResolve, merger.PostResolve} {
						merger.MergeFile(file, res.Empty, res.Gen, phase, mergeKinds, kinds.aliasMap)
					}
					file.Sync()

					require.Len(t, file.Rules, 1)
					require.Equal(t, "wrapped_library", file.Rules[0].Kind())
					require.Equal(t, tc.srcs, file.Rules[0].AttrStrings("srcs"))
					require.Equal(t, tc.deps, file.Rules[0].AttrStrings("deps"))
				})
			}
		})
	}
}

func TestSingleJavaTestFile(t *testing.T) {
	f := javaFile{
		pathRelativeToBazelWorkspaceRoot: "FooTest.java",
		pkg:                              types.NewPackageName("com.example"),
	}
	type testCase struct {
		includePackageInName bool
		importedPackages     []string
		wrapper              string
		wantRuleKind         string
		wantImports          []string
		wantDeps             []string
		wantRuntimeDeps      []string
		wantArgs             []bzl.Expr
	}

	for name, tc := range map[string]testCase{
		"no imported packages no helpers no package": {
			includePackageInName: false,
			importedPackages:     nil,
			wantRuleKind:         "java_test",
			wantImports:          []string{"com.example"},
			wantDeps:             nil,
		},
		"some imported packages no helpers no package": {
			includePackageInName: false,
			importedPackages:     []string{"io.netty"},
			wantRuleKind:         "java_test",
			wantImports:          []string{"io.netty", "com.example"},
			wantDeps:             nil,
		},
		"no imported packages some helpers no package": {
			includePackageInName: false,
			importedPackages:     nil,
			wantRuleKind:         "java_test",
			wantImports:          []string{"com.example"},
			wantDeps:             []string{":helper"},
		},
		"some imported packages some helpers no package": {
			includePackageInName: false,
			importedPackages:     []string{"io.netty"},
			wantRuleKind:         "java_test",
			wantImports:          []string{"io.netty", "com.example"},
		},
		"no imported packages no helpers yes package": {
			includePackageInName: true,
			importedPackages:     nil,
			wantRuleKind:         "java_test",
			wantImports:          []string{"com.example"},
			wantDeps:             nil,
		},
		"some imported packages no helpers yes package": {
			includePackageInName: true,
			importedPackages:     []string{"io.netty"},
			wantRuleKind:         "java_test",
			wantImports:          []string{"io.netty", "com.example"},
			wantDeps:             nil,
		},
		"no imported packages some helpers yes package": {
			includePackageInName: true,
			importedPackages:     nil,
			wantRuleKind:         "java_test",
			wantImports:          []string{"com.example"},
			wantDeps:             []string{":helper"},
		},
		"some imported packages some helpers yes package": {
			includePackageInName: true,
			importedPackages:     []string{"io.netty"},
			wantRuleKind:         "java_test",
			wantImports:          []string{"io.netty", "com.example"},
		},
		"explicit junit4": {
			includePackageInName: false,
			importedPackages:     []string{"org.junit"},
			wantRuleKind:         "java_test",
			wantImports:          []string{"com.example", "org.junit"},
		},
		"wrapper junit4": {
			includePackageInName: false,
			importedPackages:     []string{"org.junit"},
			wrapper:              "some_wrapper",
			wantRuleKind:         "some_wrapper",
			wantImports:          []string{"com.example", "org.junit"},
			wantArgs:             []bzl.Expr{&bzl.Ident{Name: "java_test"}},
		},
		"explicit junit5": {
			includePackageInName: false,
			importedPackages:     []string{"org.junit.jupiter.api"},
			wantRuleKind:         "java_junit5_test",
			wantImports:          []string{"com.example", "org.junit.jupiter.api"},
			wantRuntimeDeps: []string{
				"@maven//:org_junit_jupiter_junit_jupiter_engine",
				"@maven//:org_junit_platform_junit_platform_launcher",
				"@maven//:org_junit_platform_junit_platform_reporting",
			},
		},
		"parameterized junit5": {
			includePackageInName: false,
			importedPackages:     []string{"org.junit.jupiter.params"},
			wantRuleKind:         "java_junit5_test",
			wantImports:          []string{"com.example", "org.junit.jupiter.params"},
			wantRuntimeDeps: []string{
				"@maven//:org_junit_jupiter_junit_jupiter_engine",
				"@maven//:org_junit_platform_junit_platform_launcher",
				"@maven//:org_junit_platform_junit_platform_reporting",
			},
		},
		"junitpioneer junit5": {
			includePackageInName: false,
			importedPackages:     []string{"org.junitpioneer.jupiter.cartesian"},
			wantRuleKind:         "java_junit5_test",
			wantImports:          []string{"com.example", "org.junitpioneer.jupiter.cartesian"},
			wantRuntimeDeps: []string{
				"@maven//:org_junit_jupiter_junit_jupiter_engine",
				"@maven//:org_junit_platform_junit_platform_launcher",
				"@maven//:org_junit_platform_junit_platform_reporting",
			},
		},
		"wrapper junit5": {
			includePackageInName: false,
			importedPackages:     []string{"org.junit.jupiter.api"},
			wrapper:              "some_wrapper",
			wantRuleKind:         "some_wrapper",
			wantImports:          []string{"com.example", "org.junit.jupiter.api"},
			wantRuntimeDeps: []string{
				"@maven//:org_junit_jupiter_junit_jupiter_engine",
				"@maven//:org_junit_platform_junit_platform_launcher",
				"@maven//:org_junit_platform_junit_platform_reporting",
			},
			wantArgs: []bzl.Expr{&bzl.Ident{Name: "java_junit5_test"}},
		},
		"explicit both junit4 and junit5": {
			includePackageInName: false,
			importedPackages:     []string{"org.junit", "org.junit.jupiter.api"},
			wantRuleKind:         "java_junit5_test",
			wantImports:          []string{"com.example", "org.junit", "org.junit.jupiter.api"},
			wantRuntimeDeps: []string{
				"@maven//:org_junit_jupiter_junit_jupiter_engine",
				"@maven//:org_junit_platform_junit_platform_launcher",
				"@maven//:org_junit_platform_junit_platform_reporting",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var res language.GenerateResult

			l := newTestJavaLang(t)
			l.generateJavaTest(nil, "", "maven", f, tc.includePackageInName, stringsToPackageNames(tc.importedPackages), nil, nil, nil, tc.wrapper, nil, &res)

			require.Len(t, res.Gen, 1, "want 1 generated rule")

			rule := res.Gen[0]
			require.Equal(t, tc.wantRuleKind, rule.Kind())
			if tc.includePackageInName {
				require.Equal(t, "com_example_FooTest", rule.AttrString("name"))
			} else {
				require.Equal(t, "FooTest", rule.AttrString("name"))
			}
			require.Equal(t, []string{"FooTest.java"}, rule.AttrStrings("srcs"))
			require.Equal(t, "com.example.FooTest", rule.AttrString("test_class"))

			wantAttrs := []string{"name", "srcs", "test_class"}
			if len(tc.wantRuntimeDeps) > 0 {
				wantAttrs = append(wantAttrs, "runtime_deps")
			}
			require.ElementsMatch(t, wantAttrs, rule.AttrKeys())
			require.ElementsMatch(t, tc.wantArgs, rule.Args())

			require.Len(t, res.Imports, 1, "want 1 generated importedPackages")
			wantImports := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
			for _, wi := range tc.wantImports {
				wantImports.Add(types.NewPackageName(wi))
			}
			require.ElementsMatch(t, wantImports.SortedSlice(), res.Imports[0].(types.ResolveInput).ImportedPackageNames.SortedSlice())

			if len(tc.wantRuntimeDeps) > 0 {
				require.ElementsMatch(t, tc.wantRuntimeDeps, rule.AttrStrings("runtime_deps"))
			}
		})
	}
}

func TestNestedMainInTestHelperProducesDeletionStub(t *testing.T) {
	pkg := types.NewPackageName("com.example")
	mainClass := types.NewClassName(pkg, "ExampleTestRunner.ExampleTestApp")
	allMains := sorted_set.NewSortedSetFn([]types.ClassName{mainClass}, types.ClassNameLess)
	testSources := sorted_set.NewSortedSetFn([]javaFile{{
		pathRelativeToBazelWorkspaceRoot: "src/test/java/com/example/ExampleTestRunner.java",
		pkg:                              pkg,
	}}, javaFileLess)
	result := language.GenerateResult{}

	(&javaLang{}).processJavaBinary(&rule.File{}, "src/test/java/com/example", allMains, testSources, nil, &result, javaconfig.New("."))

	require.Empty(t, result.Gen)
	require.Len(t, result.Empty, 1)
	require.Equal(t, "java_binary", result.Empty[0].Kind())
	require.Equal(t, "ExampleTestRunner.ExampleTestApp", result.Empty[0].Name())
}

func TestTopLevelKotlinMainInTestHelperProducesDeletionStub(t *testing.T) {
	pkg := types.NewPackageName("com.example")
	mainClass := types.NewClassName(pkg, "GenerateExampleFixturesKt")
	allMains := sorted_set.NewSortedSetFn([]types.ClassName{mainClass}, types.ClassNameLess)
	testSources := sorted_set.NewSortedSetFn([]javaFile{{
		pathRelativeToBazelWorkspaceRoot: "src/test/kotlin/com/example/GenerateExampleFixtures.kt",
		pkg:                              pkg,
	}}, javaFileLess)
	result := language.GenerateResult{}

	(&javaLang{}).processJavaBinary(&rule.File{}, "src/test/kotlin/com/example", allMains, testSources, nil, &result, javaconfig.New("."))

	require.Empty(t, result.Gen)
	require.Len(t, result.Empty, 1)
	require.Equal(t, "GenerateExampleFixturesKt", result.Empty[0].Name())
}

func TestNestedMainInTestSourceUsesProductionClassNameShape(t *testing.T) {
	pkg := types.NewPackageName("com.example")
	// The parser returns a package-relative "Outer.Inner" string which the Go
	// adapter passes to NewClassName, rather than ParseClassName.
	mainClass := types.NewClassName(pkg, "FooTest.App")
	allMains := sorted_set.NewSortedSetFn([]types.ClassName{mainClass}, types.ClassNameLess)
	testFiles := sorted_set.NewSortedSetFn([]javaFile{{
		pathRelativeToBazelWorkspaceRoot: "src/test/java/com/example/FooTest.java",
		pkg:                              pkg,
	}}, javaFileLess)
	result := language.GenerateResult{}

	(&javaLang{}).processJavaBinary(&rule.File{}, "src/test/java/com/example", allMains, testFiles, nil, &result, javaconfig.New("."))

	require.Empty(t, result.Gen)
	require.Len(t, result.Empty, 1)
	require.Equal(t, "FooTest.App", result.Empty[0].Name())
}

func TestSuiteOwnedMainCleanupRunsWhenBinaryGenerationDisabled(t *testing.T) {
	pkg := types.NewPackageName("com.example")
	mainClass := types.NewClassName(pkg, "TestApp")
	allMains := sorted_set.NewSortedSetFn([]types.ClassName{mainClass}, types.ClassNameLess)
	testSources := sorted_set.NewSortedSetFn([]javaFile{{
		pathRelativeToBazelWorkspaceRoot: "src/test/java/com/example/TestApp.java",
		pkg:                              pkg,
	}}, javaFileLess)
	cfg := javaconfig.New(".")
	cfg.SetGenerateBinary(false)
	result := language.GenerateResult{}

	(&javaLang{}).processJavaBinary(&rule.File{}, "src/test/java/com/example", allMains, testSources, nil, &result, cfg)

	require.Empty(t, result.Gen)
	require.Len(t, result.Empty, 1)
	require.Equal(t, "TestApp", result.Empty[0].Name())
}

func TestSuiteOwnedMainDeletionPreservesCustomNamedBinary(t *testing.T) {
	pkg := types.NewPackageName("com.example")
	mainClass := types.NewClassName(pkg, "TestApp")
	allMains := sorted_set.NewSortedSetFn([]types.ClassName{mainClass}, types.ClassNameLess)
	testSources := sorted_set.NewSortedSetFn([]javaFile{{
		pathRelativeToBazelWorkspaceRoot: "src/test/java/com/example/TestApp.java",
		pkg:                              pkg,
	}}, javaFileLess)
	file := rule.EmptyFile("BUILD", "src/test/java/com/example")
	intentional := rule.NewRule("java_binary", "custom_test_app")
	intentional.SetAttr("main_class", "com.example.TestApp")
	intentional.Insert(file)
	result := language.GenerateResult{}

	(&javaLang{}).processJavaBinary(file, "src/test/java/com/example", allMains, testSources, nil, &result, javaconfig.New("."))

	require.Len(t, result.Empty, 1)
	require.Equal(t, "TestApp", result.Empty[0].Name())
	require.NotEqual(t, intentional.Name(), result.Empty[0].Name())
	require.Equal(t, "custom_test_app", file.Rules[0].Name())
}

func TestSuiteOwnedMainCleanupRespectsKeptRuntimeDeps(t *testing.T) {
	for name, keep := range map[string]string{"kept": " # keep", "unkept": ""} {
		t.Run(name, func(t *testing.T) {
			file, err := rule.LoadData("BUILD.bazel", "src/test/java/com/example", []byte(`
java_binary(
    name = "TestApp",
    main_class = "com.example.TestApp",
    runtime_deps = [":example-test-lib"],`+keep+`
)
`))
			require.NoError(t, err)
			pkg := types.NewPackageName("com.example")
			mains := sorted_set.NewSortedSetFn([]types.ClassName{
				types.NewClassName(pkg, "TestApp"),
			}, types.ClassNameLess)
			sources := sorted_set.NewSortedSetFn([]javaFile{{
				pathRelativeToBazelWorkspaceRoot: "src/test/java/com/example/TestApp.java",
				pkg:                              pkg,
			}}, javaFileLess)
			lang := NewLanguage().(*javaLang)
			res := language.GenerateResult{}
			lang.processJavaBinary(file, file.Pkg, mains, sources, nil, &res, javaconfig.New("."))
			for _, phase := range []merger.Phase{merger.PreResolve, merger.PostResolve} {
				merger.MergeFile(file, res.Empty, res.Gen, phase, lang.Kinds(), nil)
			}
			file.Sync()
			if keep == "" {
				require.Empty(t, file.Rules)
			} else {
				require.Len(t, file.Rules, 1)
				require.Equal(t, []string{":example-test-lib"}, file.Rules[0].AttrStrings("runtime_deps"))
			}
		})
	}
}

func TestProductionMainStillGeneratesBinary(t *testing.T) {
	pkg := types.NewPackageName("com.example")
	mainClass := types.NewClassName(pkg, "App")
	allMains := sorted_set.NewSortedSetFn([]types.ClassName{mainClass}, types.ClassNameLess)
	result := language.GenerateResult{}

	(&javaLang{}).processJavaBinary(&rule.File{}, "src/main/java/com/example", allMains, nil, nil, &result, javaconfig.New("."))

	require.Empty(t, result.Empty)
	require.Len(t, result.Gen, 1)
	require.Equal(t, "App", result.Gen[0].Name())
	require.Equal(t, "com.example.App", result.Gen[0].AttrString("main_class"))
	require.Equal(t, []string{":example"}, result.Gen[0].AttrStrings("runtime_deps"))
}

func TestSccProductionMainsDependOnOwningGroup(t *testing.T) {
	const moduleRoot = "src/main/java"
	alphaPackage := types.NewPackageName("com.example.alpha")
	betaPackage := types.NewPackageName("com.example.beta")
	alphaMain := types.NewClassName(alphaPackage, "AlphaApp")
	betaMain := types.NewClassName(betaPackage, "BetaApp")
	packageWithMain := func(pkg types.PackageName, main types.ClassName, filename string) *java.Package {
		return &java.Package{
			Name:            pkg,
			DeclaredClasses: sorted_set.NewSortedSetFn([]types.ClassName{main}, types.ClassNameLess),
			Files:           sorted_set.NewSortedSet([]string{filename}),
			Mains:           sorted_set.NewSortedSetFn([]types.ClassName{main}, types.ClassNameLess),
		}
	}

	c, langs, _ := testConfig(t)
	rootConfig := javaconfig.New(c.RepoRoot)
	require.NoError(t, rootConfig.SetModuleGranularity("scc"))
	configs := c.Exts[languageName].(javaconfig.Configs)
	configs[moduleRoot] = rootConfig
	configs[moduleRoot+"/com"] = rootConfig.NewChild()
	configs[moduleRoot+"/com/example"] = rootConfig.NewChild()
	configs[moduleRoot+"/com/example/alpha"] = rootConfig.NewChild()
	configs[moduleRoot+"/com/example/beta"] = rootConfig.NewChild()

	l := langs[1].(*javaLang)
	parsedPackages := map[string]*java.Package{
		moduleRoot + "/com/example/alpha": packageWithMain(alphaPackage, alphaMain, "AlphaApp.java"),
		moduleRoot + "/com/example/beta":  packageWithMain(betaPackage, betaMain, "BetaApp.java"),
	}

	for directory, pkg := range parsedPackages {
		require.NoError(t, l.recordSourceFacts(c, directory, rootConfig, pkg))
	}
	plan, planErr := l.buildCompilationPlan(c, moduleRoot, "scc")
	require.NoError(t, planErr)
	names := plannedLibraryNames(rootConfig, plan)
	file, err := rule.LoadData(moduleRoot+"/BUILD.bazel", moduleRoot, []byte(`java_binary(
    name = "AlphaApp",
    main_class = "com.example.alpha.AlphaApp",
    runtime_deps = [
        ":java",
        ":kept_runtime",  # keep
        "//runtime:reviewed",
    ],
)
`))
	require.NoError(t, err)
	args := language.GenerateArgs{Config: c, File: file, Rel: moduleRoot}
	result := language.GenerateResult{}
	mainLibraryNames, productionLibraries := l.emitPlannedSourceLibraries(args, rootConfig, plan, names, plannedDependencies(c, plan, names), nil, "", &result)
	l.clearProductionLibraryTestOnly(args.File, &result, classifierFor(c), productionLibraries)
	allMains := sorted_set.NewSortedSetFn(
		[]types.ClassName{alphaMain, betaMain},
		types.ClassNameLess,
	)
	l.processJavaBinary(file, moduleRoot, allMains, nil, mainLibraryNames, &result, rootConfig)

	require.Equal(t, map[string]string{
		"com.example.alpha.AlphaApp": "alpha",
		"com.example.beta.BetaApp":   "beta",
	}, mainLibraryNames)
	generated := make(map[string]*rule.Rule)
	for _, generatedRule := range result.Gen {
		generated[generatedRule.Name()] = generatedRule
	}
	require.Contains(t, generated, "AlphaApp")
	require.Contains(t, generated, "BetaApp")
	require.ElementsMatch(t, []string{":alpha", ":kept_runtime", "//runtime:reviewed"}, generated["AlphaApp"].AttrStrings("runtime_deps"))
	require.Equal(t, []string{":beta"}, generated["BetaApp"].AttrStrings("runtime_deps"))
	require.NotContains(t, generated["AlphaApp"].AttrStrings("runtime_deps"), ":java")
	require.NotContains(t, generated["BetaApp"].AttrStrings("runtime_deps"), ":java")
}

func TestSccLibrariesIndexParserDeclaredClasses(t *testing.T) {
	const moduleRoot = "src/main/kotlin"
	pkg := types.NewPackageName("com.example")
	declared := []types.ClassName{
		types.NewClassName(pkg, "Secondary"),
		types.NewClassName(pkg, "topLevelFunction"),
	}
	c, langs, _ := testConfig(t)
	cfg := javaconfig.New(c.RepoRoot)
	require.NoError(t, cfg.SetModuleGranularity("scc"))
	configs := c.Exts[languageName].(javaconfig.Configs)
	configs[moduleRoot] = cfg
	configs[moduleRoot+"/com"] = cfg.NewChild()
	configs[moduleRoot+"/com/example"] = cfg.NewChild()
	l := langs[1].(*javaLang)
	parsedPackages := map[string]*java.Package{
		moduleRoot + "/com/example": {
			Name:            pkg,
			Files:           sorted_set.NewSortedSet([]string{"Declarations.kt"}),
			DeclaredClasses: sorted_set.NewSortedSetFn(declared, types.ClassNameLess),
		},
	}
	for directory, pkg := range parsedPackages {
		require.NoError(t, l.recordSourceFacts(c, directory, cfg, pkg))
	}
	plan, planErr := l.buildCompilationPlan(c, moduleRoot, "scc")
	require.NoError(t, planErr)
	names := plannedLibraryNames(cfg, plan)
	result := language.GenerateResult{}
	l.emitPlannedSourceLibraries(language.GenerateArgs{Config: c, Rel: moduleRoot}, cfg, plan, names, plannedDependencies(c, plan, names), nil, "", &result)

	require.Len(t, result.Gen, 1)
	for _, class := range declared {
		require.Contains(t, result.Gen[0].PrivateAttr(classesKey), class)
	}
}

func TestResourcesFollowSourceSetOwnership(t *testing.T) {
	for name, tc := range map[string]struct {
		rel          string
		files        []string
		resourceKind string
		generated    []string
		empty        []string
	}{
		"source-set resources produce targets": {
			rel: "src/main/resources", files: []string{"data.txt"},
			generated: []string{"resources", "resources_lib"},
		},
		"empty source-set resources remove stale targets": {
			rel: "src/main/resources", empty: []string{"resources", "resources_lib"},
		},
		"empty handwritten resources retain their wrapper": {
			rel: "src/main/resources", resourceKind: "filegroup",
		},
		"nonempty handwritten resources are not replaced": {
			rel: "src/main/resources", resourceKind: "filegroup", files: []string{"data.txt"},
		},
		"nested resources directory is not a source-set root": {
			rel: "src/main/resources/nested/resources", files: []string{"data.txt"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, langs, _ := testConfig(t)
			c.RepoRoot = t.TempDir()
			dir := filepath.Join(c.RepoRoot, tc.rel)
			require.NoError(t, os.MkdirAll(dir, 0755))
			for _, file := range tc.files {
				require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte("data"), 0644))
			}
			cfg := javaconfig.New(c.RepoRoot)
			cfg.SetSourcesetRoot("src/main")
			cfg.SetGenerateProto(false)
			c.Exts[languageName].(javaconfig.Configs)[tc.rel] = cfg
			var file *rule.File
			if tc.resourceKind != "" {
				var err error
				file, err = rule.LoadData("BUILD.bazel", tc.rel, []byte(tc.resourceKind+"(name = \"resources\")"))
				require.NoError(t, err)
			}
			result := langs[1].(*javaLang).GenerateRules(language.GenerateArgs{
				Config: c, Dir: dir, Rel: tc.rel, RegularFiles: tc.files, File: file,
			})
			var generated, empty []string
			for _, r := range result.Gen {
				generated = append(generated, r.Name())
			}
			for _, r := range result.Empty {
				empty = append(empty, r.Name())
			}
			for _, r := range result.Gen {
				if r.Kind() == "pkg_files" {
					require.Equal(t, []string{"//:__subpackages__"}, r.AttrStrings("visibility"))
				}
			}
			require.ElementsMatch(t, tc.generated, generated)
			require.ElementsMatch(t, tc.empty, empty)
		})
	}
}

func TestAggregateSourceSetResourcesReachLibrariesAndTests(t *testing.T) {
	for _, granularity := range []string{"module", "scc"} {
		for _, target := range []string{"library", "suite", "file"} {
			for _, resources := range []string{"present", "missing", "disabled"} {
				t.Run(granularity+"/"+target+"/"+resources, func(t *testing.T) {
					l, c, cfg := configuredAggregateForTest(t, granularity)
					isTest := target != "library"
					sourceSet, filename := "sample", "Example.kt"
					if isTest {
						sourceSet, filename = "test", "ExampleTest.kt"
						require.NoError(t, cfg.SetTestMode(target))
						require.NoError(t, cfg.SetJavaTestFileSuffixes("Test.java,Test.kt"))
					}
					cfg.SetSourcesetRoot("module/src/" + sourceSet)
					cfg.SetStripResourcesPrefix(cfg.SourcesetRoot() + "/resources")
					cfg.SetGenerateResources(resources != "disabled")
					resourceDir := filepath.Join(c.RepoRoot, cfg.SourcesetRoot(), "resources")
					if resources != "missing" {
						require.NoError(t, os.MkdirAll(resourceDir, 0755))
						require.NoError(t, os.WriteFile(filepath.Join(resourceDir, "config.yaml"), []byte("config: test"), 0644))
					}
					recordAggregatePackageForTest(t, l, c, "module/code", cfg.NewChild(), &java.Package{
						Name: types.NewPackageName("com.example"), TestPackage: isTest,
						Files: sorted_set.NewSortedSet([]string{filename}),
					})
					result := l.GenerateRules(language.GenerateArgs{Config: c, Dir: filepath.Join(c.RepoRoot, "module"), Rel: "module"})
					require.Len(t, result.Gen, 1)
					if resources == "present" {
						require.Equal(t, []string{"//" + cfg.SourcesetRoot() + "/resources"}, result.Gen[0].AttrStrings("resources"))
						require.Equal(t, cfg.StripResourcesPrefix(), result.Gen[0].AttrString("resource_strip_prefix"))
					} else {
						require.Empty(t, result.Gen[0].AttrStrings("resources"))
					}
					require.Empty(t, result.Gen[0].AttrStrings("runtime_deps"))
				})
			}
		}
	}
}

func TestResourceDependenciesAreRemovedWhenDiscoveryStops(t *testing.T) {
	for _, granularity := range []string{"package", "module", "scc"} {
		for _, mode := range []string{"suite", "file"} {
			for _, stop := range []string{"deleted", "disabled"} {
				t.Run(granularity+"/"+mode+"/"+stop, func(t *testing.T) {
					l, c, cfg := configuredAggregateForTest(t, granularity)
					cfg.SetSourcesetRoot("src/test")
					cfg.SetStripResourcesPrefix("src/test/resources")
					c.Exts[languageName].(javaconfig.Configs)["module/src/test/java"] = cfg
					require.NoError(t, os.MkdirAll(filepath.Join(c.RepoRoot, "module/src/test/java"), 0755))
					require.NoError(t, cfg.SetTestMode(mode))
					require.NoError(t, cfg.SetJavaTestFileSuffixes("Test.java"))
					resourceDir := filepath.Join(c.RepoRoot, "src/test/resources")
					require.NoError(t, os.MkdirAll(resourceDir, 0755))
					resource := filepath.Join(resourceDir, "config.yaml")
					require.NoError(t, os.WriteFile(resource, []byte("value: test"), 0644))
					source := "package com.example; public class ExampleTest {}"
					require.NoError(t, os.WriteFile(filepath.Join(c.RepoRoot, "module/src/test/java/ExampleTest.java"), []byte(source), 0644))
					args := language.GenerateArgs{Config: c, Dir: filepath.Join(c.RepoRoot, "module/src/test/java"), Rel: "module/src/test/java", RegularFiles: []string{"ExampleTest.java"}}
					first := l.GenerateRules(args)
					require.Len(t, first.Gen, 1)
					require.True(t, isTestRuleKind(c, cfg, first.Gen[0].Kind()))
					first.Gen[0].SetAttr("runtime_deps", append(first.Gen[0].AttrStrings("runtime_deps"), "//runtime:manual"))
					file := rule.EmptyFile(filepath.Join(args.Dir, "BUILD.bazel"), args.Rel)
					first.Gen[0].Insert(file)
					var err error
					args.File, err = rule.LoadData(file.Path, file.Pkg, file.Format())
					require.NoError(t, err)
					if stop == "deleted" {
						require.NoError(t, os.Remove(resource))
					} else {
						cfg.SetGenerateResources(false)
					}
					next := l.GenerateRules(args)
					require.Len(t, next.Gen, 1)
					info := l.Kinds()[next.Gen[0].Kind()]
					rule.MergeRules(next.Gen[0], args.File.Rules[0], info.MergeableAttrs, file.Path)
					rule.MergeRules(next.Gen[0], args.File.Rules[0], info.ResolveAttrs, file.Path)
					require.Empty(t, args.File.Rules[0].AttrStrings("resources"))
					require.Empty(t, args.File.Rules[0].AttrString("resource_strip_prefix"))
					require.Equal(t, []string{"//runtime:manual"}, args.File.Rules[0].AttrStrings("runtime_deps"))
				})
			}
		}
	}
}

func TestAnnotationResourceAttributesOverrideInference(t *testing.T) {
	for _, granularity := range []string{"package", "scc"} {
		for _, attr := range []string{"runtime_deps", "resources"} {
			t.Run(granularity+"/"+attr, func(t *testing.T) {
				l, c, cfg := configuredAggregateForTest(t, granularity)
				cfg.SetSourcesetRoot("src/test")
				cfg.SetStripResourcesPrefix("src/test/resources")
				c.Exts[languageName].(javaconfig.Configs)["module/src/test/java"] = cfg
				require.NoError(t, os.MkdirAll(filepath.Join(c.RepoRoot, "module/src/test/java"), 0755))
				require.NoError(t, cfg.SetTestMode("file"))

				dir := filepath.Join(c.RepoRoot, "src/test/resources")
				require.NoError(t, os.MkdirAll(dir, 0755))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("test"), 0644))
				source := "package com.example; @java.lang.Deprecated public class ExampleTest {}"
				require.NoError(t, os.WriteFile(filepath.Join(c.RepoRoot, "module/src/test/java/ExampleTest.java"), []byte(source), 0644))
				args := language.GenerateArgs{Config: c, Dir: filepath.Join(c.RepoRoot, "module/src/test/java"), Rel: "module/src/test/java", RegularFiles: []string{"ExampleTest.java"}}
				first := l.GenerateRules(args)
				require.Len(t, first.Gen, 1)
				first.Gen[0].SetAttr("runtime_deps", append(first.Gen[0].AttrStrings("runtime_deps"), "//runtime:manual"))
				file := rule.EmptyFile(filepath.Join(args.Dir, "BUILD.bazel"), args.Rel)
				first.Gen[0].Insert(file)
				var err error
				args.File, err = rule.LoadData(file.Path, file.Pkg, file.Format())
				require.NoError(t, err)
				cfg.MapAnnotationToAttribute("java.lang.Deprecated", attr, &bzl.LiteralExpr{Token: `["//manual:resource"]`})
				for range 2 {
					result := l.GenerateRules(args)
					require.Len(t, result.Gen, 1)
					info := l.Kinds()[result.Gen[0].Kind()]
					rule.MergeRules(result.Gen[0], args.File.Rules[0], info.MergeableAttrs, file.Path)
					rule.MergeRules(result.Gen[0], args.File.Rules[0], info.ResolveAttrs, file.Path)
					args.File, err = rule.LoadData(file.Path, file.Pkg, args.File.Format())
					require.NoError(t, err)
					require.Equal(t, `["//manual:resource"]`, bzl.FormatString(args.File.Rules[0].Attr(attr)))
					if attr == "resources" {
						require.Nil(t, args.File.Rules[0].Attr("resource_strip_prefix"))
						require.NotContains(t, args.File.Rules[0].AttrStrings("runtime_deps"), "//src/test/resources:resources_lib")
						require.Contains(t, args.File.Rules[0].AttrStrings("runtime_deps"), "//runtime:manual")
					}
				}
			})
		}
	}
}

func TestSuite(t *testing.T) {
	src := "FooTest.java"
	pkg := "com.example"

	type testCase struct {
		includePackageInName bool
		importedPackages     []string
		wantImports          []string
		wantDeps             []string
		wantRuntimeDeps      []string
		wantRunner           string
	}

	for name, tc := range map[string]testCase{
		"explicit junit4": {
			includePackageInName: false,
			importedPackages:     []string{"org.junit"},
			wantImports:          []string{"com.example", "org.junit"},
		},
		"explicit junit5": {
			includePackageInName: false,
			importedPackages:     []string{"org.junit.jupiter.api"},
			wantImports:          []string{"com.example", "org.junit.jupiter.api"},
			wantRuntimeDeps: []string{
				"@maven//:org_junit_jupiter_junit_jupiter_engine",
				"@maven//:org_junit_platform_junit_platform_launcher",
				"@maven//:org_junit_platform_junit_platform_reporting",
			},
			wantRunner: "junit5",
		},
		"parameterized junit5": {
			includePackageInName: false,
			importedPackages:     []string{"org.junit.jupiter.params"},
			wantImports:          []string{"com.example", "org.junit.jupiter.params"},
			wantRuntimeDeps: []string{
				"@maven//:org_junit_jupiter_junit_jupiter_engine",
				"@maven//:org_junit_platform_junit_platform_launcher",
				"@maven//:org_junit_platform_junit_platform_reporting",
			},
			wantRunner: "junit5",
		},
		"explicit both junit4 and junit5": {
			includePackageInName: false,
			importedPackages:     []string{"org.junit", "org.junit.jupiter.api"},
			wantImports:          []string{"com.example", "org.junit", "org.junit.jupiter.api"},
			wantRuntimeDeps: []string{
				"@maven//:org_junit_jupiter_junit_jupiter_engine",
				"@maven//:org_junit_platform_junit_platform_launcher",
				"@maven//:org_junit_platform_junit_platform_reporting",
				"@maven//:org_junit_vintage_junit_vintage_engine",
			},
			wantRunner: "junit5",
		},
	} {
		t.Run(name, func(t *testing.T) {
			var res language.GenerateResult

			l := newTestJavaLang(t)
			l.generateJavaTestSuite(nil, "blah", []string{src}, stringsToPackageNames([]string{pkg}), "maven", stringsToPackageNames(tc.importedPackages), nil, nil, nil, false, &res)

			require.Len(t, res.Gen, 1, "want 1 generated rule")

			rule := res.Gen[0]
			require.Equal(t, "java_test_suite", rule.Kind())
			require.Equal(t, "blah", rule.AttrString("name"))
			require.Equal(t, []string{"FooTest.java"}, rule.AttrStrings("srcs"))

			wantAttrs := []string{"name", "srcs"}
			if len(tc.wantRuntimeDeps) > 0 {
				wantAttrs = append(wantAttrs, "runtime_deps")
			}
			if tc.wantRunner != "" {
				wantAttrs = append(wantAttrs, "runner")
			}
			require.ElementsMatch(t, wantAttrs, rule.AttrKeys())

			require.Len(t, res.Imports, 1, "want 1 generated importedPackages")
			wantImports := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
			for _, wi := range tc.wantImports {
				wantImports.Add(types.NewPackageName(wi))
			}
			require.ElementsMatch(t, wantImports.SortedSlice(), res.Imports[0].(types.ResolveInput).ImportedPackageNames.SortedSlice())

			if len(tc.wantRuntimeDeps) > 0 {
				require.ElementsMatch(t, tc.wantRuntimeDeps, rule.AttrStrings("runtime_deps"))
			}

			if tc.wantRunner != "" {
				require.Equal(t, tc.wantRunner, rule.AttrString("runner"))
			}
		})
	}
}

func TestSuitePreservesExistingPlugins(t *testing.T) {
	f, err := rule.LoadData("BUILD.bazel", "", []byte(`
custom_test_suite(
    name = "blah",
    plugins = ["//processors:processor"],
)
`))
	require.NoError(t, err)

	var res language.GenerateResult
	l := newTestJavaLang(t)
	l.generateJavaTestSuite(
		f,
		"blah",
		[]string{"FooTest.java"},
		stringsToPackageNames([]string{"com.example"}),
		"maven",
		stringsToPackageNames([]string{"org.junit"}),
		nil, nil, nil, false,
		&res,
	)

	require.Len(t, res.Gen, 1)
	require.Equal(t, []string{"//processors:processor"}, res.Gen[0].AttrStrings("plugins"))
}

func TestCollisionFreeTestSuiteName(t *testing.T) {
	cfg := javaconfig.New(".")

	for name, tc := range map[string]struct {
		dirname                 string
		concreteTestTargetNames map[string]struct{}
		wantSuite               string
		wantGeneratedLibraries  []string
	}{
		"suite name matches concrete test target": {
			dirname: "CollisionTest",
			concreteTestTargetNames: map[string]struct{}{
				"CollisionTest": {},
			},
			wantSuite: "CollisionTest-tests",
			wantGeneratedLibraries: []string{
				"CollisionTest-tests-test-lib",
				"CollisionTest-tests-test-deps-lib",
				"CollisionTest-tests-test-runtime-deps-lib",
			},
		},
		"helper-only suite has no concrete test target": {
			dirname:                 "HelpersOnlyTest",
			concreteTestTargetNames: map[string]struct{}{},
			wantSuite:               "HelpersOnlyTest",
			wantGeneratedLibraries: []string{
				"HelpersOnlyTest-test-lib",
				"HelpersOnlyTest-test-deps-lib",
				"HelpersOnlyTest-test-runtime-deps-lib",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			gotSuite := collisionFreeTestSuiteName(cfg, tc.dirname, false, tc.concreteTestTargetNames)
			require.Equal(t, tc.wantSuite, gotSuite)
			require.Equal(t, tc.wantGeneratedLibraries, []string{
				testHelperLibname(gotSuite),
				gotSuite + "-test-deps-lib",
				gotSuite + "-test-runtime-deps-lib",
			})
		})
	}
}

func TestTransitionExistingLibraryKind(t *testing.T) {
	f, err := rule.LoadData("BUILD.bazel", "", []byte(`
java_library(name = "kotlin")
java_export(name = "kotlin_export")
kt_jvm_export(name = "java_export")
# keep
java_library(name = "kept")
kt_jvm_library(name = "java")
java_proto_library(name = "proto")
`))
	require.NoError(t, err)

	transitionExistingLibraryKind(f, "kotlin", "kt_jvm_library", kindClassifier{})
	transitionExistingLibraryKind(f, "kotlin_export", "kt_jvm_export", kindClassifier{})
	transitionExistingLibraryKind(f, "java_export", "java_export", kindClassifier{})
	transitionExistingLibraryKind(f, "kept", "kt_jvm_library", kindClassifier{})
	transitionExistingLibraryKind(f, "java", "java_library", kindClassifier{})
	transitionExistingLibraryKind(f, "proto", "java_library", kindClassifier{})

	got := make(map[string]string)
	for _, r := range f.Rules {
		got[r.Name()] = r.Kind()
	}
	require.Equal(t, map[string]string{
		"kotlin":        "kt_jvm_library",
		"kotlin_export": "kt_jvm_export",
		"java_export":   "java_export",
		"kept":          "java_library",
		"java":          "java_library",
		"proto":         "java_proto_library",
	}, got)
}

func TestTransitionExistingLibraryKindWithMappedKinds(t *testing.T) {
	f, err := rule.LoadData("BUILD.bazel", "", []byte(`
custom_java_library(name = "to_kotlin")
custom_kotlin_library(name = "to_java")
custom_java_library(name = "unchanged")
custom_java_export(name = "export_to_kotlin")
`))
	require.NoError(t, err)

	kindMap := map[string]config.MappedKind{
		"java_library":   {FromKind: "java_library", KindName: "custom_java_library"},
		"kt_jvm_library": {FromKind: "kt_jvm_library", KindName: "custom_kotlin_library"},
		"java_export":    {FromKind: "java_export", KindName: "custom_java_export"},
		"kt_jvm_export":  {FromKind: "kt_jvm_export", KindName: "custom_kotlin_export"},
	}

	kinds := kindClassifier{kindMap: kindMap}
	transitionExistingLibraryKind(f, "to_kotlin", "kt_jvm_library", kinds)
	transitionExistingLibraryKind(f, "to_java", "java_library", kinds)
	transitionExistingLibraryKind(f, "unchanged", "java_library", kinds)
	transitionExistingLibraryKind(f, "export_to_kotlin", "kt_jvm_export", kinds)

	got := make(map[string]string)
	for _, r := range f.Rules {
		got[r.Name()] = r.Kind()
	}
	require.Equal(t, map[string]string{
		"to_kotlin":        "custom_kotlin_library",
		"to_java":          "custom_java_library",
		"unchanged":        "custom_java_library",
		"export_to_kotlin": "custom_kotlin_export",
	}, got)
}

func TestDeclaredOuterClassNames(t *testing.T) {
	declared := sorted_set.NewSortedSetFn([]types.ClassName{
		types.NewClassName(types.NewPackageName("com.example"), "Regular"),
		types.NewClassName(types.NewPackageName("com.example"), "sample_config"),
	}, types.ClassNameLess)

	got := slices.Sorted(maps.Keys(declaredOuterClassNames(declared)))
	want := []string{"Regular", "sample_config"}
	require.Equal(t, want, got)
}

func TestAddNonLocalImports(t *testing.T) {
	src := sorted_set.NewSortedSetFn[types.ClassName]([]types.ClassName{}, types.ClassNameLess)
	for _, s := range []string{
		"com.example.a.b.Foo",        // same pkg, included class name: delete
		"com.example.a.b.Bar",        // same pkg, included class name: delete
		"com.example.a.b.Bar.SubBar", // same pkg, nested class, included class name: delete
		"com.example.a.b.Baz",        // same pkg, not included class name: keep
		"com.example.a.b.Baz.SubBaz", // same pkg, nested class, not included class name: keep
		"com.example.a.b.sample_config.Builder",
		"com.example.a.b.c.Foo", // different pkg: keep
		"com.example.a.Foo",     // different pkg: keep
		"com.another.a.b.Foo",   // different pkg: keep
	} {
		name, err := types.ParseClassName(s)
		if err != nil {
			t.Fatal(err)
		}
		src.Add(*name)
	}

	depsDst := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
	exportsDst := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
	addNonLocalImportsAndExports(depsDst, nil, exportsDst, nil, src, sorted_set.NewSortedSetFn[types.PackageName]([]types.PackageName{}, types.PackageNameLess), sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess), types.NewPackageName("com.example.a.b"), map[string]struct{}{"Foo": {}, "Bar": {}, "sample_config": {}})

	want := stringsToPackageNames([]string{
		"com.another.a.b",
		"com.example.a",
		"com.example.a.b",
		"com.example.a.b.c",
	}).SortedSlice()

	if diff := cmp.Diff(want, depsDst.SortedSlice()); diff != "" {
		t.Errorf("filterImports() mismatch (-want +got):\n%s", diff)
	}
}

func TestGenerateJavaLibraryPreservesUnqualifiedUndeclaredSamePackageClass(t *testing.T) {
	sharedPackage := types.NewPackageName("com.example.shared")
	consumer := types.NewClassName(sharedPackage, "Consumer")
	localSibling := types.NewClassName(sharedPackage, "LocalSibling")
	provider := types.NewClassName(sharedPackage, "Provider")

	// Model parser output for Consumer referring to a local sibling and to an
	// unqualified Provider supplied by another workspace target in the same package.
	importedClasses := sorted_set.NewSortedSetFn([]types.ClassName{
		localSibling,
		provider,
	}, types.ClassNameLess)
	declaredClasses := sorted_set.NewSortedSetFn([]types.ClassName{
		consumer,
		localSibling,
	}, types.ClassNameLess)
	modulePackages := stringsToPackageNames([]string{"com.example.shared"})

	importedPackages, importedClasses := filterImportsInModule(
		stringsToPackageNames([]string{"com.example.shared"}),
		importedClasses,
		modulePackages,
		declaredClasses,
	)

	var res language.GenerateResult
	l := newTestJavaLang(t)
	l.generateJavaLibrary(generateJavaLibraryArgs{
		File:                    nil,
		Rel:                     "consumer",
		LibraryKind:             "java_library",
		Result:                  &res,
		Config:                  javaconfig.New("."),
		Name:                    "consumer",
		Srcs:                    []string{"consumer/Consumer.java", "consumer/LocalSibling.java"},
		Packages:                modulePackages,
		Imports:                 importedPackages,
		ImportedClasses:         importedClasses,
		Exports:                 stringsToPackageNames(nil),
		ExportedClasses:         nil,
		ExternalExportedClasses: nil,
		AnnotationProcessors:    nil,
		TestOnly:                false,
	})

	require.Len(t, res.Imports, 1)
	resolveInput := res.Imports[0].(types.ResolveInput)
	require.Empty(t, resolveInput.ImportedPackageNames.SortedSlice())
	require.Equal(
		t, []types.ClassName{provider}, resolveInput.ImportedClasses.SortedSlice(),
	)
}

func TestFilterNamespaceClassesInModule(t *testing.T) {
	modulePackages := stringsToPackageNames([]string{
		"com.example.mod.ExampleQueries",
		"com.example.mod.ExampleQueries.ExampleFilters",
	})
	declaredClasses := sorted_set.NewSortedSetFn([]types.ClassName{
		types.NewClassName(types.NewPackageName("com.example.mod.ExampleQueries.ExampleFilters"), "FilterQuery"),
		types.NewClassName(types.NewPackageName("com.example.mod.ExampleQueries"), "QueryAliasesKt"),
	}, types.ClassNameLess)
	packages := stringsToPackageNames([]string{
		"com.example.mod",
		"com.external",
	})
	classes := sorted_set.NewSortedSetFn[types.ClassName]([]types.ClassName{}, types.ClassNameLess)
	for _, value := range []string{
		"com.example.mod.ExampleQueries",
		"com.example.mod.ExampleQueries.ExampleFilters.FilterQuery",
		"com.example.mod.ExampleQueries.QueryAliasesKt.Companion",
		"com.example.mod.ExampleQueries.ExternalSplit",
		"com.external.Widget",
	} {
		class, err := types.ParseClassName(value)
		if err != nil {
			t.Fatal(err)
		}
		classes.Add(*class)
	}

	gotPackages, gotClasses :=
		filterNamespaceClassesInModule(packages, classes, modulePackages, declaredClasses)
	require.Equal(t, []types.PackageName{{Name: "com.external"}}, gotPackages.SortedSlice())

	var gotClassNames []string
	for _, class := range gotClasses.SortedSlice() {
		gotClassNames = append(gotClassNames, class.FullyQualifiedClassName())
	}
	require.Equal(t, []string{
		"com.example.mod.ExampleQueries.ExternalSplit",
		"com.external.Widget",
	}, gotClassNames)
}

func TestResourceCollectionExcludesJvmSources(t *testing.T) {
	c, langs, _ := testConfig(t)
	c.RepoRoot = t.TempDir()
	const rel = "src/main/resources"
	dir := filepath.Join(c.RepoRoot, rel)
	for _, subdir := range []string{"only_kt", "mixed"} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, subdir), 0o755))
	}
	for name, contents := range map[string]string{
		"Root.kt":            "class Root",
		"root.conf":          "root = true",
		"only_kt/Ignored.kt": "class Ignored",
		"mixed/Ignored.kt":   "class Ignored",
		"mixed/Ignored.java": "class Ignored {}",
		"mixed/kept.yaml":    "kept: true",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o644))
	}

	cfg := javaconfig.New(c.RepoRoot)
	cfg.SetSourcesetRoot("src/main")
	cfg.SetGenerateProto(false)
	cfg.SetKotlinEnabled(false)
	c.Exts[languageName].(javaconfig.Configs)[rel] = cfg

	result := langs[1].(*javaLang).GenerateRules(language.GenerateArgs{
		Config:       c,
		Dir:          dir,
		Rel:          rel,
		RegularFiles: []string{"Root.kt", "root.conf"},
		Subdirs:      []string{"only_kt", "mixed"},
	})
	var pkgFiles *rule.Rule
	for _, r := range result.Gen {
		if r.Kind() == "pkg_files" {
			pkgFiles = r
		}
	}
	require.NotNil(t, pkgFiles)
	require.Equal(t, []string{"mixed/kept.yaml", "root.conf"}, pkgFiles.AttrStrings("srcs"))
}

func TestIsOwnedByModuleRoot(t *testing.T) {
	root := javaconfig.New(".")
	require.NoError(t, root.SetModuleGranularity("module"))

	owned := root.NewChild()
	packageBoundary := root.NewChild()
	require.NoError(t, packageBoundary.SetModuleGranularity("package"))
	packageChild := packageBoundary.NewChild()
	nestedRoot := packageBoundary.NewChild()
	require.NoError(t, nestedRoot.SetModuleGranularity("module"))
	nestedChild := nestedRoot.NewChild()
	directNestedRoot := root.NewChild()
	require.NoError(t, directNestedRoot.SetModuleGranularity("module"))
	directNestedChild := directNestedRoot.NewChild()

	cfgs := javaconfig.Configs{
		"module":                   root,
		"module/owned":             owned,
		"module/separate":          packageBoundary,
		"module/separate/child":    packageChild,
		"module/separate/nested":   nestedRoot,
		"module/separate/nested/x": nestedChild,
		"module/direct-nested":     directNestedRoot,
		"module/direct-nested/x":   directNestedChild,
	}

	for name, tc := range map[string]struct {
		candidate string
		want      bool
	}{
		"root":                     {candidate: "module", want: true},
		"inherited module child":   {candidate: "module/owned", want: true},
		"package boundary":         {candidate: "module/separate", want: false},
		"package boundary child":   {candidate: "module/separate/child", want: false},
		"nested module root":       {candidate: "module/separate/nested", want: false},
		"nested module root child": {candidate: "module/separate/nested/x", want: false},
		"direct nested root":       {candidate: "module/direct-nested", want: false},
		"direct nested root child": {candidate: "module/direct-nested/x", want: false},
		"path prefix sibling":      {candidate: "module-other", want: false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := isOwnedByModuleRoot(cfgs, tc.candidate, "module"); got != tc.want {
				t.Fatalf("isOwnedByModuleRoot(%q, %q) = %t, want %t", tc.candidate, "module", got, tc.want)
			}
		})
	}
}

func newTestJavaLang(t *testing.T) javaLang {
	t.Helper()
	logger := zerolog.New(zerolog.NewTestWriter(t))
	return javaLang{
		logger: logger,
	}
}

func stringsToPackageNames(strs []string) *sorted_set.SortedSet[types.PackageName] {
	ret := sorted_set.NewSortedSetFn[types.PackageName]([]types.PackageName{}, types.PackageNameLess)
	for _, s := range strs {
		ret.Add(types.NewPackageName(s))
	}
	return ret
}

func TestTransitionExistingLibraryKindAliasEdgeCases(t *testing.T) {
	f, err := rule.LoadData("BUILD.bazel", "", []byte(`
chained_java(name = "chained")
shared_jvm_library(name = "shared")
unknown_java_library(name = "unknown")
`))
	require.NoError(t, err)

	kindMap := map[string]config.MappedKind{
		// Chained alias: java_library -> mid_java -> chained_java.
		"java_library": {FromKind: "java_library", KindName: "mid_java"},
		"mid_java":     {FromKind: "mid_java", KindName: "chained_java"},
		// Both library kinds collapse onto the same alias.
		"kt_jvm_library": {FromKind: "kt_jvm_library", KindName: "chained_kotlin"},
	}
	transitionExistingLibraryKind(f, "chained", "kt_jvm_library", kindClassifier{kindMap: kindMap})

	collapsed := map[string]config.MappedKind{
		"java_library":   {FromKind: "java_library", KindName: "shared_jvm_library"},
		"kt_jvm_library": {FromKind: "kt_jvm_library", KindName: "shared_jvm_library"},
	}
	transitionExistingLibraryKind(f, "shared", "kt_jvm_library", kindClassifier{kindMap: collapsed})

	// An alias that no directive declares is left alone.
	transitionExistingLibraryKind(f, "unknown", "kt_jvm_library", kindClassifier{kindMap: kindMap})

	got := make(map[string]string)
	for _, r := range f.Rules {
		got[r.Name()] = r.Kind()
	}
	require.Equal(t, map[string]string{
		"chained": "chained_kotlin",
		"shared":  "shared_jvm_library",
		"unknown": "unknown_java_library",
	}, got)
}

func TestModuleBinaryLeavesKeptRuntimeReferencesUserMaintained(t *testing.T) {
	for _, tc := range []struct {
		name, runtime string
		want          []string
	}{
		{"unkept current repository", `runtime_deps = ["@my_repo//module:module-test-support"],`, []string{":module"}},
		{"kept current repository", "runtime_deps = [\n        \"@my_repo//module:module-test-support\", # keep\n    ],", []string{":module", "@my_repo//module:module-test-support"}},
		{"other repository", `runtime_deps = ["@other_repo//module:module-test-support"],`, []string{":module", "@other_repo//module:module-test-support"}},
		{"kept entry", "runtime_deps = [\n        \":module-test-support\", # keep\n    ],", []string{":module", ":module-test-support"}},
		{"kept attribute", `runtime_deps = [":module-test-support"], # keep`, []string{":module-test-support"}},
		{"kept expression", `runtime_deps = RUNTIME, # keep`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, c, cfg := configuredAggregateForTest(t, "module")
			c.RepoName = "my_repo"
			cfg.SetGenerateBinary(true)
			file, err := rule.LoadData("module/BUILD.bazel", "module", []byte(`
RUNTIME = [":module-test-support"]
java_library(name = "module", srcs = ["main/Deleted.java"])
java_library(name = "module-test-support", srcs = ["support/App.java", "support/Deleted.java"], testonly = True)
java_binary(name = "App", main_class = "support.App",
`+tc.runtime+`
)
`))
			require.NoError(t, err)
			supportCfg := cfg.NewChild()
			supportCfg.SetTestOnly(true)
			main := types.NewClassName(types.NewPackageName("support"), "App")
			c.Exts[languageName].(javaconfig.Configs)["module/support"] = supportCfg
			require.NoError(t, l.recordSourceFacts(c, "module/support", supportCfg, &java.Package{
				Name: main.PackageName(), Files: sorted_set.NewSortedSet([]string{"App.java"}),
				Mains: sorted_set.NewSortedSetFn([]types.ClassName{main}, types.ClassNameLess),
			}))
			for run := 1; run <= 2; run++ {
				res := l.GenerateRules(language.GenerateArgs{Config: c, Dir: filepath.Join(c.RepoRoot, "module"), Rel: "module", File: file})
				for _, phase := range []merger.Phase{merger.PreResolve, merger.PostResolve} {
					merger.MergeFile(file, res.Empty, res.Gen, phase, l.Kinds(), nil)
				}
				file.Sync()
				require.Len(t, file.Rules, 2, "surviving sources must have exactly one owner")
				for _, r := range file.Rules {
					if r.Kind() == "java_binary" {
						require.ElementsMatch(t, tc.want, r.AttrStrings("runtime_deps"))
						if tc.name == "kept expression" {
							require.Contains(t, string(file.Format()), "runtime_deps = RUNTIME,  # keep")
						}
					} else {
						require.Equal(t, "module", r.Name())
						require.Equal(t, []string{"support/App.java"}, r.AttrStrings("srcs"))
					}
				}
			}
		})
	}
}

func TestSCCLibraryRetainsTestOnlyWhenRuntimeOwnerBecomesFileModeHelper(t *testing.T) {
	l, c, cfg := configuredAggregateForTest(t, "scc")
	require.NoError(t, cfg.SetTestMode("file"))
	recordAggregatePackageForTest(t, l, c, "module/production", cfg.NewChild(), &java.Package{
		Name: types.NewPackageName("production"), Files: sorted_set.NewSortedSet([]string{"Main.java"}),
	})
	recordAggregatePackageForTest(t, l, c, "module/test", cfg.NewChild(), &java.Package{
		Name: types.NewPackageName("tests"), TestPackage: true, Files: sorted_set.NewSortedSet([]string{"Helper.java"}),
	})
	file, err := rule.LoadData("module/BUILD.bazel", "module", []byte(`
java_library(name = "module", srcs = ["Deleted.java"])
java_library(name = "production", srcs = ["production/Main.java"], testonly = True, runtime_deps = [":module"])
`))
	require.NoError(t, err)
	for run := 1; run <= 2; run++ {
		res := l.GenerateRules(language.GenerateArgs{Config: c, Dir: filepath.Join(c.RepoRoot, "module"), Rel: "module", File: file})
		for _, phase := range []merger.Phase{merger.PreResolve, merger.PostResolve} {
			merger.MergeFile(file, res.Empty, res.Gen, phase, l.Kinds(), nil)
		}
		file.Sync()
		for _, r := range file.Rules {
			require.True(t, ruleIsTestOnly(r), "run %d: %s lost testonly", run, r.Name())
		}
	}
}

func TestFileModeHelperExportTraversalHonoursResolveOverrides(t *testing.T) {
	l, c, cfg := configuredAggregateForTest(t, "scc")
	require.NoError(t, cfg.SetTestMode("file"))
	cfg.SetResolveToJavaExports(true)
	provided := types.NewClassName(types.NewPackageName("shared"), "Provided")
	recordAggregatePackageForTest(t, l, c, "module/provider", cfg.NewChild(), &java.Package{
		Name: provided.PackageName(), Files: sorted_set.NewSortedSet([]string{"Provided.java"}),
		DeclaredClasses: sorted_set.NewSortedSetFn([]types.ClassName{provided}, types.ClassNameLess),
	})
	recordAggregatePackageForTest(t, l, c, "module/test", cfg.NewChild(), &java.Package{
		Name: types.NewPackageName("tests"), TestPackage: true, Files: sorted_set.NewSortedSet([]string{"Helper.java"}),
		ImportedClasses: sorted_set.NewSortedSetFn([]types.ClassName{provided}, types.ClassNameLess),
	})
	file, err := rule.LoadData("module/BUILD.bazel", "module", []byte(`
# gazelle:resolve java shared.Provided //replacement:provider
java_export(name = "published", exports = [":module"])
`))
	require.NoError(t, err)
	new(resolve.Configurer).Configure(c, "module", file)
	res := l.GenerateRules(language.GenerateArgs{Config: c, Dir: filepath.Join(c.RepoRoot, "module"), Rel: "module", File: file})
	jr := l.Resolver
	jr.Imports(c, file.Rules[0], file)
	for _, r := range res.Gen {
		jr.Imports(c, r, file)
	}
	jr.ensureProviders(c)
	_, found := jr.components.BoundaryForMember(label.New("", "module", "provider"))
	require.False(t, found, "overridden workspace provider became a helper export dependency")
}

func TestSubtreeExportEmitsJavaExportUnlessKept(t *testing.T) {
	t.Run("source-less aggregate transitions to java_export", func(t *testing.T) {
		l, c, _ := configuredAggregateForTest(t, "package")
		f, err := rule.LoadData("module/BUILD.bazel", "module", []byte(`kt_jvm_export(name = "module", maven_coordinates = "example:module:1")`))
		require.NoError(t, err)
		res := l.GenerateRules(language.GenerateArgs{Config: c, Dir: filepath.Join(c.RepoRoot, "module"), Rel: "module", File: f})
		require.Len(t, res.Gen, 1)
		require.Equal(t, "java_export", res.Gen[0].Kind())
		require.Equal(t, "java_export", f.Rules[0].Kind())
	})

	t.Run("split Kotlin root sources transition aggregate to java_export", func(t *testing.T) {
		l, c, _ := configuredAggregateForTest(t, "package")
		require.NoError(t, os.WriteFile(filepath.Join(c.RepoRoot, "module/Root.kt"), []byte("package example\nclass Root"), 0644))
		f, err := rule.LoadData("module/BUILD.bazel", "module", []byte(`kt_jvm_export(name = "module", srcs = ["Root.kt"], maven_coordinates = "example:module:1")`))
		require.NoError(t, err)
		res := l.GenerateRules(language.GenerateArgs{Config: c, Dir: filepath.Join(c.RepoRoot, "module"), Rel: "module", File: f, RegularFiles: []string{"Root.kt"}})
		kinds := make(map[string]string)
		for _, r := range res.Gen {
			kinds[r.Name()] = r.Kind()
		}
		require.Equal(t, map[string]string{
			"module":         "java_export",
			"module-sources": "kt_jvm_library",
		}, kinds)
		for _, phase := range []merger.Phase{merger.PreResolve, merger.PostResolve} {
			merger.MergeFile(f, res.Empty, res.Gen, phase, l.Kinds(), nil)
		}
		f.Sync()
		merged := make(map[string]string)
		for _, r := range f.Rules {
			merged[r.Name()] = r.Kind()
		}
		require.Equal(t, map[string]string{
			"module":         "java_export",
			"module-sources": "kt_jvm_library",
		}, merged)
	})

	t.Run("kept kt_jvm_export stays kt_jvm_export", func(t *testing.T) {
		l, c, _ := configuredAggregateForTest(t, "package")
		f, err := rule.LoadData("module/BUILD.bazel", "module", []byte("# keep\nkt_jvm_export(name = \"module\", maven_coordinates = \"example:module:1\")\n"))
		require.NoError(t, err)
		res := l.GenerateRules(language.GenerateArgs{Config: c, Dir: filepath.Join(c.RepoRoot, "module"), Rel: "module", File: f})
		require.Empty(t, res.Gen)
		require.Equal(t, "kt_jvm_export", f.Rules[0].Kind())
	})

	t.Run("non-subtree source-bearing export emits kt_jvm_export", func(t *testing.T) {
		l, c, cfg := configuredAggregateForTest(t, "scc")
		c.KindMap = map[string]config.MappedKind{
			"kt_jvm_export": {FromKind: "kt_jvm_export", KindName: "custom_kt_jvm_export", KindLoad: "//libs:rules.bzl"},
		}
		recordAggregatePackageForTest(t, l, c, "module/slice", cfg.NewChild(), &java.Package{
			Name:  types.NewPackageName("slice"),
			Files: sorted_set.NewSortedSet([]string{"Slice.kt"}),
		})
		f, err := rule.LoadData("module/BUILD.bazel", "module", []byte(`java_export(name = "slice", maven_coordinates = "example:slice:1")`))
		require.NoError(t, err)
		res := l.GenerateRules(language.GenerateArgs{Config: c, Dir: filepath.Join(c.RepoRoot, "module"), Rel: "module", File: f})
		require.Len(t, res.Gen, 1)
		require.Equal(t, "kt_jvm_export", res.Gen[0].Kind())
		require.Equal(t, []string{"slice/Slice.kt"}, res.Gen[0].AttrStrings("srcs"))
		require.Equal(t, "custom_kt_jvm_export", f.Rules[0].Kind())
	})

	t.Run("sourceless subtree export aggregate stamps provider metadata on early return", func(t *testing.T) {
		l, c, _ := configuredAggregateForTest(t, "package")
		f, err := rule.LoadData("module/BUILD.bazel", "module", []byte(`load("@rules_jvm_external//:kt_defs.bzl", "kt_jvm_export")
kt_jvm_export(name = "module", maven_coordinates = "example:module:1")
`))
		require.NoError(t, err)
		res := l.GenerateRules(language.GenerateArgs{Config: c, Dir: filepath.Join(c.RepoRoot, "module"), Rel: "module", File: f})
		require.Len(t, res.Gen, 1)
		aggregate := res.Gen[0]
		require.Equal(t, "java_export", aggregate.Kind())
		facts, ok := aggregate.PrivateAttr(providerFactsKey).(generatedProviderFacts)
		require.True(t, ok, "deferred subtree aggregate must carry providerFactsKey")
		require.Equal(t, "java_export", facts.kind)
		require.Equal(t, productionSourceSet, facts.sourceSet)
		_, ok = aggregate.PrivateAttr(providerImportsKey).(types.ResolveInput)
		require.True(t, ok, "deferred subtree aggregate must carry providerImportsKey")
	})
}
