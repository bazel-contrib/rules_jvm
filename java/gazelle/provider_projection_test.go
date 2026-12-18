package gazelle

import (
	"bytes"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/javaconfig"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/compilation"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/maven"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/sorted_set"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/bazelbuild/bazel-gazelle/config"
	"github.com/bazelbuild/bazel-gazelle/label"
	"github.com/bazelbuild/bazel-gazelle/language"
	"github.com/bazelbuild/bazel-gazelle/merger"
	"github.com/bazelbuild/bazel-gazelle/resolve"
	"github.com/bazelbuild/bazel-gazelle/rule"
	"github.com/bazelbuild/buildtools/build"
	"github.com/rs/zerolog"
)

func TestPublicationsDeclareKotlinStdlibWithConsumerScope(t *testing.T) {
	for name, tc := range map[string]struct {
		api, memberAttrs, publicationAttrs, repository, existingExport string
		javaOnly                                                       bool
		want                                                           string
	}{
		"implicit runtime without imports": {want: "runtime_deps"},
		"kept stdlib export": {existingExport: `"@maven//:org_jetbrains_kotlin_kotlin_stdlib", # keep
`, want: "exports"},
		"removed stdlib API export":          {existingExport: `"@maven//:org_jetbrains_kotlin_kotlin_stdlib",`, want: "runtime_deps"},
		"stdlib in public API":               {api: "kotlin.Pair", want: "exports"},
		"stdlib reflection interface":        {api: "kotlin.reflect.KClass", want: "exports"},
		"synthetic reflection function":      {api: "kotlin.reflect.KFunction3", want: "runtime_deps"},
		"reflection is a separate artefact":  {api: "kotlin.reflect.full.KClasses", want: "runtime_deps"},
		"configured Maven repository":        {repository: "dependencies", want: "runtime_deps"},
		"retained runtime expression":        {publicationAttrs: `runtime_deps = select({"//:enabled": ["@runtime//:extra"], "//conditions:default": []}),`, want: "runtime_deps"},
		"separately published dependency":    {memberAttrs: `tags = ["maven_coordinates=example:member:1"],`},
		"compile-only dependency":            {memberAttrs: `neverlink = True,`},
		"deployment exclusion":               {publicationAttrs: `deploy_env = [":member"],`},
		"conditional deployment environment": {publicationAttrs: `deploy_env = select({"//conditions:default": []}),`, want: "runtime_deps"},
		"Java-only publication":              {javaOnly: true},
		"explicit Java runtime dependency":   {javaOnly: true, publicationAttrs: `runtime_deps = ["@maven//:org_jetbrains_kotlin_kotlin_stdlib"],`, want: "runtime_deps"},
	} {
		t.Run(name, func(t *testing.T) {
			kind, extension := "kt_jvm_library", "kt"
			if tc.javaOnly {
				kind, extension = "java_library", "java"
			}
			var api []types.ClassName
			if tc.api != "" {
				class, err := types.ParseClassName(tc.api)
				if err != nil {
					t.Fatal(err)
				}
				api = append(api, *class)
			}
			facts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
				Directory: "module", SourceSet: productionSourceSet, Files: []string{"module/Member." + extension},
				PackageName: types.NewPackageName("example"), ExportedClasses: api,
			})
			if err != nil {
				t.Fatal(err)
			}
			jr, c, pc, ix := providerProjectionTest(t, fmt.Sprintf(`
load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
java_export(name = "publication", exports = [":member", %s], %s)
%s(name = "member", srcs = ["Member.%s"], %s)
`, tc.existingExport, tc.publicationAttrs, kind, extension, tc.memberAttrs), facts)
			if tc.repository != "" {
				pc.SetMavenRepositoryName(tc.repository)
			}
			from := label.New("", "module", "publication")
			record := jr.providerRules[from]
			generated := rule.NewRule(record.rule.Kind(), record.rule.Name())
			for _, attr := range record.rule.AttrKeys() {
				generated.SetAttr(attr, record.rule.Attr(attr))
			}
			if tc.existingExport != "" {
				generated.SetAttr("exports", []string{":member"})
			}
			empty := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
			classes := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
			jr.Resolve(c, ix, nil, generated, types.ResolveInput{
				PackageNames: empty, ImportedPackageNames: empty, ExportedPackageNames: empty,
				ImportedClasses: classes, ExportedClassNames: classes, AnnotationProcessors: classes,
			}, from)
			rule.MergeRules(generated, record.rule, map[string]bool{"exports": true, "runtime_deps": true}, "module/BUILD.bazel")
			stdlib := maven.LabelFromArtifact(pc.MavenRepositoryName(), "org.jetbrains.kotlin:kotlin-stdlib").String()
			if strings.Contains(tc.publicationAttrs, "runtime_deps = select(") {
				output := string(record.file.Format())
				if !strings.Contains(output, stdlib) || !strings.Contains(output, "select(") || !strings.Contains(output, "@runtime//:extra") {
					t.Errorf("runtime dependencies lost: %s", output)
				}
			} else {
				for _, attr := range []string{"exports", "runtime_deps"} {
					if got := slices.Contains(record.rule.AttrStrings(attr), stdlib); got != (attr == tc.want) {
						t.Errorf("stdlib in %s = %t, want %t", attr, got, attr == tc.want)
					}
				}
			}
		})
	}
}

func TestGeneratedKotlinRuntimeFollowsPublicationChanges(t *testing.T) {
	content := `load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
java_export(name = "publication", exports = [":member"], runtime_deps = ["@runtime//:extra"])
kt_jvm_library(name = "member", srcs = ["Member.kt"])
`
	for _, repository := range []string{"maven", "dependencies", ""} {
		if repository == "" {
			content = strings.ReplaceAll(content, "kt_jvm_library(", "java_library(")
			content = strings.ReplaceAll(content, "Member.kt", "Member.java")
		}
		jr, c, pc, ix := providerProjectionTest(t, content)
		if repository != "" {
			pc.SetMavenRepositoryName(repository)
		}
		from := label.New("", "module", "publication")
		record := jr.providerRules[from]
		empty := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
		classes := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
		jr.Resolve(c, ix, nil, record.rule, types.ResolveInput{
			PackageNames: empty, ImportedPackageNames: empty, ExportedPackageNames: empty,
			ImportedClasses: classes, ExportedClassNames: classes, AnnotationProcessors: classes,
		}, from)
		want := []string{"@runtime//:extra"}
		if repository != "" {
			want = append(want, maven.LabelFromArtifact(repository, "org.jetbrains.kotlin:kotlin-stdlib").String())
		}
		slices.Sort(want)
		got := record.rule.AttrStrings("runtime_deps")
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("repository %q: runtime dependencies = %v, want %v", repository, got, want)
		}
		content = string(record.file.Format())
		// Source-bearing exports collect retained labels before generating their rule.
		retained := jr.lang.collectRuntimeDeps("kt_jvm_export", "publication", record.file)
		if got := labelsToStrings(retained.SortedSlice()); !slices.Equal(got, []string{"@runtime//:extra"}) {
			t.Errorf("retained runtime dependencies = %v, want only the explicit dependency", got)
		}
	}
}

func TestSourceBearingKotlinPublicationsPreserveRuntimeExpressions(t *testing.T) {
	for _, runtime := range []string{
		`select({"//conditions:default": ["@runtime//:extra"]})`,
		`["@runtime//:unconditional"] + select({"//:enabled": ["@runtime//:extra"], "//conditions:default": []})`,
		`["@runtime//:extra"], # keep`,
	} {
		t.Run(runtime, func(t *testing.T) {
			content := `load("@rules_jvm_external//:kt_defs.bzl", "kt_jvm_export")
kt_jvm_export(name = "publication", srcs = ["Member.kt"], runtime_deps = ` + runtime + `
)
`
			for round := 0; round < 2; round++ {
				jr, c, pc, ix := providerProjectionTest(t, content)
				from := label.New("", "module", "publication")
				record := jr.providerRules[from]
				result := language.GenerateResult{}
				empty := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
				classes := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
				jr.lang.generateJavaLibrary(generateJavaLibraryArgs{
					File: record.file, Rel: "module", LibraryKind: "kt_jvm_export", Name: "publication",
					Result: &result, Config: pc, Srcs: []string{"module/Member.kt"}, Packages: empty,
					Imports: empty, Exports: empty, ImportedClasses: classes, ExportedClasses: classes,
				})
				generated := result.Gen[0]
				merger.MergeFile(record.file, result.Empty, result.Gen, merger.PreResolve, jr.lang.Kinds(), nil)
				jr.Resolve(c, ix, nil, generated, result.Imports[0], from)
				merger.MergeFile(record.file, result.Empty, result.Gen, merger.PostResolve, jr.lang.Kinds(), nil)
				content = string(record.file.Format())
				for _, retained := range []string{"select(", "@runtime//:extra", "//conditions:default", "//:enabled", "@runtime//:unconditional"} {
					if strings.Contains(runtime, retained) && !strings.Contains(content, retained) {
						t.Fatalf("round %d lost %q from runtime dependencies: %s", round, retained, content)
					}
				}
				wantStdlib := 1
				if strings.Contains(runtime, "# keep") {
					wantStdlib = 0
				}
				if strings.Count(content, generatedKotlinRuntimeComment) != wantStdlib {
					t.Fatalf("round %d should contain %d generated stdlib dependencies: %s", round, wantStdlib, content)
				}
			}
		})
	}
}

func TestKotlinTestFriendsRespectSourceSetOwnership(t *testing.T) {
	const ownMain = "sample/core/src/main/kotlin/com/example"
	const foreignMain = "sample/support/src/main/kotlin/com/example"
	const fixture = "sample/core/src/testFixtures/kotlin/com/example"
	type source struct{ directory, root string }
	for _, granularity := range []string{"package", "scc"} {
		for name, tc := range map[string]struct {
			testRoot string
			sources  []source
			deps     []string
			want     []string
			wantDeps []string
			export   bool
		}{
			"own package without imports":                   {testRoot: "sample/core/src/test", sources: []source{{ownMain, "sample/core/src/main"}, {foreignMain, "sample/support/src/main"}}, want: []string{"//" + ownMain + ":library"}},
			"foreign imports remain dependencies":           {testRoot: "sample/core/src/test", sources: []source{{ownMain, "sample/core/src/main"}, {foreignMain, "sample/support/src/main"}}, deps: []string{"//" + ownMain + ":library", "//" + foreignMain + ":library"}, wantDeps: []string{"//" + foreignMain + ":library"}, want: []string{"//" + ownMain + ":library"}},
			"foreign package alone":                         {testRoot: "sample/core/src/test", sources: []source{{foreignMain, "sample/support/src/main"}}, deps: []string{"//" + foreignMain + ":library"}, wantDeps: []string{"//" + foreignMain + ":library"}},
			"test fixtures are not main":                    {testRoot: "sample/core/src/test", sources: []source{{fixture, "sample/core/src/testFixtures"}}},
			"nested sibling project":                        {testRoot: "sample/core/src/test", sources: []source{{"sample/core/nested/src/main/kotlin/com/example", "sample/core/nested/src/main"}}},
			"configured sibling roots":                      {testRoot: "sample/core/sources/test", sources: []source{{"sample/core/sources/main/kotlin/com/example", "sample/core/sources/main"}, {foreignMain, "sample/support/src/main"}}, want: []string{"//sample/core/sources/main/kotlin/com/example:library"}},
			"test fixtures associate own main":              {testRoot: "sample/core/src/testFixtures", sources: []source{{ownMain, "sample/core/src/main"}, {foreignMain, "sample/support/src/main"}}, want: []string{"//" + ownMain + ":library"}},
			"custom source set has no implicit association": {testRoot: "sample/core/src/integrationTest", sources: []source{{ownMain, "sample/core/src/main"}}},
			"java and kotlin share main source set":         {testRoot: "sample/core/src/test", sources: []source{{"sample/core/src/main/java/com/example", "sample/core/src/main"}, {foreignMain, "sample/support/src/main"}}, want: []string{"//sample/core/src/main/java/com/example:library"}},
			"ambiguous own compilers remain ambiguous":      {testRoot: "sample/core/src/test", sources: []source{{ownMain, "sample/core/src/main"}, {"sample/core/src/main/kotlin/other", "sample/core/src/main"}}},
			"unconfigured test layout retains legacy":       {sources: []source{{foreignMain, "sample/support/src/main"}}, want: []string{"//" + foreignMain + ":library"}},
			"unconfigured producer is not an owner":         {testRoot: "sample/core/src/test", sources: []source{{ownMain, ""}}},
			"qualified foreign dependency is not a friend":  {testRoot: "sample/core/src/test", sources: []source{{ownMain, "sample/core/src/main"}, {foreignMain, "sample/support/src/main"}}, deps: []string{"@workspace//" + foreignMain + ":library"}, wantDeps: []string{"@workspace//" + foreignMain + ":library"}, want: []string{"//" + ownMain + ":library"}},
			"own wrapper projects to its compiler":          {testRoot: "sample/core/src/test", sources: []source{{ownMain, "sample/core/src/main"}, {foreignMain, "sample/support/src/main"}}, deps: []string{"//" + ownMain + ":library", "//" + foreignMain + ":library"}, wantDeps: []string{"//" + foreignMain + ":library"}, want: []string{"//" + ownMain + ":library-lib"}, export: true},
		} {
			t.Run(granularity+"/"+name, func(t *testing.T) {
				testDirectory := "tests/kotlin/com/example"
				if tc.testRoot != "" {
					testDirectory = tc.testRoot + "/kotlin/com/example"
				}
				c := config.New()
				c.RepoName = "workspace"
				new(resolve.Configurer).RegisterFlags(nil, "fix", c)
				cfg := javaconfig.New(".")
				cfg.SetSourcesetRoot(tc.testRoot)
				if err := cfg.SetModuleGranularity(granularity); err != nil {
					t.Fatal(err)
				}
				configs := javaconfig.Configs{testDirectory: cfg}
				c.Exts[languageName] = configs
				l := NewLanguage().(*javaLang)
				ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return l.Resolver })
				pkg := types.NewPackageName("com.example")
				for index, source := range tc.sources {
					pc := cfg.NewChild()
					pc.SetSourcesetRoot(source.root)
					configs[source.directory] = pc
					content := `load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
kt_jvm_library(name = "library", srcs = ["Main.kt"])
`
					if tc.export {
						content = `load("@rules_jvm_external//:kt_defs.bzl", "kt_jvm_export")
kt_jvm_export(name = "library", srcs = ["Main.kt"], maven_coordinates = "example:library:1")
`
					}
					f, err := rule.LoadData(source.directory+"/BUILD.bazel", source.directory, []byte(content))
					if err != nil {
						t.Fatal(err)
					}
					r := f.Rules[0]
					r.SetPrivateAttr(packagesKey, []types.ResolvableJavaPackage{*types.NewResolvableJavaPackage(pkg, false, false)})
					class := types.NewClassName(pkg, fmt.Sprintf("Main%d", index))
					r.SetPrivateAttr(classesKey, []types.ClassName{class})
					l.kotlinLibraries["//"+source.directory+":library"] = true
					ix.AddRule(c, r, f)
				}
				ix.Finish()
				matches := ix.FindRulesByImportWithConfig(c, resolve.ImportSpec{Lang: languageName, Imp: types.NewResolvableJavaPackage(pkg, false, false).String()}, languageName)
				if len(matches) != len(tc.sources) {
					t.Fatalf("fixture providers = %v, want %d", matches, len(tc.sources))
				}
				jr := l.Resolver
				jr.ensureProviders(c)
				for _, source := range tc.sources {
					compiler, supported := l.kotlinAssociateLabel(label.New("", source.directory, "library"))
					p, found := jr.components.Provider(compiler)
					if !supported || !found || !p.DirectKotlinCompilation() {
						t.Fatal("fixture must register a Kotlin compiler")
					}
				}
				consumer := rule.NewRule("java_test_suite", "example")
				consumer.SetAttr("srcs", []string{"ExampleTest.kt"})
				if len(tc.deps) > 0 {
					consumer.SetAttr("deps", tc.deps)
				}
				input := types.ResolveInput{PackageNames: sorted_set.NewSortedSetFn([]types.PackageName{pkg}, types.PackageNameLess)}
				jr.populateAssociatesAttr(c, ix, input, consumer, true, label.New(c.RepoName, testDirectory, "example"))
				excludeKotlinAssociatesFromDeps(c, consumer, label.New(c.RepoName, testDirectory, "example"))
				if got := consumer.AttrStrings("associates"); !reflect.DeepEqual(got, tc.want) {
					t.Errorf("associates = %v, want %v", got, tc.want)
				}
				if got := consumer.AttrStrings("deps"); !reflect.DeepEqual(got, tc.wantDeps) {
					t.Errorf("deps = %v, want %v", got, tc.wantDeps)
				}
			})
		}
	}
}

func publicationFriendTest(t *testing.T, kind string, split bool) (*Resolver, *config.Config, *javaconfig.Config, *resolve.RuleIndex, types.PackageName) {
	t.Helper()
	c := config.New()
	new(resolve.Configurer).RegisterFlags(nil, "fix", c)
	pc := javaconfig.New(".")
	pc.SetResolveToJavaExports(true)
	c.Exts[languageName] = javaconfig.Configs{"module": pc, "tests": pc}
	l := NewLanguage().(*javaLang)
	var err error
	l.mavenResolver, err = maven.NewResolver()
	if err != nil {
		t.Fatal(err)
	}
	source := "Member.kt"
	if kind == "java_library" {
		source = "Member.java"
	}
	content := fmt.Sprintf(`
load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
load("@rules_jvm_external//:defs.bzl", "java_export")
%s(name = "member", srcs = [%q], visibility = ["//module:__pkg__"])
kt_jvm_library(name = "other", srcs = ["Other.kt"])
java_export(name = "publication", exports = [":member"])
`, kind, source)
	f, err := rule.LoadData("module/BUILD.bazel", "module", []byte(content))
	if err != nil {
		t.Fatal(err)
	}
	ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return l.Resolver })
	pkg := types.NewPackageName("example.shared")
	for _, r := range f.Rules {
		if r.Name() == "member" || (r.Name() == "other" && split) {
			class := types.NewClassName(pkg, map[string]string{"member": "Member", "other": "Other"}[r.Name()])
			r.SetPrivateAttr(packagesKey, []types.ResolvableJavaPackage{*types.NewResolvableJavaPackage(pkg, false, false)})
			r.SetPrivateAttr(classesKey, []types.ClassName{class})
			l.kotlinLibraries["//module:"+r.Name()] = r.Kind() == "kt_jvm_library"
		}
		ix.AddRule(c, r, f)
	}
	ix.Finish()
	jr := l.Resolver
	jr.ensureProviders(c)
	return jr, c, pc, ix, pkg
}

func TestKotlinFriendsRetainExactCompilerUntilAssociateSelection(t *testing.T) {
	jr, c, _, ix, pkg := publicationFriendTest(t, "kt_jvm_library", true)
	consumer := rule.NewRule("java_test", "consumer")
	consumer.SetAttr("srcs", []string{"Consumer.kt"})
	consumer.SetAttr("deps", []string{"//module:publication"})
	input := types.ResolveInput{
		PackageNames:         sorted_set.NewSortedSetFn([]types.PackageName{pkg}, types.PackageNameLess),
		ImportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{pkg}, types.PackageNameLess),
		ImportedClasses:      sorted_set.NewSortedSetFn([]types.ClassName{types.NewClassName(pkg, "Member")}, types.ClassNameLess),
		ExportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
		ExportedClassNames:   sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
		AnnotationProcessors: sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
	}
	jr.Resolve(c, ix, nil, consumer, input, label.New("", "tests", "consumer"))
	if got := consumer.AttrStrings("associates"); !reflect.DeepEqual(got, []string{"//module:member"}) {
		t.Errorf("associates = %v, want exact production compiler", got)
	}
	if got := consumer.AttrStrings("deps"); !reflect.DeepEqual(got, []string{"//module:publication-lib"}) {
		t.Errorf("deps = %v, want unmerged source library", got)
	}
}

func TestKotlinSupportTargetsResolvePackageAndClassImportsToTheSameCompiler(t *testing.T) {
	jr, c, pc, ix, pkg := publicationFriendTest(t, "kt_jvm_library", false)
	packages := sorted_set.NewSortedSetFn([]types.PackageName{pkg}, types.PackageNameLess)
	for _, tc := range []struct {
		name    string
		classes []types.ClassName
	}{
		{name: "named class", classes: []types.ClassName{types.NewClassName(pkg, "Member")}},
		{name: "package only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			consumer := rule.NewRule("kt_jvm_library", "support")
			consumer.SetAttr("srcs", []string{"Support.kt"})
			consumer.SetPrivateAttr(providerFactsKey, generatedProviderFacts{sourceSet: supportSourceSet})
			classes := sorted_set.NewSortedSetFn(tc.classes, types.ClassNameLess)
			jr.populateAttr(c, pc, consumer, "deps", packages, classes, ix, false, label.New("", "tests", "support"), packages)
			if got := consumer.AttrStrings("deps"); !slices.Equal(got, []string{"//module:member"}) {
				t.Errorf("deps = %v, want exact production compiler", got)
			}
		})
	}
}

func TestKotlinFriendPublicationsUseSourceLibraries(t *testing.T) {
	for name, tc := range map[string]struct {
		testPackage string
		importName  string
		initialDeps []string
		publication string
		load        string
		explicit    bool
		wantDeps    []string
	}{
		"cross package import":              {testPackage: "example", importName: "example.fakes.Fake"},
		"reverse cross package import":      {testPackage: "example.fakes", importName: "example.Member"},
		"publication not imported":          {testPackage: "example"},
		"retained publication":              {testPackage: "example", importName: "example.Member", initialDeps: []string{"//module:publication"}},
		"unrelated dependency":              {testPackage: "example", importName: "example.Member", initialDeps: []string{"//unrelated:library"}, wantDeps: []string{"//module:publication-lib", "//unrelated:library"}},
		"publication resources and runtime": {testPackage: "example", importName: "example.Member", publication: `resources = ["resource.txt"], runtime_deps = ["//runtime:library"],`},
		"opaque publication contents":       {testPackage: "example", importName: "example.Member", publication: `resources = glob(["*.txt"]), runtime_deps = select({"//conditions:default": ["//runtime:library"]}),`},
		"explicit publication override":     {testPackage: "example", importName: "example.Member", explicit: true, wantDeps: []string{"//module:publication"}},
		"unknown producer contract":         {testPackage: "example", importName: "example.Member", load: "//custom:defs.bzl", initialDeps: []string{"//module:publication"}, wantDeps: []string{"//module:publication"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := config.New()
			new(resolve.Configurer).RegisterFlags(nil, "fix", c)
			pc := javaconfig.New(".")
			pc.SetResolveToJavaExports(true)
			c.Exts[languageName] = javaconfig.Configs{"module": pc, "tests": pc}
			l := NewLanguage().(*javaLang)
			var err error
			l.mavenResolver, err = maven.NewResolver()
			if err != nil {
				t.Fatal(err)
			}
			load := tc.load
			if load == "" {
				load = "@rules_jvm_external//:defs.bzl"
			}
			publication := tc.publication
			if !strings.Contains(publication, "exports =") {
				publication += `exports = [":member", ":other"],`
			}
			f, err := rule.LoadData("module/BUILD.bazel", "module", []byte(fmt.Sprintf(`
load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
load(%q, "java_export")
kt_jvm_library(name = "member", srcs = ["Member.kt", "Fake.kt"])
java_library(name = "other", srcs = ["Other.java"])
java_export(name = "publication", %s)
`, load, publication)))
			if err != nil {
				t.Fatal(err)
			}
			ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return l.Resolver })
			memberClasses := []types.ClassName{types.NewClassName(types.NewPackageName("example"), "Member"), types.NewClassName(types.NewPackageName("example.fakes"), "Fake")}
			for _, r := range f.Rules {
				if r.Name() == "member" {
					r.SetPrivateAttr(classesKey, memberClasses)
					r.SetPrivateAttr(packagesKey, []types.ResolvableJavaPackage{*types.NewResolvableJavaPackage(types.NewPackageName("example"), false, false), *types.NewResolvableJavaPackage(types.NewPackageName("example.fakes"), false, false)})
					l.kotlinLibraries["//module:member"] = true
				}
				ix.AddRule(c, r, f)
			}
			consumerFile, err := rule.LoadData("tests/BUILD.bazel", "tests", []byte(`java_test_suite(name = "consumer", srcs = ["Consumer.kt"], runtime_deps = select({"//conditions:default": ["//runner:library"]}))`))
			if err != nil {
				t.Fatal(err)
			}
			consumer := consumerFile.Rules[0]
			consumer.SetAttr("deps", tc.initialDeps)
			imports := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
			if tc.importName != "" {
				class, err := types.ParseClassName(tc.importName)
				if err != nil {
					t.Fatal(err)
				}
				imports.Add(*class)
			}
			input := types.ResolveInput{
				PackageNames:         sorted_set.NewSortedSetFn([]types.PackageName{types.NewPackageName(tc.testPackage)}, types.PackageNameLess),
				ImportedClasses:      imports,
				ImportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
				ExportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
				ExportedClassNames:   sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
				AnnotationProcessors: sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
			}
			if tc.explicit {
				configurer := new(resolve.Configurer)
				configurer.Configure(c, "tests", rule.EmptyFile("tests/BUILD.bazel", "tests"))
				directive, _ := rule.LoadData("tests/BUILD.bazel", "tests", []byte("# gazelle:resolve java example.Member //module:publication\n"))
				configurer.Configure(c, "tests", directive)
			}
			ix.Finish()
			jr := l.Resolver
			jr.Resolve(c, ix, nil, consumer, input, label.New("", "tests", "consumer"))
			if got := consumer.AttrStrings("associates"); !reflect.DeepEqual(got, []string{"//module:member"}) {
				t.Errorf("associates = %v, want exact compiler", got)
			}
			want := tc.wantDeps
			if want == nil {
				want = []string{"//module:publication-lib"}
			}
			if got := consumer.AttrStrings("deps"); !reflect.DeepEqual(got, want) {
				t.Errorf("deps = %v, want %v", got, want)
			}
			if !strings.Contains(string(consumerFile.Format()), `runtime_deps = select(`) {
				t.Fatal("runtime dependency expression was changed")
			}
		})
	}
}

func TestFriendSourceLibrariesRegenerateAfterPublicationRename(t *testing.T) {
	file := rule.EmptyFile("tests/BUILD.bazel", "tests")
	for _, name := range []string{"publication", "publication", "renamed", "renamed"} {
		jr, c, _, _, pkg := publicationFriendTest(t, "kt_jvm_library", false)
		production := jr.providerRules[label.New("", "module", "publication")].file
		production.Rules[2].SetName(name)
		jr.providerRules = nil
		jr.components = nil
		jr.providerPublications = nil
		ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return jr })
		for _, r := range production.Rules {
			ix.AddRule(c, r, production)
		}
		generated := rule.NewRule("java_test_suite", "consumer")
		generated.SetAttr("srcs", []string{"Consumer.kt"})
		generated.SetAttr("runtime_deps", []string{"//runner:library"})
		input := types.ResolveInput{
			PackageNames:         sorted_set.NewSortedSetFn([]types.PackageName{pkg}, types.PackageNameLess),
			ImportedClasses:      sorted_set.NewSortedSetFn([]types.ClassName{types.NewClassName(pkg, "Member")}, types.ClassNameLess),
			ImportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
			ExportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
			ExportedClassNames:   sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
			AnnotationProcessors: sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
		}
		generated.SetPrivateAttr(providerImportsKey, input)
		merger.MergeFile(file, nil, []*rule.Rule{generated}, merger.PreResolve, jr.lang.Kinds(), nil)
		for _, r := range file.Rules {
			ix.AddRule(c, r, file)
		}
		ix.Finish()
		jr.Resolve(c, ix, nil, generated, input, label.New("", "tests", "consumer"))
		merger.MergeFile(file, nil, []*rule.Rule{generated}, merger.PostResolve, jr.lang.Kinds(), nil)
		if got, want := file.Rules[0].AttrStrings("deps"), []string{"//module:" + name + "-lib"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("deps after %s = %v, want %v", name, got, want)
		}
		if got := file.Rules[0].AttrStrings("runtime_deps"); !reflect.DeepEqual(got, []string{"//runner:library"}) {
			t.Fatalf("runtime_deps = %v, want runner only", got)
		}
	}
}

func TestProductionFriendsDoNotDependOnTheirOwnPublication(t *testing.T) {
	jr, c, pc, _, _ := publicationFriendTest(t, "kt_jvm_library", false)
	r := rule.NewRule("kt_jvm_library", "other")
	r.SetAttr("srcs", []string{"Other.kt"})
	r.SetAttr("associates", []string{":member"})
	jr.setProviderLabelAttr(c, pc, r, "deps", sorted_set.NewSortedSetFn([]label.Label{}, sorted_set.LabelLess), label.New("", "module", "other"), nil)
	if got := r.AttrStrings("deps"); len(got) != 0 {
		t.Fatalf("deps = %v, want no publication cycle", got)
	}
}

func TestPublishedKotlinCompilerIsVisibleToAssociatedTestPackages(t *testing.T) {
	jr, c, _, _, pkg := publicationFriendTest(t, "kt_jvm_library", false)
	test := rule.NewRule("java_test", "test")
	test.SetAttr("srcs", []string{"Test.kt"})
	test.SetPrivateAttr(packagesKey, []types.ResolvableJavaPackage{*types.NewResolvableJavaPackage(pkg, true, true)})
	jr.Imports(c, test, rule.EmptyFile("tests/BUILD.bazel", "tests"))
	jr.components = nil
	jr.ensureProviders(c)
	visibility := jr.providerVisibility(label.New("", "module", "member"))
	if visibility == nil || !visibility.Contains(label.New("", "tests", "__pkg__")) {
		t.Fatal("test package cannot access its Kotlin associate")
	}
}

func TestPublishedKotlinCompilerIsVisibleToTestSuitesWithoutHelpers(t *testing.T) {
	jr, c, _, _, pkg := publicationFriendTest(t, "kt_jvm_library", false)
	file := rule.EmptyFile("tests/BUILD.bazel", "tests")
	packages := sorted_set.NewSortedSetFn([]types.PackageName{pkg}, types.PackageNameLess)
	imports := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
	classes := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
	var result language.GenerateResult
	jr.lang.generateJavaTestSuite(file, "tests", []string{"MemberTest.kt"}, packages, "maven", imports, classes, classes, nil, false, &result)
	jr.Imports(c, result.Gen[0], file)
	jr.components = nil
	jr.ensureProviders(c)
	visibility := jr.providerVisibility(label.New("", "module", "member"))
	if visibility == nil || !visibility.Contains(label.New("", "tests", "__pkg__")) {
		t.Fatal("test suite cannot access its Kotlin associate without helper sources")
	}
}

func TestKotlinTestsResolveJavaProvidersThroughPublication(t *testing.T) {
	for _, named := range []bool{false, true} {
		jr, c, pc, ix, pkg := publicationFriendTest(t, "java_library", false)
		consumer := rule.NewRule("java_test", "consumer")
		consumer.SetAttr("srcs", []string{"Consumer.kt"})
		packages := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
		classes := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
		if named {
			classes.Add(types.NewClassName(pkg, "Member"))
		} else {
			packages.Add(pkg)
		}
		jr.populateAttr(c, pc, consumer, "deps", packages, classes, ix, true,
			label.New("", "tests", "consumer"), sorted_set.NewSortedSetFn([]types.PackageName{pkg}, types.PackageNameLess))
		if got := consumer.AttrStrings("deps"); !reflect.DeepEqual(got, []string{"//module:publication"}) {
			t.Errorf("named=%t: deps = %v, want visible publication", named, got)
		}
	}
}

func TestPublicBoundaryDoesNotOwnSeparatelyPublishedDependency(t *testing.T) {
	l := NewLanguage().(*javaLang)
	mavenResolver, err := maven.NewResolver()
	if err != nil {
		t.Fatal(err)
	}
	l.mavenResolver = mavenResolver
	c := config.New()
	new(resolve.Configurer).RegisterFlags(nil, "fix", c)
	pc := javaconfig.New(".")
	pc.SetResolveToJavaExports(true)
	c.Exts[languageName] = javaconfig.Configs{"": pc, "publication": pc, "member": pc, "external": pc}
	ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return l.Resolver })
	classes := map[string]types.ClassName{
		"member":   types.NewClassName(types.NewPackageName("member"), "Member"),
		"external": types.NewClassName(types.NewPackageName("external"), "External"),
	}
	for _, pkg := range []string{"member", "external"} {
		r := rule.NewRule("java_library", pkg)
		r.SetAttr("srcs", []string{pkg + ".java"})
		class := classes[pkg]
		r.SetPrivateAttr(packagesKey, []types.ResolvableJavaPackage{*types.NewResolvableJavaPackage(class.PackageName(), false, false)})
		r.SetPrivateAttr(classesKey, []types.ClassName{class})
		input := types.ResolveInput{
			PackageNames:         sorted_set.NewSortedSetFn([]types.PackageName{class.PackageName()}, types.PackageNameLess),
			ImportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
		}
		if pkg == "member" {
			r.SetAttr("deps", []string{"//external"})
			input.ImportedPackageNames.Add(types.NewPackageName("external"))
		} else {
			r.SetAttr("tags", []string{"maven_coordinates=example:external:1"})
		}
		f := rule.EmptyFile(filepath.Join(pkg, "BUILD.bazel"), pkg)
		ix.AddRule(c, r, f)
	}
	f, err := rule.LoadData("publication/BUILD.bazel", "publication", []byte(`# keep
java_export(name = "publication", exports = ["//member"])`))
	if err != nil {
		t.Fatal(err)
	}
	l.Fix(c, f)
	ix.AddRule(c, f.Rules[0], f)
	l.DoneGeneratingRules()
	ix.Finish()
	jr := l.Resolver
	jr.ensureProviders(c)
	from := label.New("", "consumer", "consumer")
	for _, pkg := range []string{"member", "external"} {
		want := label.New("", pkg, pkg)
		if pkg == "member" {
			want = label.New("", "publication", "publication")
		}
		got := jr.resolveSinglePackage(c, pc, types.NewPackageName(pkg), ix, from, false, nil, nil)
		if got != want {
			t.Errorf("%s resolves to %s, want %s", pkg, got, want)
		}
	}
	t.Run("public boundary replaces a covered generated dependency", func(t *testing.T) {
		class := classes["member"]
		consumer := rule.NewRule("java_library", "consumer")
		consumer.SetAttr("deps", []string{"//generated:proto", "//member"})
		jr.populateAttr(c, pc, consumer, "deps",
			sorted_set.NewSortedSetFn([]types.PackageName{class.PackageName()}, types.PackageNameLess),
			sorted_set.NewSortedSetFn([]types.ClassName{classes["member"]}, types.ClassNameLess), ix, false, from,
			sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess))
		got := consumer.AttrStrings("deps")
		if len(got) != 2 || got[0] != "//generated:proto" || got[1] != "//publication" {
			t.Fatalf("deps = %v, want generated provider and one public boundary", got)
		}
	})

}

func TestAutomaticFriendsRetainIncompatibleExplicitCompilersAsDependencies(t *testing.T) {
	c := config.New()
	pc := javaconfig.New(".")
	pc.SetModuleGranularity("scc")
	pc.SetKotlinModuleName("logical")
	c.Exts[languageName] = javaconfig.Configs{"module": pc}
	l := NewLanguage().(*javaLang)
	jr := l.Resolver
	f, err := rule.LoadData("module/BUILD.bazel", "module", []byte(`
load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
kt_jvm_library(name = "compatible", srcs = ["Compatible.kt"], module_name = "logical")
kt_jvm_library(name = "other", srcs = ["Other.kt"], module_name = "different")
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range f.Rules {
		l.kotlinLibraries["//module:"+r.Name()] = true
		jr.Imports(c, r, f)
	}
	jr.ensureProviders(c)
	consumer := rule.NewRule("kt_jvm_library", "consumer")
	consumer.SetAttr("srcs", []string{"Consumer.kt"})
	consumer.SetAttr("deps", []string{":compatible", ":other"})
	from := label.New("", "module", "consumer")
	jr.populateAssociatesAttr(c, nil, types.ResolveInput{}, consumer, false, from)
	excludeKotlinAssociatesFromDeps(c, consumer, from)
	if got := consumer.AttrStrings("associates"); len(got) != 1 || got[0] != ":compatible" {
		t.Errorf("associates = %v, want compatible compiler only", got)
	}
	if got := consumer.AttrStrings("deps"); len(got) != 1 || got[0] != ":other" {
		t.Errorf("deps = %v, want incompatible compiler retained", got)
	}
}

func providerProjectionTest(t *testing.T, content string, sources ...compilation.SourceFacts) (*Resolver, *config.Config, *javaconfig.Config, *resolve.RuleIndex) {
	t.Helper()
	c := config.New()
	c.RepoName = "workspace"
	pc := javaconfig.New(".")
	pc.SetResolveToJavaExports(true)
	c.Exts[languageName] = javaconfig.Configs{"module": pc}
	configurer := new(resolve.Configurer)
	configurer.RegisterFlags(nil, "fix", c)
	f, err := rule.LoadData("module/BUILD.bazel", "module", []byte(content))
	if err != nil {
		t.Fatal(err)
	}
	configurer.Configure(c, "module", f)
	l := NewLanguage().(*javaLang)
	for _, source := range sources {
		l.sourceFacts[source.Directory()] = source
	}
	l.mavenResolver, err = maven.NewResolver()
	if err != nil {
		t.Fatal(err)
	}
	ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return l.Resolver })
	for _, r := range f.Rules {
		if r.Kind() == "java_library" {
			pkg := types.NewPackageName(r.Name())
			class := types.NewClassName(pkg, "Type")
			r.SetPrivateAttr(packagesKey, []types.ResolvableJavaPackage{*types.NewResolvableJavaPackage(pkg, false, false)})
			r.SetPrivateAttr(classesKey, []types.ClassName{class})
		}
		ix.AddRule(c, r, f)
	}
	ix.Finish()
	jr := l.Resolver
	jr.ensureProviders(c)
	return jr, c, pc, ix
}

func TestPublicationProjectionPreservesExplicitResolveTargets(t *testing.T) {
	for name, directive := range map[string]string{
		"package":          "# gazelle:resolve java member //module:member",
		"class":            "# gazelle:resolve java member.Type //module:member",
		"repository alias": "# gazelle:resolve java member.Type @workspace//module:member",
	} {
		t.Run(name, func(t *testing.T) {
			jr, c, pc, ix := providerProjectionTest(t, directive+`
java_library(name = "member", srcs = ["Member.java"])
java_library(name = "other", srcs = ["Other.java"])
java_export(name = "publication", exports = [":member", ":other"])
`)
			packages := []types.PackageName{types.NewPackageName("member"), types.NewPackageName("other")}
			classes := []types.ClassName{types.NewClassName(packages[0], "Type"), types.NewClassName(packages[1], "Type")}
			for _, attr := range []string{"deps", "exports"} {
				consumer := rule.NewRule("java_library", "consumer")
				jr.populateAttr(c, pc, consumer, attr,
					sorted_set.NewSortedSetFn(packages, types.PackageNameLess),
					sorted_set.NewSortedSetFn(classes, types.ClassNameLess), ix, false,
					label.New("workspace", "module", "consumer"), nil)
				if got, want := consumer.AttrStrings(attr), []string{":member", ":publication"}; !reflect.DeepEqual(got, want) {
					t.Errorf("%s = %v, want %v", attr, got, want)
				}
			}
		})
	}
}

func TestOrdinaryExportsDoNotChooseMavenProviders(t *testing.T) {
	jr, _, _, _ := providerProjectionTest(t, `
java_export(name = "example_test_support", exports = [":junit"])
java_library(name = "junit", srcs = ["JUnitFixture.kt"], exports = ["@maven//:junit", "@maven//:kotlin"])
`)
	for _, name := range []string{"junit", "kotlin"} {
		owner := label.New("maven", "", name)
		got := jr.tryResolvingToJavaExport([]resolve.FindResult{{Label: owner}}, "workspace", label.New("", "consumer", "consumer"))
		if len(got) != 1 || got[0].Label != owner {
			t.Errorf("%s providers = %v, want original Maven provider", name, got)
		}
	}
}

func TestAPIForwardingOnlyRedirectsOwnedDeclarations(t *testing.T) {
	jr, _, _, _ := providerProjectionTest(t, `
# gazelle:java_forward_api implementation :api
java_export(name = "implementation")
java_export(name = "api", exports = [":member"])
java_library(name = "member", srcs = ["Member.java"], deps = [":bundled"], exports = ["@maven//:junit"])
java_library(name = "bundled", srcs = ["Bundled.java"])
`)
	for _, tc := range []struct {
		owner, from, want label.Label
	}{
		{label.New("", "module", "member"), label.New("", "consumer", "consumer"), label.New("", "module", "implementation")},
		{label.New("", "module", "bundled"), label.New("", "consumer", "consumer"), label.New("", "module", "implementation")},
		{label.New("", "module", "api"), label.New("", "consumer", "consumer"), label.New("", "module", "implementation")},
		{label.New("maven", "", "junit"), label.New("", "consumer", "consumer"), label.New("maven", "", "junit")},
		{label.New("", "module", "member"), label.New("", "module", "implementation"), label.New("", "module", "api")},
		{label.New("", "module", "member"), label.New("", "module", "api"), label.New("", "module", "member")},
	} {
		got := jr.tryResolvingToJavaExport([]resolve.FindResult{{Label: tc.owner}}, "workspace", tc.from)
		if len(got) != 1 || got[0].Label != tc.want {
			t.Errorf("%s from %s providers = %v, want %s", tc.owner, tc.from, got, tc.want)
		}
	}
}

func TestAPIForwardingMaintainsGeneratedExports(t *testing.T) {
	jr, c, _, ix := providerProjectionTest(t, `
# gazelle:java_forward_api module :api
java_export(name = "module")
java_export(name = "api", exports = [":member"])
java_library(name = "member", srcs = ["Member.java"])
`)
	r := jr.providerRules[label.New("", "module", "module")].rule
	empty := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
	classes := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
	jr.Resolve(c, ix, nil, r, types.ResolveInput{
		PackageNames: empty, ImportedPackageNames: empty, ExportedPackageNames: empty,
		ImportedClasses: classes, ExportedClassNames: classes, AnnotationProcessors: classes,
	}, label.New("", "module", "module"))
	if got := r.AttrStrings("exports"); !reflect.DeepEqual(got, []string{":api"}) {
		t.Errorf("exports = %v, want forwarded API", got)
	}
}

func TestAPIForwardingPreservesInternalsWithUnknownJarExclusions(t *testing.T) {
	jr, _, _, _ := providerProjectionTest(t, `
# gazelle:java_forward_api implementation :api
java_export(name = "implementation", exports = [":compiler"], deploy_env = select({"//conditions:default": []}))
java_library(name = "compiler", srcs = ["Implementation.java"], deps = [":api"])
java_export(name = "api", exports = [":member"])
java_library(name = "member", srcs = ["Member.java"])
`)
	got := jr.tryResolvingToJavaExport([]resolve.FindResult{{Label: label.New("", "module", "member")}}, "workspace", label.New("", "module", "compiler"))
	if len(got) != 1 || got[0].Label != label.New("", "module", "api") {
		t.Errorf("compiler dependencies = %v, want API without a publication cycle", got)
	}
}

func TestAPIForwardingDirectivesRejectInvalidDeclarations(t *testing.T) {
	for name, tc := range map[string]struct{ value, want string }{
		"missing provider":              {"publication", "expected an export target name followed by a provider label"},
		"extra argument":                {"publication :api :member", "expected an export target name followed by a provider label"},
		"unknown publication":           {"missing :api", "must name a JVM export"},
		"compiler as publication":       {"member :api", "must name a JVM export"},
		"publication outside this file": {"//other:publication :api", "must name a JVM export"},
		"unknown provider":              {"publication :missing", "unknown JVM provider"},
		"self re-export":                {"publication :publication", "cannot re-export itself"},
		"conflicting publications":      {"other :api", "conflicting API forwarders"},
		"overlapping declarations":      {"other :member", "conflicting API forwarders"},
	} {
		t.Run(name, func(t *testing.T) {
			jr, _, _, _ := providerProjectionTest(t, `
java_export(name = "publication")
java_export(name = "other")
java_export(name = "api", exports = [":member"])
java_library(name = "member", srcs = ["Member.java"])
`)
			file := jr.providerRules[label.New("", "module", "publication")].file
			file.Directives = []rule.Directive{
				{Key: javaconfig.JavaForwardAPI, Value: "publication :api"},
				{Key: javaconfig.JavaForwardAPI, Value: tc.value},
			}
			var labels []label.Label
			for lbl := range jr.providerRules {
				labels = append(labels, lbl)
			}
			edges, err := jr.forwardAPIEdges(labels)
			if err == nil {
				_, err = jr.indexForwardedAPIs(edges)
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("directive error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestGeneratedProvidersFollowProjectJarOwnership(t *testing.T) {
	for name, tc := range map[string]struct {
		publication string
		from        string
		want        string
	}{
		"direct export":     {publication: `java_export(name = "publication", exports = [":generated"])`, want: "publication"},
		"forwarding export": {publication: `java_export(name = "publication", exports = [":forward"])`, want: "publication"},
		"forwarded API": {publication: `
# gazelle:java_forward_api publication :generated
java_export(name = "publication")
`, want: "publication"},
		"separate publication": {publication: `
java_export(name = "publication", exports = [":forward"])
java_export(name = "outer", exports = [":publication"])
`, want: "publication"},
		"shared provider": {publication: `
java_export(name = "publication", exports = [":generated"])
java_export(name = "other", exports = [":generated"])
`, want: "generated"},
		"same publication":    {publication: `java_export(name = "publication", exports = [":forward"])`, from: "forward", want: "generated"},
		"publication itself":  {publication: `java_export(name = "publication", exports = [":forward"])`, from: "publication", want: "generated"},
		"ordinary dependency": {publication: `java_export(name = "publication", srcs = ["Publication.java"], deps = [":generated"])`, want: "publication"},
	} {
		t.Run(name, func(t *testing.T) {
			jr, _, _, _ := providerProjectionTest(t, tc.publication+`
java_library(name = "forward", exports = [":generated"])
java_library(name = "generated")
`)
			from := label.New("workspace", "module", tc.from)
			if tc.from == "" {
				from = label.New("workspace", "consumer", "consumer")
			}
			generated := label.New("", "module", "generated")
			got := jr.tryResolvingToJavaExport([]resolve.FindResult{{Label: generated}}, "workspace", from)
			want := []resolve.FindResult{{Label: label.New("", "module", tc.want)}}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("providers = %v, want %v", got, want)
			}
			if boundary, owned := jr.components.BoundaryForMember(generated); owned {
				t.Errorf("source-free provider acquired containment owner %s", boundary)
			}
		})
	}
}

func TestDirectProvidersRemainAccessibleWhenPublicationIsNotPreferred(t *testing.T) {
	for name, tc := range map[string]struct{ publication, member, other string }{
		"direct Maven dependency":            {member: `tags = ["maven_coordinates=example:member:1"],`},
		"no Maven dependency":                {member: `tags = ["no-maven"],`},
		"compile only dependency":            {member: `tags = ["maven:compile-only"],`},
		"compile only alias":                 {member: `tags = ["maven:compile_only"],`},
		"neverlink dependency":               {member: `neverlink = True,`},
		"deployment environment":             {publication: `deploy_env = [":member"],`},
		"conditional deployment environment": {publication: `deploy_env = select({"//conditions:default": [":member"]}),`},
		"shared bundled provider": {other: `java_library(name = "bridge", srcs = ["Bridge.java"], deps = [":member"])
java_export(name = "secondary", exports = [":bridge"])`},
		"deployment closure": {publication: `deploy_env = [":environment"],`,
			other: `java_library(name = "environment", srcs = ["Environment.java"], deps = [":member"])`},
	} {
		t.Run(name, func(t *testing.T) {
			jr, c, pc, ix := providerProjectionTest(t, fmt.Sprintf(`
java_export(name = "publication", exports = [":member"], %s)
java_library(name = "member", srcs = ["Member.java"], %s)
%s
`, tc.publication, tc.member, tc.other))
			member := label.New("", "module", "member")
			got := jr.tryResolvingToJavaExport([]resolve.FindResult{{Label: member}}, "workspace", label.New("", "consumer", "consumer"))
			if len(got) != 1 || got[0].Label != member {
				t.Errorf("providers = %v, want excluded member %s", got, member)
			}
			c.Exts[languageName].(javaconfig.Configs)["consumer"] = pc
			empty := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
			classes := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
			input := types.ResolveInput{
				PackageNames: empty, ImportedPackageNames: empty, ExportedPackageNames: empty,
				ImportedClasses: classes, ExportedClassNames: classes, AnnotationProcessors: classes,
			}
			memberRule := jr.providerRules[member].rule
			memberRule.SetAttr("visibility", []string{"//module:__pkg__"})
			jr.Resolve(c, ix, nil, memberRule, input, member)
			consumer := rule.NewRule("java_library", "consumer")
			input.ImportedClasses = sorted_set.NewSortedSetFn([]types.ClassName{types.NewClassName(types.NewPackageName("member"), "Type")}, types.ClassNameLess)
			jr.Resolve(c, ix, nil, consumer, input, label.New("", "consumer", "consumer"))
			if got := consumer.AttrStrings("deps"); !reflect.DeepEqual(got, []string{"//module:member"}) {
				t.Errorf("consumer dependencies = %v, want directly selected member", got)
			}
			visibility := memberRule.AttrStrings("visibility")
			if !slices.Contains(visibility, "//:__subpackages__") && !slices.Contains(visibility, "//visibility:public") && !slices.Contains(visibility, "//consumer:__pkg__") {
				t.Errorf("direct provider is inaccessible to its consumer: visibility = %v", visibility)
			}
		})
	}
}

// A library outside a subtree export may depend on one of its members directly,
// so that library's publication also bundles the member. Ownership must still
// win, or the direct dependency spreads to every consumer and persists.
func TestSubtreeMembersResolveToTheirOwnerWhenAnotherPublicationBundlesThem(t *testing.T) {
	c := config.New()
	pc := javaconfig.New(".")
	pc.SetResolveToJavaExports(true)
	pc.SetAdditionalExportKinds([]string{"custom_jvm_library"})
	cfgs := javaconfig.Configs{}
	c.Exts[languageName] = cfgs
	jr := NewLanguage().(*javaLang).Resolver
	for pkg, content := range map[string]string{
		"owner":         `java_export(name = "owner")`,
		"owner/proto":   `custom_jvm_library(name = "member_lib")`,
		"bundler":       `java_export(name = "bundler")`,
		"bundler/proto": `custom_jvm_library(name = "bundling_lib", deps = ["//owner/proto:member_lib"])`,
	} {
		cfgs[pkg] = pc.NewChild()
		f, err := rule.LoadData(pkg+"/BUILD.bazel", pkg, []byte(content))
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(pkg, "/proto") {
			jr.additionalFiles = append(jr.additionalFiles, f)
			jr.configs[pkg] = c
		} else {
			jr.Imports(c, f.Rules[0], f)
		}
	}
	jr.ensureProviders(c)

	member := label.New("", "owner/proto", "member_lib")
	owner := label.New("", "owner", "owner")
	for name, from := range map[string]label.Label{
		"unrelated consumer":          label.New("", "consumer", "consumer"),
		"bundling publication member": label.New("", "bundler/proto", "bundling_lib"),
	} {
		t.Run(name, func(t *testing.T) {
			got := jr.tryResolvingToJavaExport([]resolve.FindResult{{Label: member}}, "", from)
			if want := []resolve.FindResult{{Label: owner}}; !reflect.DeepEqual(got, want) {
				t.Errorf("providers = %v, want %v", got, want)
			}
		})
	}
}

func TestPublicationReachabilityKeepsExportAndContentQueriesIndependent(t *testing.T) {
	for _, first := range []bool{false, true} {
		t.Run(fmt.Sprint(first), func(t *testing.T) {
			jr, _, _, _ := providerProjectionTest(t, `
java_export(name = "publication", exports = [":forward"])
java_library(name = "forward", exports = [":generated"])
java_library(name = "generated", deps = [":transitive"])
java_library(name = "transitive", deps = [":generated"])
`)
			for _, content := range []bool{first, !first} {
				for _, name := range []string{"generated", "transitive"} {
					got := jr.publicationsForProvider(label.New("", "module", name), content)
					var want []label.Label
					if content || name == "generated" {
						want = []label.Label{label.New("", "module", "publication")}
					}
					if !reflect.DeepEqual(got, want) {
						t.Errorf("publications for %s (content=%v) = %v, want %v", name, content, got, want)
					}
				}
			}
		})
	}
}

func TestPublicationReachabilityReusesResultsAcrossDependencyChainQueries(t *testing.T) {
	for _, published := range []bool{false, true} {
		t.Run(fmt.Sprint(published), func(t *testing.T) {
			var content strings.Builder
			if published {
				content.WriteString(`java_export(name = "publication", exports = [":library0"])` + "\n")
			}
			var labels []label.Label
			for i := 0; i < 128; i++ {
				fmt.Fprintf(&content, "java_library(name = %q, deps = [%q])\n", fmt.Sprint("library", i), fmt.Sprint(":library", i+1))
				labels = append(labels, label.New("", "module", fmt.Sprint("library", i)))
			}
			jr, _, _, _ := providerProjectionTest(t, content.String())
			wantCount := 0
			if published {
				wantCount = 1
			}
			for _, lbl := range labels {
				if got := jr.publicationsForProvider(lbl, true); len(got) != wantCount {
					t.Fatalf("publications for %s = %v", lbl, got)
				}
			}
			allocations := testing.AllocsPerRun(1, func() {
				for _, lbl := range labels {
					jr.publicationsForProvider(lbl, true)
				}
			})
			if allocations != 0 {
				t.Errorf("cached dependency chain queries allocated %g times, want no repeated traversal allocations", allocations)
			}
		})
	}
}

func TestTransitivePublicationContentExcludesItsOwnMavenArtifacts(t *testing.T) {
	for name, tc := range map[string]struct {
		content string
		want    []string
	}{
		"dependency": {content: `java_library(name = "member", srcs = ["Member.java"], deps = [":transitive"])
java_library(name = "transitive", srcs = ["Transitive.java"])`, want: []string{"published"}},
		"runtime dependency": {content: `java_library(name = "member", srcs = ["Member.java"], runtime_deps = [":transitive"])
java_library(name = "transitive", srcs = ["Transitive.java"])`, want: []string{"published"}},
		"separately tagged dependency": {content: `java_library(name = "member", srcs = ["Member.java"], deps = [":transitive"])
java_library(name = "transitive", srcs = ["Transitive.java"], tags = ["maven_coordinates=example:separate:1"])`},
		"stopped dependency": {content: `java_library(name = "member", srcs = ["Member.java"], deps = [":transitive"])
java_library(name = "transitive", srcs = ["Transitive.java"], tags = ["no-maven"])`},
		"shared dependency excluded by published closure": {content: `java_library(name = "member", srcs = ["Member.java"], deps = [":transitive", ":separate"])
java_library(name = "separate", srcs = ["Separate.java"], deps = [":transitive"], tags = ["maven_coordinates=example:separate:1"])
java_library(name = "transitive", srcs = ["Transitive.java"])`},
		"neverlink closure does not remove shared content": {content: `java_library(name = "member", srcs = ["Member.java"], deps = [":transitive", ":compile_only"])
java_library(name = "compile_only", srcs = ["CompileOnly.java"], deps = [":transitive"], neverlink = True)
java_library(name = "transitive", srcs = ["Transitive.java"])`, want: []string{"published"}},
		"published closure stops at neverlink": {content: `java_library(name = "member", srcs = ["Member.java"], deps = [":transitive", ":separate"])
java_library(name = "separate", srcs = ["Separate.java"], deps = [":compile_only"], tags = ["maven_coordinates=example:separate:1"])
java_library(name = "compile_only", srcs = ["CompileOnly.java"], deps = [":transitive"], neverlink = True)
java_library(name = "transitive", srcs = ["Transitive.java"])`, want: []string{"published"}},
		"separate publication": {content: `java_library(name = "member", srcs = ["Member.java"], deps = [":transitive"])
java_export(name = "transitive", srcs = ["Transitive.java"], maven_coordinates = "example:separate:1")`, want: []string{"separate"}},
		"shared transitive content": {content: `java_library(name = "member", srcs = ["Member.java"], deps = [":transitive"])
java_library(name = "transitive", srcs = ["Transitive.java"])
java_export(name = "other", exports = [":member"], maven_coordinates = "example:shared:1")`, want: []string{"published", "shared"}},
	} {
		t.Run(name, func(t *testing.T) {
			jr, _, pc, _ := providerProjectionTest(t, tc.content+`
java_export(name = "publication", exports = [":member"], maven_coordinates = "example:published:1")
`)
			pc.SetMavenRepositoryName("dependencies")
			pc.AddExcludedArtifact("@dependencies//:existing")
			transitive := label.New("", "module", "transitive")
			got := jr.configWithoutPublishedArtifact(pc, transitive).ExcludedArtifacts()
			want := map[string]struct{}{"@dependencies//:existing": {}}
			for _, artifact := range tc.want {
				want[maven.LabelFromArtifact("dependencies", "example:"+artifact).String()] = struct{}{}
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("excluded artefacts = %v, want %v", got, want)
			}
			wantProvider := transitive
			if len(tc.want) == 1 && tc.want[0] == "published" {
				wantProvider = label.New("", "module", "publication")
			}
			projected := jr.tryResolvingToJavaExport([]resolve.FindResult{{Label: transitive}}, "workspace", label.New("", "consumer", "consumer"))
			if len(projected) != 1 || projected[0].Label != wantProvider {
				t.Errorf("provider = %v, want %s", projected, wantProvider)
			}
			if len(pc.ExcludedArtifacts()) != 1 {
				t.Error("publication exclusions leaked into the package configuration")
			}
			if boundary, owned := jr.components.BoundaryForMember(transitive); owned {
				t.Errorf("transitive dependency acquired containment owner %s", boundary)
			}
		})
	}
}

func exactPublicationTest(t *testing.T, kind, publications, directive string, deps []string, projection bool) (*Resolver, *config.Config, *javaconfig.Config, *resolve.RuleIndex, *rule.Rule, types.ResolveInput) {
	t.Helper()
	c := config.New()
	c.RepoName = "workspace"
	pc := javaconfig.New(".")
	pc.SetResolveToJavaExports(projection)
	c.Exts[languageName] = javaconfig.Configs{"module": pc, "consumer": pc}
	configurer := new(resolve.Configurer)
	configurer.RegisterFlags(nil, "fix", c)
	extension := "java"
	if kind == "kt_jvm_library" {
		extension = "kt"
	}
	f, err := rule.LoadData("module/BUILD.bazel", "module", []byte(fmt.Sprintf(`
load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
load("@rules_jvm_external//:defs.bzl", "java_export")
%s(name = "one", srcs = ["One.%s"])
%s(name = "two", srcs = ["Two.%s"])
%s
`, kind, extension, kind, extension, publications)))
	if err != nil {
		t.Fatal(err)
	}
	l := NewLanguage().(*javaLang)
	l.mavenResolver, err = maven.NewResolver()
	if err != nil {
		t.Fatal(err)
	}
	jr := l.Resolver
	ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return jr })
	class := types.NewClassName(types.NewPackageName("p"), "Shared")
	for _, r := range f.Rules {
		if r.Name() == "one" || r.Name() == "two" {
			r.SetPrivateAttr(classesKey, []types.ClassName{class})
			l.kotlinLibraries["//module:"+r.Name()] = kind == "kt_jvm_library"
		}
		ix.AddRule(c, r, f)
	}
	consumerFile, err := rule.LoadData("consumer/BUILD.bazel", "consumer", []byte(directive+`
java_library(name = "consumer", srcs = ["Consumer.java"])`))
	if err != nil {
		t.Fatal(err)
	}
	configurer.Configure(c, "consumer", consumerFile)
	consumer := consumerFile.Rules[0]
	consumer.SetAttr("deps", deps)
	input := types.ResolveInput{
		PackageNames:         sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
		ImportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
		ExportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
		ExportedClassNames:   sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
		ImportedClasses:      sorted_set.NewSortedSetFn([]types.ClassName{class}, types.ClassNameLess),
	}
	consumer.SetPrivateAttr(providerImportsKey, input)
	ix.AddRule(c, consumer, consumerFile)
	ix.Finish()
	jr.ensureProviders(c)
	return jr, c, pc, ix, consumer, input
}

func TestExactProviderPreferencesRecognisePublicationWithoutMergingOwners(t *testing.T) {
	for name, tc := range map[string]struct {
		deps              []string
		publication       string
		kind              string
		disableProjection bool
		want              string
	}{
		"one publication":                    {deps: []string{"//module:published_one"}, want: "one"},
		"one source library":                 {deps: []string{"//module:published_one-lib"}, want: "one"},
		"repository alias":                   {deps: []string{"@workspace//module:published_one"}, want: "one"},
		"direct compiler":                    {deps: []string{"//module:one"}, want: "one"},
		"compiler and its publication":       {deps: []string{"//module:one", "//module:published_one"}, want: "one"},
		"no preference":                      {},
		"both publications":                  {deps: []string{"//module:published_one", "//module:published_two"}},
		"compiler and competing publication": {deps: []string{"//module:two", "//module:published_one"}},
		"publication exposes both":           {deps: []string{"//module:shared"}, publication: `java_export(name = "shared", exports = [":one", ":two"])`},
		"bundled transitive dependency": {deps: []string{"//module:shared"}, publication: `java_library(name = "bridge", srcs = ["Bridge.java"], deps = [":one"])
java_export(name = "shared", exports = [":bridge"])`, want: "one"},
		"projection disabled":      {deps: []string{"//module:published_one"}, disableProjection: true},
		"Kotlin compiler identity": {deps: []string{"//module:published_one"}, kind: "kt_jvm_library", want: "one"},
	} {
		t.Run(name, func(t *testing.T) {
			kind := tc.kind
			if kind == "" {
				kind = "java_library"
			}
			publications := tc.publication
			if publications == "" {
				publications = `java_export(name = "published_one", exports = [":one"])
java_export(name = "published_two", exports = [":two"])`
			}
			jr, c, pc, ix, consumer, input := exactPublicationTest(t, kind, publications, "", tc.deps, !tc.disableProjection)
			from := label.New("workspace", "consumer", "consumer")
			preferences := collectExistingLabelPreferences(consumer, "deps", c.RepoName, from)
			selected, err := jr.selectProviderImport(c, pc, input.ImportedClasses.SortedSlice()[0], ix, from, false, false, preferences)
			if tc.want == "" {
				if err == nil {
					t.Fatalf("selected %v, want ambiguous source owners", selected.Owner.Label)
				}
			} else if err != nil || selected.Owner.Label != label.New("", "module", tc.want) {
				t.Fatalf("selected %v, %v; want exact compiler %s", selected.Owner.Label, err, tc.want)
			}
		})
	}
}

func TestExactPublicationPreferenceAgreesInPreflightAndResolve(t *testing.T) {
	for name, tc := range map[string]struct {
		directive string
		ambiguous bool
	}{
		"existing publication": {},
		"class override":       {directive: "# gazelle:resolve java p.Shared //module:two"},
		"package override":     {directive: "# gazelle:resolve java p //module:two"},
		"both publications":    {ambiguous: true},
	} {
		for _, preflight := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/preflight=%t", name, preflight), func(t *testing.T) {
				deps := []string{"//module:published_one"}
				if tc.ambiguous {
					deps = append(deps, "//module:published_two")
				}
				jr, c, _, ix, consumer, input := exactPublicationTest(t, "java_library", `
java_export(name = "published_one", exports = [":one"])
java_export(name = "published_two", exports = [":two"])
`, tc.directive, deps, true)
				var logs bytes.Buffer
				jr.lang.logger = zerolog.New(&logs)
				fatal := false
				jr.lang.fatalHook = func() { fatal = true }
				t.Cleanup(func() { jr.lang.fatalHook = nil })
				jr.preflightDone = !preflight
				jr.Resolve(c, ix, nil, consumer, input, label.New("", "consumer", "consumer"))
				if jr.lang.hasHadErrors != tc.ambiguous || fatal != (preflight && tc.ambiguous) {
					t.Fatalf("resolution errors=%t, fatal=%t, want ambiguous=%t: %s", jr.lang.hasHadErrors, fatal, tc.ambiguous, logs.String())
				}
				if tc.ambiguous {
					return
				}
				want := []string{"//module:published_one"}
				if tc.directive != "" {
					want = append(want, "//module:two")
				}
				if got := consumer.AttrStrings("deps"); !reflect.DeepEqual(got, want) {
					t.Fatalf("deps = %v, want %v", got, want)
				}
			})
		}
	}
}

func TestGeneratedProviderPreferencesAgreeAcrossMergeAndResolution(t *testing.T) {
	for name, tc := range map[string]struct {
		retained          []string
		planned           []string
		directive         string
		want              string
		extra             string
		ambiguous         bool
		disableProjection bool
		suite             bool
		kept              bool
		attr              string
		ownerKind         string
	}{
		"mapped test suite retains publication":        {retained: []string{"//module:published_one"}, suite: true, want: "published_one"},
		"whole rule keep retains original ownership":   {retained: []string{"//module:published_one"}, planned: []string{"//module:two"}, kept: true, want: "published_one", extra: "two"},
		"stale deps are not copied":                    {retained: []string{"//module:published_one", "//module:legacy"}, want: "published_one"},
		"retained export publication":                  {retained: []string{"//module:published_one"}, attr: "exports", want: "published_one"},
		"planned owner replaces stale export":          {retained: []string{"//module:published_one"}, planned: []string{"//module:two"}, attr: "exports", want: "published_two"},
		"unrelated plan retains export preference":     {retained: []string{"//module:published_one"}, planned: []string{"//module:unrelated"}, attr: "exports", want: "published_one"},
		"Kotlin planned compiler identity":             {retained: []string{"//module:published_one"}, planned: []string{"//module:two"}, ownerKind: "kt_jvm_library", want: "published_two"},
		"current repository labels":                    {retained: []string{"@workspace//module:published_one"}, planned: []string{"@workspace//module:two"}, want: "published_two"},
		"retained publication":                         {retained: []string{"//module:published_one"}, want: "published_one"},
		"planned owner with absent deps":               {planned: []string{"//module:two"}, want: "published_two"},
		"planned owner with empty deps":                {retained: []string{}, planned: []string{"//module:two"}, want: "published_two"},
		"planned owner replaces stale publication":     {retained: []string{"//module:published_one"}, planned: []string{"//module:two"}, want: "published_two"},
		"unrelated planned dependency":                 {retained: []string{"//module:published_one"}, planned: []string{"//module:unrelated"}, want: "published_one", extra: "unrelated"},
		"two planned owners":                           {retained: []string{"//module:published_one"}, planned: []string{"//module:one", "//module:two"}, ambiguous: true},
		"two retained owners":                          {retained: []string{"//module:published_one", "//module:published_two"}, ambiguous: true},
		"compiler and competing publication":           {retained: []string{"//module:two", "//module:published_one"}, ambiguous: true},
		"shared publication":                           {retained: []string{"//module:shared"}, ambiguous: true},
		"class override":                               {retained: []string{"//module:published_one"}, planned: []string{"//module:one"}, directive: "# gazelle:resolve java p.Shared //module:two", want: "two", extra: "one"},
		"package override":                             {retained: []string{"//module:published_one"}, planned: []string{"//module:one"}, directive: "# gazelle:resolve java p //module:two", want: "two", extra: "one"},
		"projection disabled retains compiler":         {retained: []string{"//module:one"}, disableProjection: true, want: "one"},
		"projection disabled rejects publication hint": {retained: []string{"//module:published_one"}, disableProjection: true, ambiguous: true},
		"projection disabled planned owner":            {retained: []string{"//module:published_one"}, planned: []string{"//module:two"}, disableProjection: true, want: "two"},
	} {
		for _, repo := range []string{"", "workspace"} {
			for _, preflight := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/repo=%s/preflight=%t", name, repo, preflight), func(t *testing.T) {
					publications := `java_export(name = "published_one", exports = [":one"])
java_export(name = "published_two", exports = [":two"])`
					if name == "shared publication" {
						publications = `java_export(name = "shared", exports = [":one", ":two"])`
					}
					kind := tc.ownerKind
					if kind == "" {
						kind = "java_library"
					}
					jr, c, pc, ix, retained, input := exactPublicationTest(t, kind, publications, tc.directive, tc.retained, !tc.disableProjection)
					if tc.retained == nil {
						retained.DelAttr("deps")
					}
					attr := tc.attr
					if attr == "" {
						attr = "deps"
					}
					if attr == "exports" {
						retained.DelAttr("deps")
						retained.SetAttr("exports", tc.retained)
						input.ExportedClassNames = input.ImportedClasses
						input.ImportedClasses = sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
					}
					if tc.kept {
						retained.AddComment("# keep")
						retained.SetPrivateAttr(providerImportsKey, nil)
					}
					file := jr.providerRules[label.New("", "consumer", "consumer")].file
					res := language.GenerateResult{}
					jr.lang.generateJavaLibrary(generateJavaLibraryArgs{
						File: file, Kinds: classifierFor(c), Rel: "consumer", LibraryKind: "java_library",
						Name: "consumer", Config: pc, Result: &res, Srcs: []string{"consumer/Consumer.java"},
						Packages: input.PackageNames, Imports: input.ImportedPackageNames, ImportedClasses: input.ImportedClasses,
						Exports: input.ExportedPackageNames, ExternalExportedClasses: input.ExportedClassNames, Dependencies: tc.planned,
					})
					mergeKinds := jr.lang.Kinds()
					if tc.suite {
						res = language.GenerateResult{}
						jr.lang.generateJavaTestSuite(file, "consumer", []string{"ConsumerTest.java"}, input.PackageNames, "maven", input.ImportedPackageNames, input.ImportedClasses, nil, nil, false, &res)
						c.KindMap = map[string]config.MappedKind{"java_test_suite": {FromKind: "java_test_suite", KindName: "custom_test_suite"}}
						retained.SetKind("custom_test_suite")
						res.Gen[0].SetKind("custom_test_suite")
						mergeKinds["custom_test_suite"] = mergeKinds["java_test_suite"]
					}
					generated := res.Gen[0]
					generated.SetPrivateAttr(providerImportsKey, input)
					merger.MergeFile(file, nil, res.Gen, merger.PreResolve, mergeKinds, nil)
					if generated == retained {
						t.Fatal("test requires distinct indexed and generated rules")
					}
					jr.recordProviderRule(c, retained, file)
					jr.components = nil
					var logs bytes.Buffer
					jr.lang.logger = zerolog.New(&logs)
					fatal := false
					jr.lang.fatalHook = func() { fatal = true }
					t.Cleanup(func() { jr.lang.fatalHook = nil })
					jr.preflightDone = !preflight
					jr.Resolve(c, ix, nil, generated, input, label.New(repo, "consumer", "consumer"))
					if jr.lang.hasHadErrors != tc.ambiguous || fatal != (preflight && tc.ambiguous) {
						t.Fatalf("errors=%t fatal=%t, want ambiguity=%t: %s", jr.lang.hasHadErrors, fatal, tc.ambiguous, logs.String())
					}
					if !tc.ambiguous {
						if tc.directive == "" {
							from := label.New(repo, "consumer", "consumer")
							preferences := jr.providerLabelPreferences(generated, attr, c.RepoName, from)
							selected, err := jr.selectProviderImport(c, pc, types.NewClassName(types.NewPackageName("p"), "Shared"), ix, from, tc.suite, false, preferences)
							if want := label.New("", "module", strings.TrimPrefix(tc.want, "published_")); err != nil || selected.Owner.Label != want {
								t.Fatalf("raw owner = %v, %v; want %v", selected.Owner.Label, err, want)
							}
						}
						want := []string{"//module:" + tc.want}
						if tc.extra != "" {
							want = append(want, "//module:"+tc.extra)
							slices.Sort(want)
						}
						if got := generated.AttrStrings(attr); !reflect.DeepEqual(got, want) {
							t.Fatalf("generated %s = %v, want %v", attr, got, want)
						}
					}
					if tc.kept {
						merger.MergeFile(file, nil, res.Gen, merger.PostResolve, mergeKinds, nil)
						if got := retained.AttrStrings("deps"); !reflect.DeepEqual(got, tc.retained) {
							t.Fatalf("kept deps = %v, want %v", got, tc.retained)
						}
					}
				})
			}
		}
	}
}

func TestDuplicateSourceProvidersRequireResolutionRegardlessOfVisibility(t *testing.T) {
	for _, packageDefault := range []bool{false, true} {
		for _, directive := range []string{"", "# gazelle:resolve java p.Shared //module:two", "# gazelle:resolve java p //module:two"} {
			t.Run(fmt.Sprintf("package_default=%t/directive=%s", packageDefault, directive), func(t *testing.T) {
				jr, c, pc, ix, consumer, input := exactPublicationTest(t, "java_library", "", directive, nil, false)
				one := label.New("", "module", "one")
				two := label.New("", "module", "two")
				from := label.New("", "consumer", "consumer")
				jr.providerRules[one].rule.SetAttr("visibility", []string{"//consumer:__pkg__"})
				if packageDefault {
					file := jr.providerRules[two].file
					defaults, err := rule.LoadData(file.Path, file.Pkg, []byte(`package(default_visibility = ["//other:__pkg__"])`))
					if err != nil {
						t.Fatal(err)
					}
					file.Rules = append(defaults.Rules, file.Rules...)
				} else {
					jr.providerRules[two].rule.SetAttr("visibility", []string{"//other:__pkg__"})
				}

				class := types.NewClassName(types.NewPackageName("p"), "Shared")
				if directive == "" {
					if selected, err := jr.selectProviderImport(c, pc, class, ix, from, false, false, nil); err == nil {
						t.Errorf("selected %s, want ambiguous source owners", selected.Owner.Label)
					}
				}
				facts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
					Directory: "consumer", SourceSet: productionSourceSet, Files: []string{"consumer/Consumer.java"},
					PackageName: types.NewPackageName("consumer"), ImportedClasses: []types.ClassName{class},
				})
				if err != nil {
					t.Fatal(err)
				}
				record := jr.providerRules[from]
				record.facts.sources = []compilation.SourceFacts{facts}
				var wantInferred []label.Label
				if directive != "" {
					wantInferred = []label.Label{two}
				}
				if inferred := jr.inferProviderDependencies(jr.components.Registry(), from, record); !slices.Equal(inferred, wantInferred) {
					t.Errorf("inferred dependencies = %v, want %v", inferred, wantInferred)
				}

				var logs bytes.Buffer
				jr.lang.logger = zerolog.New(&logs)
				fatal := false
				jr.lang.fatalHook = func() { fatal = true }
				t.Cleanup(func() { jr.lang.fatalHook = nil })
				jr.preflightDone = false
				jr.Resolve(c, ix, nil, consumer, input, from)
				ambiguous := directive == ""
				if fatal != ambiguous || jr.lang.hasHadErrors != ambiguous {
					t.Fatalf("preflight fatal=%t, Resolve errors=%t, want ambiguity=%t: %s", fatal, jr.lang.hasHadErrors, ambiguous, logs.String())
				}
				if !ambiguous {
					if got := consumer.AttrStrings("deps"); !reflect.DeepEqual(got, []string{"//module:two"}) {
						t.Fatalf("deps = %v, want the resolve directive's owner", got)
					}
				}
			})
		}
	}
}

func TestKotlinExportCompileDepsRequireDirectSources(t *testing.T) {
	for name, tc := range map[string]struct {
		ruleContent string
		wantDeps    []string
	}{
		"kept source-less kt_jvm_export without srcs": {
			ruleContent: "# keep\nkt_jvm_export(name = \"target\", maven_coordinates = \"example:target:1\", exports = [\":member\"])",
		},
		"kept source-less kt_jvm_export with empty srcs": {
			ruleContent: "# keep\nkt_jvm_export(name = \"target\", srcs = [], maven_coordinates = \"example:target:1\", exports = [\":member\"])",
		},
		"source-bearing kt_jvm_export": {
			ruleContent: `kt_jvm_export(name = "target", srcs = ["Main.kt"], maven_coordinates = "example:target:1", exports = [":member"])`,
			wantDeps:    []string{":member"},
		},
		"kt_jvm_library with exports": {
			ruleContent: `kt_jvm_library(name = "target", srcs = ["Main.kt"], exports = [":member"])`,
			wantDeps:    []string{":member"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			jr, c, _, ix := providerProjectionTest(t, `
load("@rules_jvm_external//:kt_defs.bzl", "kt_jvm_export")
load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
java_library(name = "member", srcs = ["Member.java"])
`+tc.ruleContent+"\n")
			from := label.New("", "module", "target")
			record := jr.providerRules[from]
			empty := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
			classes := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
			jr.Resolve(c, ix, nil, record.rule, types.ResolveInput{
				PackageNames: empty, ImportedPackageNames: empty, ExportedPackageNames: empty,
				ImportedClasses: classes, ExportedClassNames: classes, AnnotationProcessors: classes,
			}, from)
			if got := record.rule.AttrStrings("exports"); !slices.Equal(got, []string{":member"}) {
				t.Fatalf("exports = %v, want [:member]", got)
			}
			if got := record.rule.AttrStrings("deps"); !slices.Equal(got, tc.wantDeps) {
				t.Fatalf("deps = %v, want %v", got, tc.wantDeps)
			}
		})
	}
}

func TestKotlinModuleUnifiedAssociates(t *testing.T) {
	t.Run("out-of-package scc test associates all imported sibling main units", func(t *testing.T) {
		const mainPkg = "mod/src/main/kotlin/com/example"
		const testPkg = "mod/src/test/kotlin/com/example/other"

		c := config.New()
		c.RepoName = "workspace"
		new(resolve.Configurer).RegisterFlags(nil, "fix", c)
		mainCfg := javaconfig.New(".")
		mainCfg.SetSourcesetRoot("mod/src/main")
		if err := mainCfg.SetModuleGranularity("scc"); err != nil {
			t.Fatal(err)
		}
		testCfg := javaconfig.New(".")
		testCfg.SetSourcesetRoot("mod/src/test")
		if err := testCfg.SetModuleGranularity("scc"); err != nil {
			t.Fatal(err)
		}
		configs := javaconfig.Configs{mainPkg: mainCfg, testPkg: testCfg}
		c.Exts[languageName] = configs

		l := NewLanguage().(*javaLang)
		ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return l.Resolver })
		mainBuild := `load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
kt_jvm_library(name = "helper", srcs = ["Helper.kt"], module_name = "mod_src_main_kotlin_com_example") # gazelle:generated module_name
kt_jvm_library(name = "client", srcs = ["Client.kt"], associates = [":helper"])
`
		f, err := rule.LoadData(mainPkg+"/BUILD.bazel", mainPkg, []byte(mainBuild))
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range f.Rules {
			l.kotlinLibraries["//"+mainPkg+":"+r.Name()] = true
			ix.AddRule(c, r, f)
		}
		ix.Finish()

		jr := l.Resolver
		jr.ensureProviders(c)

		consumer := rule.NewRule("java_test_suite", "other")
		consumer.SetAttr("srcs", []string{"OtherTest.kt"})
		consumer.SetAttr("deps", []string{"//" + mainPkg + ":client", "//" + mainPkg + ":helper"})
		from := label.New(c.RepoName, testPkg, "other")
		input := types.ResolveInput{PackageNames: sorted_set.NewSortedSetFn([]types.PackageName{types.NewPackageName("com.example.other")}, types.PackageNameLess)}
		jr.populateAssociatesAttr(c, ix, input, consumer, true, from)
		excludeKotlinAssociatesFromDeps(c, consumer, from)

		want := []string{"//" + mainPkg + ":client", "//" + mainPkg + ":helper"}
		if got := consumer.AttrStrings("associates"); !slices.Equal(got, want) {
			t.Errorf("associates = %v, want %v", got, want)
		}
		if got := consumer.AttrStrings("deps"); len(got) != 0 {
			t.Errorf("deps = %v, want empty", got)
		}
	})

	t.Run("custom_test_suite explicit kotlin_associates prevents conflicting inferred associates and deduplicates deps", func(t *testing.T) {
		const mainPkg = "mod/src/main/kotlin/com/example"
		const otherPkg = "other/src/main/kotlin/com/other"
		const testPkg = "mod/src/test/kotlin/com/example"

		c := config.New()
		c.RepoName = "workspace"
		new(resolve.Configurer).RegisterFlags(nil, "fix", c)
		mainCfg := javaconfig.New(".")
		mainCfg.SetSourcesetRoot("mod/src/main")
		otherCfg := javaconfig.New(".")
		otherCfg.SetSourcesetRoot("other/src/main")
		testCfg := javaconfig.New(".")
		testCfg.SetSourcesetRoot("mod/src/test")
		configs := javaconfig.Configs{mainPkg: mainCfg, otherPkg: otherCfg, testPkg: testCfg}
		c.Exts[languageName] = configs

		l := NewLanguage().(*javaLang)
		ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return l.Resolver })
		pkg := types.NewPackageName("com.example")

		mainFile, err := rule.LoadData(mainPkg+"/BUILD.bazel", mainPkg, []byte(`load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
kt_jvm_library(name = "library", srcs = ["Main.kt"], module_name = "mod-main")
`))
		if err != nil {
			t.Fatal(err)
		}
		mainFile.Rules[0].SetPrivateAttr(packagesKey, []types.ResolvableJavaPackage{*types.NewResolvableJavaPackage(pkg, false, false)})
		l.kotlinLibraries["//"+mainPkg+":library"] = true
		ix.AddRule(c, mainFile.Rules[0], mainFile)

		otherFile, err := rule.LoadData(otherPkg+"/BUILD.bazel", otherPkg, []byte(`load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
kt_jvm_library(name = "other_lib", srcs = ["Other.kt"], module_name = "other-mod")
`))
		if err != nil {
			t.Fatal(err)
		}
		l.kotlinLibraries["//"+otherPkg+":other_lib"] = true
		ix.AddRule(c, otherFile.Rules[0], otherFile)
		ix.Finish()

		jr := l.Resolver
		jr.ensureProviders(c)

		consumer := rule.NewRule("java_test_suite", "example")
		consumer.SetAttr("srcs", []string{"ExampleTest.kt"})
		consumer.SetAttr("kotlin_associates", []string{"//" + otherPkg + ":other_lib"})
		consumer.SetAttr("deps", []string{"//" + mainPkg + ":library", "//" + otherPkg + ":other_lib"})
		from := label.New(c.RepoName, testPkg, "example")
		input := types.ResolveInput{PackageNames: sorted_set.NewSortedSetFn([]types.PackageName{pkg}, types.PackageNameLess)}
		jr.populateAssociatesAttr(c, ix, input, consumer, true, from)
		excludeKotlinAssociatesFromDeps(c, consumer, from)

		if got := consumer.AttrStrings("associates"); len(got) != 0 {
			t.Errorf("associates = %v, want empty (conflicts with kotlin_associates)", got)
		}
		if got, want := consumer.AttrStrings("deps"), []string{"//" + mainPkg + ":library"}; !slices.Equal(got, want) {
			t.Errorf("deps = %v, want %v (kotlin_associates stripped)", got, want)
		}
		if got := consumer.AttrString("module_name"); got != "" {
			t.Errorf("module_name = %q, want empty when kotlin_associates is set", got)
		}
	})

	t.Run("src/testFixtures with testonly=False is recognised by source-set role", func(t *testing.T) {
		const mainPkg = "mod/src/main/kotlin/com/example"
		const fixturesPkg = "mod/src/testFixtures/kotlin/com/example"

		c := config.New()
		c.RepoName = "workspace"
		new(resolve.Configurer).RegisterFlags(nil, "fix", c)
		mainCfg := javaconfig.New(".")
		mainCfg.SetSourcesetRoot("mod/src/main")
		fixturesCfg := javaconfig.New(".")
		fixturesCfg.SetSourcesetRoot("mod/src/testFixtures")
		configs := javaconfig.Configs{mainPkg: mainCfg, fixturesPkg: fixturesCfg}
		c.Exts[languageName] = configs

		l := NewLanguage().(*javaLang)
		ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return l.Resolver })
		pkg := types.NewPackageName("com.example")

		mainFile, err := rule.LoadData(mainPkg+"/BUILD.bazel", mainPkg, []byte(`load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
kt_jvm_library(name = "library", srcs = ["Main.kt"])
`))
		if err != nil {
			t.Fatal(err)
		}
		mainFile.Rules[0].SetPrivateAttr(packagesKey, []types.ResolvableJavaPackage{*types.NewResolvableJavaPackage(pkg, false, false)})
		l.kotlinLibraries["//"+mainPkg+":library"] = true
		ix.AddRule(c, mainFile.Rules[0], mainFile)
		ix.Finish()

		jr := l.Resolver
		jr.ensureProviders(c)

		consumer := rule.NewRule("kt_jvm_library", "fixtures")
		consumer.SetAttr("srcs", []string{"Fixture.kt"})
		consumer.SetAttr("deps", []string{"//" + mainPkg + ":library"})
		from := label.New(c.RepoName, fixturesPkg, "fixtures")
		input := types.ResolveInput{PackageNames: sorted_set.NewSortedSetFn([]types.PackageName{pkg}, types.PackageNameLess)}
		// isTestRule is false because testonly = False (# gazelle:java_testonly false).
		jr.populateAssociatesAttr(c, ix, input, consumer, false, from)
		excludeKotlinAssociatesFromDeps(c, consumer, from)

		if got, want := consumer.AttrStrings("associates"), []string{"//" + mainPkg + ":library"}; !slices.Equal(got, want) {
			t.Errorf("associates = %v, want %v", got, want)
		}
		if got := consumer.AttrStrings("deps"); len(got) != 0 {
			t.Errorf("deps = %v, want empty", got)
		}
	})

	t.Run("mutual exclusion between module_name and associates", func(t *testing.T) {
		const pkgDir = "mod/src/main/kotlin/com/example"

		c := config.New()
		c.RepoName = "workspace"
		new(resolve.Configurer).RegisterFlags(nil, "fix", c)
		pc := javaconfig.New(".")
		if err := pc.SetModuleGranularity("scc"); err != nil {
			t.Fatal(err)
		}
		c.Exts[languageName] = javaconfig.Configs{pkgDir: pc}

		l := NewLanguage().(*javaLang)
		ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return l.Resolver })
		f, err := rule.LoadData(pkgDir+"/BUILD.bazel", pkgDir, []byte(`load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
kt_jvm_library(name = "leaf", srcs = ["Leaf.kt"])
kt_jvm_library(name = "nonleaf", srcs = ["NonLeaf.kt"], deps = [":leaf"])
`))
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range f.Rules {
			l.kotlinLibraries["//"+pkgDir+":"+r.Name()] = true
			ix.AddRule(c, r, f)
		}
		ix.Finish()

		jr := l.Resolver
		jr.ensureProviders(c)

		leaf := f.Rules[0]
		jr.populateAssociatesAttr(c, ix, types.ResolveInput{}, leaf, false, label.New(c.RepoName, pkgDir, "leaf"))
		if got := leaf.AttrString("module_name"); got == "" {
			t.Errorf("leaf module_name = %q, want generated module_name", got)
		}
		if got := leaf.AttrStrings("associates"); len(got) != 0 {
			t.Errorf("leaf associates = %v, want empty", got)
		}

		nonleaf := f.Rules[1]
		setGeneratedModuleName(nonleaf, nil, "stale_mod")
		jr.populateAssociatesAttr(c, ix, types.ResolveInput{}, nonleaf, false, label.New(c.RepoName, pkgDir, "nonleaf"))
		excludeKotlinAssociatesFromDeps(c, nonleaf, label.New(c.RepoName, pkgDir, "nonleaf"))
		if got, want := nonleaf.AttrStrings("associates"), []string{":leaf"}; !slices.Equal(got, want) {
			t.Errorf("nonleaf associates = %v, want %v", got, want)
		}
		if got := nonleaf.AttrString("module_name"); got != "" {
			t.Errorf("nonleaf module_name = %q, want empty when associates is set", got)
		}
	})

	t.Run("dep-derived friend is preserved when index has a conflicting candidate", func(t *testing.T) {
		const pkgDir = "mod"
		const otherPkgDir = "other"

		c := config.New()
		c.RepoName = "workspace"
		new(resolve.Configurer).RegisterFlags(nil, "fix", c)
		pc := javaconfig.New(".")
		if err := pc.SetModuleGranularity("scc"); err != nil {
			t.Fatal(err)
		}
		otherPC := javaconfig.New(".")
		c.Exts[languageName] = javaconfig.Configs{pkgDir: pc, otherPkgDir: otherPC}

		l := NewLanguage().(*javaLang)
		ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return l.Resolver })
		pkg := types.NewPackageName("com.example")

		modFile, err := rule.LoadData(pkgDir+"/BUILD.bazel", pkgDir, []byte(`load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
kt_jvm_library(name = "local", srcs = ["Local.kt"])
`))
		if err != nil {
			t.Fatal(err)
		}
		l.kotlinLibraries["//"+pkgDir+":local"] = true
		ix.AddRule(c, modFile.Rules[0], modFile)

		otherFile, err := rule.LoadData(otherPkgDir+"/BUILD.bazel", otherPkgDir, []byte(`load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
kt_jvm_library(name = "foreign", srcs = ["Foreign.kt"], module_name = "foreign-mod")
`))
		if err != nil {
			t.Fatal(err)
		}
		otherFile.Rules[0].SetPrivateAttr(packagesKey, []types.ResolvableJavaPackage{*types.NewResolvableJavaPackage(pkg, false, false)})
		l.kotlinLibraries["//"+otherPkgDir+":foreign"] = true
		ix.AddRule(c, otherFile.Rules[0], otherFile)
		ix.Finish()

		jr := l.Resolver
		jr.ensureProviders(c)

		consumer := rule.NewRule("java_test_suite", "mod_test")
		consumer.SetAttr("srcs", []string{"ModTest.kt"})
		consumer.SetAttr("deps", []string{":local"})
		from := label.New(c.RepoName, pkgDir, "mod_test")
		input := types.ResolveInput{PackageNames: sorted_set.NewSortedSetFn([]types.PackageName{pkg}, types.PackageNameLess)}
		jr.populateAssociatesAttr(c, ix, input, consumer, true, from)
		excludeKotlinAssociatesFromDeps(c, consumer, from)

		if got, want := consumer.AttrStrings("associates"), []string{":local"}; !slices.Equal(got, want) {
			t.Errorf("associates = %v, want %v", got, want)
		}
		if got := consumer.AttrStrings("deps"); len(got) != 0 {
			t.Errorf("deps = %v, want empty", got)
		}
	})
}

type excludingMavenResolver struct {
	pkgToLabel map[string]label.Label
}

func (r *excludingMavenResolver) Resolve(pkg types.PackageName, excluded map[string]struct{}, _ string) (label.Label, error) {
	if lbl, ok := r.pkgToLabel[pkg.Name]; ok {
		if _, skip := excluded[lbl.String()]; !skip {
			return lbl, nil
		}
	}
	return label.NoLabel, &maven.NoExternalImportsError{PackageName: pkg.Name}
}

func (r *excludingMavenResolver) ResolveClass(className types.ClassName, excluded map[string]struct{}, _ string) (label.Label, error) {
	if lbl, ok := r.pkgToLabel[className.PackageName().Name]; ok {
		if _, skip := excluded[lbl.String()]; !skip {
			return lbl, nil
		}
	}
	return label.NoLabel, &maven.NoExternalImportsError{PackageName: className.PackageName().Name}
}

func TestFriendTestPublicationSelfArtifactExclusionAndSourceLibrary(t *testing.T) {
	const (
		pubPkg       = "service/client-core"
		mainPkg      = "service/client-core/src/main/kotlin/com/example/service/client"
		testPkg      = "service/client-core/src/test/kotlin/com/example/service/client"
		fixturePkg   = "service/client-core/src/testFixtures/kotlin/com/example/service/client"
		otherTest    = "service/other/src/test/kotlin/com/example/service/other"
		otherFixture = "service/other/src/testFixtures/kotlin/com/example/service/client"
		prodPkg      = "service/consumer/src/main/kotlin/com/example/service/consumer"
		servicePkg   = "com.example.service.client"
		mavenTarget  = "com_example_service_client_core"
	)

	setup := func(t *testing.T, options ...string) (*Resolver, *config.Config, *resolve.RuleIndex, javaconfig.Configs) {
		t.Helper()
		c := config.New()
		new(resolve.Configurer).RegisterFlags(nil, "fix", c)
		base := javaconfig.New(".")
		base.SetResolveToJavaExports(true)

		pubCfg := base.NewChild()
		mainCfg := pubCfg.NewChild()
		mainCfg.SetSourcesetRoot("service/client-core/src/main")
		testCfg := pubCfg.NewChild()
		testCfg.SetSourcesetRoot("service/client-core/src/test")
		fixtureCfg := pubCfg.NewChild()
		fixtureCfg.SetSourcesetRoot("service/client-core/src/testFixtures")
		otherTestCfg := base.NewChild()
		otherTestCfg.SetSourcesetRoot("service/other/src/test")
		otherFixtureCfg := base.NewChild()
		otherFixtureCfg.SetSourcesetRoot("service/other/src/testFixtures")
		prodCfg := base.NewChild()
		prodCfg.SetSourcesetRoot("service/consumer/src/main")

		configs := javaconfig.Configs{
			pubPkg:       pubCfg,
			mainPkg:      mainCfg,
			testPkg:      testCfg,
			fixturePkg:   fixtureCfg,
			otherTest:    otherTestCfg,
			otherFixture: otherFixtureCfg,
			prodPkg:      prodCfg,
		}
		c.Exts[languageName] = configs
		if slices.Contains(options, "shared-module") {
			for _, cfg := range []*javaconfig.Config{mainCfg, otherTestCfg, otherFixtureCfg} {
				if err := cfg.SetKotlinModuleName("shared-module"); err != nil {
					t.Fatal(err)
				}
			}
		}

		l := NewLanguage().(*javaLang)
		l.mavenResolver = &excludingMavenResolver{
			pkgToLabel: map[string]label.Label{
				servicePkg: label.New("maven", "", mavenTarget),
			},
		}
		ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return l.Resolver })

		pkg := types.NewPackageName(servicePkg)
		mainFile, err := rule.LoadData(mainPkg+"/BUILD.bazel", mainPkg, []byte(`
load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
kt_jvm_library(name = "client", srcs = ["Client.kt"])
`))
		if err != nil {
			t.Fatal(err)
		}
		mainRule := mainFile.Rules[0]
		mainRule.SetPrivateAttr(packagesKey, []types.ResolvableJavaPackage{*types.NewResolvableJavaPackage(pkg, false, false)})
		mainRule.SetPrivateAttr(classesKey, []types.ClassName{types.NewClassName(pkg, "Client")})
		l.kotlinLibraries[label.New("", mainPkg, "client").String()] = true
		ix.AddRule(c, mainRule, mainFile)

		pubFile, err := rule.LoadData(pubPkg+"/BUILD.bazel", pubPkg, []byte(fmt.Sprintf(`
load("@rules_jvm_external//:defs.bzl", "java_export")
# keep
java_export(
    name = "client-core",
    maven_coordinates = "com.example.service:client-core:1.0",
    exports = ["//%s:client"],
)
`, mainPkg)))
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(options, "same-publication") {
			fixtureFile, err := rule.LoadData(fixturePkg+"/BUILD.bazel", fixturePkg, []byte(`load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
kt_jvm_library(name = "client_test", srcs = ["Fixture.kt"])
`))
			if err != nil {
				t.Fatal(err)
			}
			fixtureFile.Rules[0].SetPrivateAttr(packagesKey, []types.ResolvableJavaPackage{*types.NewResolvableJavaPackage(pkg, false, false)})
			fixtureFile.Rules[0].SetPrivateAttr(classesKey, []types.ClassName{types.NewClassName(pkg, "Fixture")})
			l.kotlinLibraries[label.New("", fixturePkg, "client_test").String()] = true
			ix.AddRule(c, fixtureFile.Rules[0], fixtureFile)
			pubFile.Rules[0].SetAttr("exports", []string{"//" + mainPkg + ":client", "//" + fixturePkg + ":client_test"})
		}
		ix.AddRule(c, pubFile.Rules[0], pubFile)
		ix.Finish()

		jr := l.Resolver
		jr.ensureProviders(c)
		return jr, c, ix, configs
	}

	emptyPkgs := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
	emptyClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
	pkg := types.NewPackageName(servicePkg)

	for _, tc := range []struct {
		name, directory, kind, imported string
		wantDeps                        []string
	}{
		{"sibling test excludes friend publication own Maven artefact", testPkg, "java_test_suite", "ExtraClass", []string{"//" + pubPkg + ":client-core-lib"}},
		{"published fixtures exclude friend publication own Maven artefact", fixturePkg, "kt_jvm_library", "ExtraClass", []string{"//" + pubPkg + ":client-core-lib"}},
		{"published fixtures use exact source compiler and unmerged library", fixturePkg, "kt_jvm_library", "Client", []string{"//" + pubPkg + ":client-core-lib"}},
		{"sibling tests retain exact source compiler behavior", testPkg, "java_test_suite", "Client", []string{"//" + pubPkg + ":client-core-lib"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jr, c, ix, configs := setup(t)
			consumer := rule.NewRule(tc.kind, "client_test")
			consumer.SetAttr("srcs", []string{"ClientTest.kt"})
			input := types.ResolveInput{
				PackageNames:         sorted_set.NewSortedSetFn([]types.PackageName{pkg}, types.PackageNameLess),
				ImportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{pkg}, types.PackageNameLess),
				// ExtraClass is not in the local kt_jvm_library class index, so Maven would match it unless excluded.
				ImportedClasses:      sorted_set.NewSortedSetFn([]types.ClassName{types.NewClassName(pkg, tc.imported)}, types.ClassNameLess),
				ExportedPackageNames: emptyPkgs,
				ExportedClassNames:   emptyClasses,
				AnnotationProcessors: emptyClasses,
			}
			jr.Resolve(c, ix, nil, consumer, input, label.New("", tc.directory, "client_test"))
			if got := consumer.AttrStrings("associates"); !slices.Equal(got, []string{"//" + mainPkg}) {
				t.Errorf("associates = %v, want friend compiler", got)
			}
			if got := consumer.AttrStrings("deps"); !slices.Equal(got, tc.wantDeps) {
				t.Errorf("deps = %v, want %v (must not leak @maven//:%s)", got, tc.wantDeps, mavenTarget)
			}
			if excluded := configs[tc.directory].ExcludedArtifacts(); len(excluded) != 0 {
				t.Errorf("shared package config mutated with excluded artifacts: %v", excluded)
			}
		})
	}

	t.Run("custom_test_suite with kotlin_associates uses source library and excludes own Maven artefact", func(t *testing.T) {
		jr, c, ix, _ := setup(t)
		consumer := rule.NewRule("java_test_suite", "gen_test")
		consumer.SetAttr("srcs", []string{"GenTest.kt"})
		consumer.SetAttr("kotlin_associates", []string{"//" + mainPkg + ":client"})
		consumer.SetAttr("deps", []string{"//" + pubPkg + ":client-core"})
		input := types.ResolveInput{
			PackageNames:         sorted_set.NewSortedSetFn([]types.PackageName{types.NewPackageName("com.example.service.other")}, types.PackageNameLess),
			ImportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{pkg}, types.PackageNameLess),
			ImportedClasses:      sorted_set.NewSortedSetFn([]types.ClassName{types.NewClassName(pkg, "ExtraClass")}, types.ClassNameLess),
			ExportedPackageNames: emptyPkgs,
			ExportedClassNames:   emptyClasses,
			AnnotationProcessors: emptyClasses,
		}
		jr.Resolve(c, ix, nil, consumer, input, label.New("", otherTest, "gen_test"))
		wantDeps := []string{"//" + pubPkg + ":client-core-lib"}
		if got := consumer.AttrStrings("deps"); !slices.Equal(got, wantDeps) {
			t.Errorf("deps = %v, want %v", got, wantDeps)
		}
	})

	t.Run("production target never receives -lib even with kept associates", func(t *testing.T) {
		jr, c, ix, _ := setup(t)
		prodFile, err := rule.LoadData(prodPkg+"/BUILD.bazel", prodPkg, []byte(fmt.Sprintf(`
load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
kt_jvm_library(
    name = "consumer",
    srcs = ["Consumer.kt"],
    associates = ["//%s:client"], # keep
    deps = ["//%s:client-core"],
)
`, mainPkg, pubPkg)))
		if err != nil {
			t.Fatal(err)
		}
		consumer := prodFile.Rules[0]
		input := types.ResolveInput{
			PackageNames:         sorted_set.NewSortedSetFn([]types.PackageName{types.NewPackageName("com.example.service.consumer")}, types.PackageNameLess),
			ImportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{pkg}, types.PackageNameLess),
			ImportedClasses:      sorted_set.NewSortedSetFn([]types.ClassName{types.NewClassName(pkg, "Client")}, types.ClassNameLess),
			ExportedPackageNames: emptyPkgs,
			ExportedClassNames:   emptyClasses,
			AnnotationProcessors: emptyClasses,
		}
		jr.Resolve(c, ix, nil, consumer, input, label.New("", prodPkg, "consumer"))
		wantDeps := []string{"//" + pubPkg}
		if got := consumer.AttrStrings("deps"); !slices.Equal(got, wantDeps) {
			t.Errorf("deps = %v, want %v (production target must never use -lib)", got, wantDeps)
		}
	})

	t.Run("non-friend test in another module depends on publication not -lib", func(t *testing.T) {
		jr, c, ix, _ := setup(t)
		consumer := rule.NewRule("java_test_suite", "other_test")
		consumer.SetAttr("srcs", []string{"OtherTest.kt"})
		input := types.ResolveInput{
			PackageNames:         sorted_set.NewSortedSetFn([]types.PackageName{types.NewPackageName("com.example.service.other")}, types.PackageNameLess),
			ImportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{pkg}, types.PackageNameLess),
			ImportedClasses:      sorted_set.NewSortedSetFn([]types.ClassName{types.NewClassName(pkg, "Client")}, types.ClassNameLess),
			ExportedPackageNames: emptyPkgs,
			ExportedClassNames:   emptyClasses,
			AnnotationProcessors: emptyClasses,
		}
		jr.Resolve(c, ix, nil, consumer, input, label.New("", otherTest, "other_test"))
		wantDeps := []string{"//" + pubPkg}
		if got := consumer.AttrStrings("deps"); !slices.Equal(got, wantDeps) {
			t.Errorf("deps = %v, want %v (non-friend test must use publication)", got, wantDeps)
		}
	})
	t.Run("published foreign fixtures sharing a package still use the public boundary", func(t *testing.T) {
		jr, c, ix, _ := setup(t)
		consumer := rule.NewRule("kt_jvm_library", "fixtures")
		consumer.SetAttr("srcs", []string{"Fixture.kt"})
		input := types.ResolveInput{
			PackageNames:         sorted_set.NewSortedSetFn([]types.PackageName{pkg}, types.PackageNameLess),
			ImportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{pkg}, types.PackageNameLess),
			ImportedClasses:      sorted_set.NewSortedSetFn([]types.ClassName{types.NewClassName(pkg, "Client")}, types.ClassNameLess),
			ExportedPackageNames: emptyPkgs, ExportedClassNames: emptyClasses, AnnotationProcessors: emptyClasses,
		}
		jr.Resolve(c, ix, nil, consumer, input, label.New("", otherFixture, "fixtures"))
		if got := consumer.AttrStrings("associates"); len(got) != 0 {
			t.Errorf("foreign fixture associates = %v", got)
		}
		if got := consumer.AttrStrings("deps"); !slices.Equal(got, []string{"//" + pubPkg}) {
			t.Errorf("foreign fixture deps = %v, want public boundary", got)
		}
	})

	for _, tc := range []struct {
		name, directory, option      string
		explicitModule, noAssociates bool
		wantDeps                     []string
		wantAssociate                bool
	}{
		{name: "same publication never depends on its own source library", directory: fixturePkg, option: "same-publication", wantAssociate: true},
		{name: "explicit fixture module keeps main publication dependency", directory: fixturePkg, explicitModule: true, wantDeps: []string{"//" + pubPkg}},
		{name: "kept empty associates keep main publication dependency", directory: fixturePkg, noAssociates: true, wantDeps: []string{"//" + pubPkg}},
		{name: "configured cross-root test friendship remains supported", directory: otherTest, option: "shared-module", wantAssociate: true, wantDeps: []string{"//" + pubPkg + ":client-core-lib"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jr, c, ix, _ := setup(t, tc.option)
			kind := "kt_jvm_library"
			if tc.directory == otherTest {
				kind = "java_test_suite"
			}
			consumer := rule.NewRule(kind, "client_test")
			consumer.SetAttr("srcs", []string{"Fixture.kt"})
			if tc.explicitModule {
				consumer.SetAttr("module_name", "fixture-module")
			}
			if tc.noAssociates {
				consumer.SetAttr("associates", []string{})
				consumer.Attr("associates").Comment().Suffix = []build.Comment{{Token: "# keep"}}
			}
			input := types.ResolveInput{
				PackageNames:         sorted_set.NewSortedSetFn([]types.PackageName{pkg}, types.PackageNameLess),
				ImportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{pkg}, types.PackageNameLess),
				ImportedClasses:      sorted_set.NewSortedSetFn([]types.ClassName{types.NewClassName(pkg, "Client")}, types.ClassNameLess),
				ExportedPackageNames: emptyPkgs, ExportedClassNames: emptyClasses, AnnotationProcessors: emptyClasses,
			}
			jr.Resolve(c, ix, nil, consumer, input, label.New("", tc.directory, "client_test"))
			if got := consumer.AttrStrings("associates"); (len(got) > 0) != tc.wantAssociate {
				t.Errorf("associates = %v, want selected = %v", got, tc.wantAssociate)
			}
			if got := consumer.AttrStrings("deps"); !slices.Equal(got, tc.wantDeps) {
				t.Errorf("deps = %v, want %v", got, tc.wantDeps)
			}
		})
	}
	for _, tc := range []struct {
		name, directory, option, attr, friend, kind string
		differentPackage, keep, keepEntry, want     bool
	}{
		{name: "sibling fixture visibility", directory: fixturePkg, want: true},
		{name: "foreign fixture visibility", directory: otherFixture},
		{name: "configured cross-root fixture visibility", directory: otherFixture, option: "shared-module", want: true},
		{name: "kept cross-root fixture associate visibility", directory: otherFixture, attr: "associates", friend: "//" + mainPkg + ":client", keep: true, want: true},
		{name: "stale automatic cross-root fixture associate does not grant visibility", directory: otherFixture, attr: "associates", friend: "//" + mainPkg + ":client"},
		{name: "kept cross-package fixture associate visibility", directory: otherFixture, attr: "associates", friend: "//" + mainPkg + ":client", differentPackage: true, keep: true, want: true},
		{name: "kept cross-package associate entry visibility", directory: otherFixture, attr: "associates", friend: "//" + mainPkg + ":client", differentPackage: true, keepEntry: true, want: true},
		{name: "cross-root test kotlin_associates visibility", directory: otherTest, attr: "kotlin_associates", friend: "//" + mainPkg + ":client", want: true},
		{name: "cross-package test kotlin_associates visibility with repository alias", directory: otherTest, attr: "kotlin_associates", friend: "@workspace//" + mainPkg + ":client", differentPackage: true, want: true},
		{name: "non-provider test explicit associate visibility", directory: otherTest, kind: "java_test", attr: "associates", friend: "//" + mainPkg + ":client", differentPackage: true, keep: true, want: true},
		{name: "unrelated explicit friend does not grant compiler visibility", directory: otherFixture, attr: "associates", friend: "//unrelated:compiler", keep: true},
		{name: "external explicit friend does not grant local compiler visibility", directory: otherFixture, attr: "associates", friend: "@external//" + mainPkg + ":client", keep: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jr, c, _, _ := setup(t, tc.option)
			c.RepoName = "workspace"
			kind := "kt_jvm_library"
			if tc.directory == otherTest {
				kind = "java_test_suite"
			}
			if tc.kind != "" {
				kind = tc.kind
			}
			r := rule.NewRule(kind, "fixture")
			r.SetAttr("srcs", []string{"Fixture.kt"})
			if tc.attr != "" {
				r.SetAttr(tc.attr, []string{tc.friend})
				if tc.keep {
					r.Attr(tc.attr).Comment().Suffix = []build.Comment{{Token: "# keep"}}
				}
				if tc.keepEntry {
					r.Attr(tc.attr).(*build.ListExpr).List[0].Comment().Suffix = []build.Comment{{Token: "# keep"}}
				}
			}
			consumerPackage := pkg
			if tc.differentPackage {
				consumerPackage = types.NewPackageName("com.example.other")
			}
			r.SetPrivateAttr(packagesKey, []types.ResolvableJavaPackage{*types.NewResolvableJavaPackage(consumerPackage, false, false)})
			jr.Imports(c, r, rule.EmptyFile(tc.directory+"/BUILD.bazel", tc.directory))
			visibility := jr.providerVisibility(label.New("", mainPkg, "client"))
			if got := visibility.Contains(label.New("", tc.directory, "__pkg__")); got != tc.want {
				t.Errorf("compiler visibility = %v, want fixture access = %v", visibility.SortedSlice(), tc.want)
			}
		})
	}

}
