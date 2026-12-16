package gazelle

import (
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/javaconfig"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/maven"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/sorted_set"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/bazelbuild/bazel-gazelle/config"
	"github.com/bazelbuild/bazel-gazelle/label"
	"github.com/bazelbuild/bazel-gazelle/language"
	"github.com/bazelbuild/bazel-gazelle/language/proto"
	"github.com/bazelbuild/bazel-gazelle/pathtools"
	"github.com/bazelbuild/bazel-gazelle/repo"
	"github.com/bazelbuild/bazel-gazelle/resolve"
	"github.com/bazelbuild/bazel-gazelle/rule"
	"github.com/bazelbuild/bazel-gazelle/testtools"
	"github.com/bazelbuild/bazel-gazelle/walk"
	bzl "github.com/bazelbuild/buildtools/build"
	"github.com/sergi/go-diff/diffmatchpatch"
	"golang.org/x/tools/go/vcs"
)

func TestImports(t *testing.T) {
	type buildFile struct {
		rel, content string
	}

	type wantImport struct {
		importSpec resolve.ImportSpec
		labelName  string
	}

	type testCase struct {
		old  buildFile
		want []wantImport
	}

	for name, tc := range map[string]testCase{
		"java": {
			old: buildFile{
				rel: "",
				content: `load("@rules_java//java:defs.bzl", "java_library")

java_library(
    name = "hello",
    srcs = ["Hello.java"],
	_packages = ["com.example"],
    visibility = ["//:__subpackages__"],
)`,
			},
			want: []wantImport{
				wantImport{
					importSpec: resolve.ImportSpec{
						Lang: "java",
						Imp:  "com.example",
					},
					labelName: "hello",
				},
			},
		},
		"kotlin": {
			old: buildFile{
				rel: "",
				content: `load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")

# gazelle:jvm_kotlin_enabled true

kt_jvm_library(
    name = "hello",
    srcs = ["Hello.kt"],
	_packages = ["com.example"],
    visibility = ["//:__subpackages__"],
)`,
			},
			want: []wantImport{
				wantImport{
					importSpec: resolve.ImportSpec{
						Lang: "java",
						Imp:  "com.example",
					},
					labelName: "hello",
				},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, langs, confs := testConfig(t)

			mrslv, exts := InitTestResolversAndExtensions(langs)
			ix := resolve.NewRuleIndex(mrslv.Resolver, exts...)

			buildPath := filepath.Join(filepath.FromSlash(tc.old.rel), "BUILD.bazel")
			f, err := rule.LoadData(buildPath, tc.old.rel, []byte(tc.old.content))
			if err != nil {
				t.Fatal(err)
			}
			for _, configurer := range confs {
				// Update the config to handle gazelle directives in the BUILD file.
				configurer.Configure(c, tc.old.rel, f)
			}
			for _, r := range f.Rules {
				// Explicitly set the private `_java_packages` attribute for import resolution,
				// This must be done manually as all the attributes stated in the BUILD file are
				// considered public.
				setPackagesPrivateAttr(r)
				ix.AddRule(c, r, f)
				t.Logf("added rule %s", r.Name())
			}
			ix.Finish()

			for _, want := range tc.want {
				results := ix.FindRulesByImportWithConfig(c, want.importSpec, "java")
				if len(results) != 1 {
					t.Errorf("expected 1 result, got %d for import %v", len(results), want.importSpec.Imp)
				} else {
					if results[0].Label.Name != want.labelName {
						t.Errorf("expected label %s, got %s", want.labelName, results[0].Label)
					}
				}
			}
		})
	}
}

func TestResolve(t *testing.T) {
	type buildFile struct {
		rel, content string
	}

	type testCase struct {
		old  buildFile
		want string
	}

	for name, tc := range map[string]testCase{
		"internal": {
			old: buildFile{
				rel: "",
				content: `load("@rules_java//java:defs.bzl", "java_library")

java_library(
    name = "hello",
    srcs = ["Hello.java"],
    _imported_packages = ["java.lang"],
    _packages = ["com.example"],
    visibility = ["//:__subpackages__"],
)`,
			},
			want: `load("@rules_java//java:defs.bzl", "java_library")

java_library(
    name = "hello",
    srcs = ["Hello.java"],
    visibility = ["//:__subpackages__"],
)`,
		},
		"external": {
			old: buildFile{
				rel: "",
				content: `load("@rules_java//java:defs.bzl", "java_library")

java_library(
    name = "myproject",
    srcs = ["App.java"],
    _imported_packages = [
        "com.google.common.primitives",
        "java.lang",
    ],
    _packages = ["com.example"],
    visibility = ["//:__subpackages__"],
)`,
			},
			want: `load("@rules_java//java:defs.bzl", "java_library")

java_library(
    name = "myproject",
    srcs = ["App.java"],
    visibility = ["//:__subpackages__"],
    deps = ["@maven//:com_google_guava_guava"],
)`,
		},
		"java-kotlin-stdlib": {
			old: buildFile{
				rel: "",
				content: `load("@rules_java//java:defs.bzl", "java_library")

java_library(
    name = "myproject",
    srcs = ["App.java"],
    _imported_packages = ["kotlin.random"],
    _packages = ["com.example"],
    visibility = ["//:__subpackages__"],
)`,
			},
			want: `load("@rules_java//java:defs.bzl", "java_library")

java_library(
    name = "myproject",
    srcs = ["App.java"],
    visibility = ["//:__subpackages__"],
    deps = ["@maven//:org_jetbrains_kotlin_kotlin_stdlib"],
)`,
		},
		"kotlin": {
			old: buildFile{
				rel: "",
				content: `load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")

# gazelle:jvm_kotlin_enabled true

kt_jvm_library(
    name = "myproject",
    srcs = ["App.kt"],
    _imported_packages = [
        "com.google.common.primitives",
        "kotlin.collections",
    ],
    _packages = ["com.example"],
    visibility = ["//:__subpackages__"],
)`,
			},
			want: `load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")

# gazelle:jvm_kotlin_enabled true

kt_jvm_library(
    name = "myproject",
    srcs = ["App.kt"],
    visibility = ["//:__subpackages__"],
    deps = ["@maven//:com_google_guava_guava"],
)`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, langs, _ := testConfig(t)

			mrslv, exts := InitTestResolversAndExtensions(langs)
			ix := resolve.NewRuleIndex(mrslv.Resolver, exts...)
			rc := testRemoteCache(nil)

			buildPath := filepath.Join(filepath.FromSlash(tc.old.rel), "BUILD.bazel")
			f, err := rule.LoadData(buildPath, tc.old.rel, []byte(tc.old.content))
			if err != nil {
				t.Fatal(err)
			}
			imports := make([]interface{}, len(f.Rules))
			for i, r := range f.Rules {
				imports[i] = convertImportsAttr(r)
				ix.AddRule(c, r, f)
			}
			ix.Finish()
			for i, r := range f.Rules {
				mrslv.Resolver(r, "").Resolve(c, ix, rc, r, imports[i], label.New("", tc.old.rel, r.Name()))

				if r.Attr("deps") != nil {
					for _, dep := range r.Attr("deps").(*bzl.ListExpr).List {
						if _, ok := dep.(*bzl.StringExpr); !ok {
							t.Errorf("rule %s deps deps should have type []StringExpr", r.Name())
						}
					}
				}
			}
			f.Sync()
			got := strings.TrimSpace(string(bzl.Format(f.File)))
			want := strings.TrimSpace(tc.want)
			if got != want {
				dmp := diffmatchpatch.New()
				diffs := dmp.DiffMain(want, got, true)
				t.Errorf("Resolve:\n%s", dmp.DiffPrettyText(diffs))
			}
		})
	}
}

func testRemoteCache(knownRepos []repo.Repo) *repo.RemoteCache {
	rc, _ := repo.NewRemoteCache(knownRepos)
	rc.RepoRootForImportPath = stubRepoRootForImportPath
	rc.HeadCmd = func(_, _ string) (string, error) {
		return "", fmt.Errorf("HeadCmd not supported in test")
	}
	rc.ModInfo = stubModInfo
	return rc
}

// stubRepoRootForImportPath is a stub implementation of vcs.RepoRootForImportPath
func stubRepoRootForImportPath(importPath string, verbose bool) (*vcs.RepoRoot, error) {
	if pathtools.HasPrefix(importPath, "example.com/repo.git") {
		return &vcs.RepoRoot{
			VCS:  vcs.ByCmd("git"),
			Repo: "https://example.com/repo.git",
			Root: "example.com/repo.git",
		}, nil
	}

	if pathtools.HasPrefix(importPath, "example.com/repo") {
		return &vcs.RepoRoot{
			VCS:  vcs.ByCmd("git"),
			Repo: "https://example.com/repo.git",
			Root: "example.com/repo",
		}, nil
	}

	if pathtools.HasPrefix(importPath, "example.com") {
		return &vcs.RepoRoot{
			VCS:  vcs.ByCmd("git"),
			Repo: "https://example.com",
			Root: "example.com",
		}, nil
	}

	return nil, fmt.Errorf("could not resolve import path: %q", importPath)
}

// stubModInfo is a stub implementation of RemoteCache.ModInfo.
func stubModInfo(importPath string) (string, error) {
	if pathtools.HasPrefix(importPath, "example.com/repo/v2") {
		return "example.com/repo/v2", nil
	}
	if pathtools.HasPrefix(importPath, "example.com/repo") {
		return "example.com/repo", nil
	}
	return "", fmt.Errorf("could not find module for import path: %q", importPath)
}

func setPackagesPrivateAttr(r *rule.Rule) {
	packages := r.AttrStrings("_packages")
	resolvablePackages := make([]types.ResolvableJavaPackage, 0, len(packages))
	for _, pkg := range packages {
		pkgName := types.NewPackageName(pkg)
		resolvablePackages = append(resolvablePackages, *types.NewResolvableJavaPackage(pkgName, false, false))
	}
	r.SetPrivateAttr(packagesKey, resolvablePackages)
}

func convertImportsAttr(r *rule.Rule) types.ResolveInput {
	return types.ResolveInput{
		PackageNames:         packageAttrToSortedSet(r, "_packages"),
		ImportedPackageNames: packageAttrToSortedSet(r, "_imported_packages"),
	}
}

func packageAttrToSortedSet(r *rule.Rule, name string) *sorted_set.SortedSet[types.PackageName] {
	attrValues := r.AttrStrings(name)
	r.DelAttr(name)
	packages := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
	for _, v := range attrValues {
		packages.Add(types.NewPackageName(v))
	}
	return packages
}

func testConfig(t *testing.T, args ...string) (*config.Config, []language.Language, []config.Configurer) {
	// Add a -repo_root argument if none is present. Without this,
	// config.CommonConfigurer will try to auto-detect a WORKSPACE file,
	// which will fail.
	haveRoot := false
	for _, arg := range args {
		if strings.HasPrefix(arg, "-repo_root") {
			haveRoot = true
			break
		}
	}
	if !haveRoot {
		args = append(args, "-repo_root=.")
	}

	cexts := []config.Configurer{
		new(config.CommonConfigurer),
		new(walk.Configurer),
		new(resolve.Configurer),
	}

	l := NewLanguage()
	l.(*javaLang).mavenResolver = &testResolver{}

	langs := []language.Language{
		proto.NewLanguage(),
		l,
	}

	c := testtools.NewTestConfig(t, cexts, langs, args)

	absRepoRoot, err := filepath.Abs(c.RepoRoot)
	if err != nil {
		t.Fatalf("error getting absolute path for workspace")
	}
	c.RepoRoot = absRepoRoot

	for _, lang := range langs {
		cexts = append(cexts, lang)
	}

	return c, langs, cexts
}

type testResolver struct{}

func (*testResolver) Resolve(pkg types.PackageName, excludedArtifacts map[string]struct{}, mavenRepositoryName string) (label.Label, error) {
	return label.NoLabel, errors.New("not implemented")
}

func (*testResolver) ResolveClass(className types.ClassName, excludedArtifacts map[string]struct{}, mavenRepositoryName string) (label.Label, error) {
	return label.NoLabel, errors.New("not implemented")
}

type mapResolver map[string]resolve.Resolver

func (mr mapResolver) Resolver(r *rule.Rule, f string) resolve.Resolver {
	return mr[r.Kind()]
}

func InitTestResolversAndExtensions(langs []language.Language) (mapResolver, []interface{}) {
	mrslv := make(mapResolver)
	exts := make([]interface{}, 0, len(langs))
	for _, lang := range langs {
		// TODO There has to be a better way to make this generic.
		if jLang, ok := lang.(*javaLang); ok {
			jLang.mavenResolver = NewTestMavenResolver()
			jLang.javaExportIndex.FinalizeIndex()
		}

		for kind := range lang.Kinds() {
			mrslv[kind] = lang
		}
		exts = append(exts, lang)
	}
	return mrslv, exts
}

type TestMavenResolver struct {
	data map[types.PackageName]label.Label
}

func NewTestMavenResolver() *TestMavenResolver {
	return &TestMavenResolver{
		data: map[types.PackageName]label.Label{
			types.NewPackageName("com.google.common.primitives"): label.New("maven", "", "com_google_guava_guava"),
			types.NewPackageName("kotlin.random"):                label.New("maven", "", "org_jetbrains_kotlin_kotlin_stdlib"),
			types.NewPackageName("org.junit"):                    label.New("maven", "", "junit_junit"),
		},
	}
}

func (r *TestMavenResolver) Resolve(pkg types.PackageName, excludedArtifacts map[string]struct{}, mavenRepositoryName string) (label.Label, error) {
	l, found := r.data[pkg]
	if !found {
		return label.NoLabel, fmt.Errorf("unexpected import: %s", pkg)
	}
	return l, nil
}

func (r *TestMavenResolver) ResolveClass(className types.ClassName, excludedArtifacts map[string]struct{}, mavenRepositoryName string) (label.Label, error) {
	return label.NoLabel, nil
}

func TestProtoSplitPackageClassResolution(t *testing.T) {
	c, langs, _ := testConfig(t)

	mrslv, exts := InitTestResolversAndExtensions(langs)
	ix := resolve.NewRuleIndex(mrslv.Resolver, exts...)

	pkg := "protos/logging"
	javaPackage := types.NewPackageName("com.example.protos.logging.http")

	httpLibContent := `load("@rules_java//java:defs.bzl", "java_library")

java_library(
    name = "http_java_library",
    _packages = ["com.example.protos.logging.http"],
    exports = [":http_java_proto"],
)
`
	sawmillLibContent := `load("@rules_java//java:defs.bzl", "java_library")

java_library(
    name = "sawmill_raw_http_request_java_library",
    _packages = ["com.example.protos.logging.http"],
    exports = [":sawmill_raw_http_request_java_proto"],
)
`

	buildPath := filepath.Join(filepath.FromSlash(pkg), "BUILD.bazel")

	httpFile, err := rule.LoadData(buildPath, pkg, []byte(httpLibContent))
	if err != nil {
		t.Fatal(err)
	}

	sawmillFile, err := rule.LoadData(buildPath, pkg, []byte(sawmillLibContent))
	if err != nil {
		t.Fatal(err)
	}

	var javaLangInstance *javaLang
	for _, lang := range langs {
		if jl, ok := lang.(*javaLang); ok {
			javaLangInstance = jl
			break
		}
	}
	if javaLangInstance == nil {
		t.Fatal("javaLang not found in langs")
	}

	httpRule := httpFile.Rules[0]
	setPackagesPrivateAttr(httpRule)
	httpLabel := label.New("", pkg, "http_java_library")
	javaLangInstance.classExportCache[httpLabel.String()] = classExportInfo{
		classes: []types.ClassName{
			types.NewClassName(javaPackage, "Http"),
			types.NewClassName(javaPackage, "Request"),
		},
		testonly: false,
	}
	ix.AddRule(c, httpRule, httpFile)

	sawmillRule := sawmillFile.Rules[0]
	setPackagesPrivateAttr(sawmillRule)
	sawmillLabel := label.New("", pkg, "sawmill_raw_http_request_java_library")
	javaLangInstance.classExportCache[sawmillLabel.String()] = classExportInfo{
		classes: []types.ClassName{
			types.NewClassName(javaPackage, "SawmillRawHttpRequest"),
		},
		testonly: false,
	}
	ix.AddRule(c, sawmillRule, sawmillFile)

	ix.Finish()

	importSpec := resolve.ImportSpec{Lang: "java", Imp: javaPackage.Name}
	matches := ix.FindRulesByImportWithConfig(c, importSpec, "java")
	if len(matches) != 2 {
		t.Fatalf("expected 2 providers for the package, got %d", len(matches))
	}

	resolver := NewResolver(javaLangInstance)

	pci := resolver.buildPackageClassIndex(c, javaPackage, ix)

	if _, ok := pci.prod["Http"]; !ok {
		t.Error("Http class should be indexed")
	} else if len(pci.prod["Http"]) != 1 {
		t.Errorf("Http should have exactly 1 provider, got %d", len(pci.prod["Http"]))
	} else if pci.prod["Http"][0] != httpLabel {
		t.Errorf("Http should be provided by http_java_library, got %s", pci.prod["Http"][0])
	}

	if _, ok := pci.prod["Request"]; !ok {
		t.Error("Request class should be indexed")
	} else if len(pci.prod["Request"]) != 1 {
		t.Errorf("Request should have exactly 1 provider, got %d", len(pci.prod["Request"]))
	} else if pci.prod["Request"][0] != httpLabel {
		t.Errorf("Request should be provided by http_java_library, got %s", pci.prod["Request"][0])
	}

	if _, ok := pci.prod["SawmillRawHttpRequest"]; !ok {
		t.Error("SawmillRawHttpRequest class should be indexed")
	} else if len(pci.prod["SawmillRawHttpRequest"]) != 1 {
		t.Errorf("SawmillRawHttpRequest should have exactly 1 provider, got %d", len(pci.prod["SawmillRawHttpRequest"]))
	} else if pci.prod["SawmillRawHttpRequest"][0] != sawmillLabel {
		t.Errorf("SawmillRawHttpRequest should be provided by sawmill_raw_http_request_java_library, got %s", pci.prod["SawmillRawHttpRequest"][0])
	}
}

// fakeClassCrossResolver is a stand-in for an external gazelle plugin (e.g. a
// proto/wire generator) that contributes class-level java resolutions via the
// resolve.CrossResolver interface.
type fakeClassCrossResolver struct {
	classToLabel map[string]label.Label
}

func (f *fakeClassCrossResolver) CrossResolve(c *config.Config, ix *resolve.RuleIndex, imp resolve.ImportSpec, lang string) []resolve.FindResult {
	if imp.Lang != languageName {
		return nil
	}
	if l, ok := f.classToLabel[imp.Imp]; ok {
		return []resolve.FindResult{{Label: l}}
	}
	return nil
}

// TestCrossResolverClassLevelSplitPackage covers a package that is split between an
// in-repo java_library and an external plugin: the importer uses one class from each,
// and must end up depending on both targets. The external class is only reachable
// because class import specs are never indexed, so the class-level lookup always
// falls through to the registered CrossResolver.
func TestCrossResolverClassLevelSplitPackage(t *testing.T) {
	c, langs, _ := testConfig(t)

	mrslv, exts := InitTestResolversAndExtensions(langs)

	wireLabel := label.New("wire", "", "foo_wire")
	exts = append(exts, &fakeClassCrossResolver{
		classToLabel: map[string]label.Label{
			"com.example.foo.WireMessage": wireLabel,
		},
	})

	ix := resolve.NewRuleIndex(mrslv.Resolver, exts...)
	rc := testRemoteCache(nil)

	javaPackage := types.NewPackageName("com.example.foo")

	// In-repo provider of the package, declaring only the hand-written class.
	fooContent := `load("@rules_java//java:defs.bzl", "java_library")

java_library(
    name = "foo",
    _packages = ["com.example.foo"],
    visibility = ["//:__subpackages__"],
)
`
	fooFile, err := rule.LoadData(filepath.Join("foo", "BUILD.bazel"), "foo", []byte(fooContent))
	if err != nil {
		t.Fatal(err)
	}

	var jLang *javaLang
	for _, lang := range langs {
		if jl, ok := lang.(*javaLang); ok {
			jLang = jl
			break
		}
	}
	if jLang == nil {
		t.Fatal("javaLang not found in langs")
	}

	fooRule := fooFile.Rules[0]
	setPackagesPrivateAttr(fooRule)
	fooLabel := label.New("", "foo", "foo")
	jLang.classExportCache[fooLabel.String()] = classExportInfo{
		classes:  []types.ClassName{types.NewClassName(javaPackage, "HandWritten")},
		testonly: false,
	}
	ix.AddRule(c, fooRule, fooFile)
	ix.Finish()

	// Importer that uses both the in-repo class and the externally-provided one.
	importerContent := `load("@rules_java//java:defs.bzl", "java_library")

java_library(
    name = "app",
    srcs = ["App.java"],
    visibility = ["//:__subpackages__"],
)
`
	importerFile, err := rule.LoadData("BUILD.bazel", "", []byte(importerContent))
	if err != nil {
		t.Fatal(err)
	}
	importerRule := importerFile.Rules[0]

	resolveInput := types.ResolveInput{
		PackageNames:         sorted_set.NewSortedSetFn([]types.PackageName{types.NewPackageName("com.example.app")}, types.PackageNameLess),
		ImportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{javaPackage}, types.PackageNameLess),
		ImportedClasses: sorted_set.NewSortedSetFn([]types.ClassName{
			types.NewClassName(javaPackage, "HandWritten"),
			types.NewClassName(javaPackage, "WireMessage"),
		}, types.ClassNameLess),
		ExportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
		ExportedClassNames:   sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
		AnnotationProcessors: sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
	}

	mrslv.Resolver(importerRule, "").Resolve(c, ix, rc, importerRule, resolveInput, label.New("", "", "app"))

	got := importerRule.AttrStrings("deps")
	sort.Strings(got)
	want := []string{"//foo", "@wire//:foo_wire"}
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("deps mismatch:\n got: %v\nwant: %v", got, want)
	}
}

// TestRuleIsTestOnly covers `testonly = True` detection across the two shapes
// Gazelle has used to store the attribute: older Gazelle emitted
// `*bzl.LiteralExpr{Token: "True"}` for `SetAttr("testonly", true)`; current
// Gazelle emits `*bzl.Ident{Name: "True"}`. Both must be recognised so
// `isTestRule` stays consistent when a BUILD file is round-tripped through
// Gazelle across versions.
func TestRuleIsTestOnly(t *testing.T) {
	for name, tc := range map[string]struct {
		attr bzl.Expr
		want bool
	}{
		"unset":                    {attr: nil, want: false},
		"ident-true":               {attr: &bzl.Ident{Name: "True"}, want: true},
		"ident-false":              {attr: &bzl.Ident{Name: "False"}, want: false},
		"literalexpr-true":         {attr: &bzl.LiteralExpr{Token: "True"}, want: true},
		"literalexpr-false":        {attr: &bzl.LiteralExpr{Token: "False"}, want: false},
		"string-true-not-testonly": {attr: &bzl.StringExpr{Value: "True"}, want: false},
	} {
		t.Run(name, func(t *testing.T) {
			r := rule.NewRule("java_library", "example")
			if tc.attr != nil {
				r.SetAttr("testonly", tc.attr)
			}
			if got := ruleIsTestOnly(r); got != tc.want {
				t.Errorf("ruleIsTestOnly(%T = %v) = %v, want %v", tc.attr, tc.attr, got, tc.want)
			}
		})
	}
}

// TestRuleIsTestOnlyRoundTrip pins down what `Rule.SetAttr("testonly", true)`
// stores in the current Gazelle release. If Gazelle ever changes the encoding
// again (e.g. back to LiteralExpr, or to a new shape), this test tells us to
// extend `ruleIsTestOnly` to cover it.
func TestRuleIsTestOnlyRoundTrip(t *testing.T) {
	r := rule.NewRule("java_library", "example")
	r.SetAttr("testonly", true)
	if !ruleIsTestOnly(r) {
		t.Errorf("ruleIsTestOnly must recognise the shape emitted by SetAttr; attr = %#v", r.Attr("testonly"))
	}
}

// TestResolveTestOnlyIdentSuppressesOwnPackageError is the end-to-end guard.
// A testonly library that imports its own package (no external provider) must
// be treated as a test rule so `isTestRule && ownPackageNames.Contains(imp)`
// silently skips the import instead of raising an "Unable to find package"
// error and setting hasHadErrors. The BUILD input uses `testonly = True`
// encoded as *bzl.Ident, matching what current Gazelle emits after a round
// trip through the parser.
func TestResolveTestOnlyIdentSuppressesOwnPackageError(t *testing.T) {
	c, langs, _ := testConfig(t)
	mrslv, exts := InitTestResolversAndExtensions(langs)
	ix := resolve.NewRuleIndex(mrslv.Resolver, exts...)
	rc := testRemoteCache(nil)

	// Locate the javaLang so we can inspect hasHadErrors after Resolve.
	var jLang *javaLang
	for _, lang := range langs {
		if jl, ok := lang.(*javaLang); ok {
			jLang = jl
			break
		}
	}
	if jLang == nil {
		t.Fatal("javaLang not found in test config")
	}
	// Report unresolved packages as NoExternalImportsError (the shape a real
	// Maven resolver returns) so Resolve falls through to the isTestRule check
	// instead of calling logger.Fatal on the "unexpected import" error the
	// default TestMavenResolver raises.
	jLang.mavenResolver = &noExternalMavenResolver{}

	const content = `load("@rules_java//java:defs.bzl", "java_library")

java_library(
    name = "helpers",
    srcs = ["Helpers.java"],
    testonly = True,
    _imported_packages = ["com.example.helpers"],
    _packages = ["com.example.helpers"],
    visibility = ["//:__subpackages__"],
)`
	f, err := rule.LoadData("BUILD.bazel", "", []byte(content))
	if err != nil {
		t.Fatal(err)
	}

	// Pre-condition: the parser lands `testonly = True` as *bzl.Ident. If Gazelle
	// ever changes this again we want the test to say so, not silently pass because
	// the LiteralExpr branch still fires.
	got := f.Rules[0].Attr("testonly")
	if _, ok := got.(*bzl.Ident); !ok {
		t.Fatalf("test precondition violated: parsed `testonly = True` as %T, expected *bzl.Ident", got)
	}

	imports := make([]interface{}, len(f.Rules))
	for i, r := range f.Rules {
		imports[i] = convertImportsAttr(r)
		ix.AddRule(c, r, f)
	}
	ix.Finish()
	for i, r := range f.Rules {
		mrslv.Resolver(r, "").Resolve(c, ix, rc, r, imports[i], label.New("", "", r.Name()))
	}

	if jLang.hasHadErrors {
		t.Errorf("Resolve set hasHadErrors on a testonly library importing its own package; the isTestRule check likely missed `testonly = True` stored as *bzl.Ident")
	}
}

// noExternalMavenResolver reports every package as unresolved via a
// *maven.NoExternalImportsError, mirroring what the real resolver returns for
// packages that no artifact provides.
type noExternalMavenResolver struct{}

func (r *noExternalMavenResolver) Resolve(pkg types.PackageName, excludedArtifacts map[string]struct{}, mavenRepositoryName string) (label.Label, error) {
	return label.NoLabel, &maven.NoExternalImportsError{PackageName: pkg.Name}
}

func (r *noExternalMavenResolver) ResolveClass(className types.ClassName, excludedArtifacts map[string]struct{}, mavenRepositoryName string) (label.Label, error) {
	return label.NoLabel, nil
}

func TestResolveKotlinReflectionFunctionClass(t *testing.T) {
	config := javaconfig.New(".")
	config.SetMavenRepositoryName("custom_maven")
	wantReflect := maven.LabelFromArtifact("custom_maven", "org.jetbrains.kotlin:kotlin-reflect")

	for name, tc := range map[string]struct {
		className string
		want      label.Label
	}{
		"zero arity": {
			className: "kotlin.reflect.KFunction0",
			want:      wantReflect,
		},
		"multi-digit arity": {
			className: "kotlin.reflect.KFunction123",
			want:      wantReflect,
		},
		"missing arity": {
			className: "kotlin.reflect.KFunction",
			want:      label.NoLabel,
		},
		"plural name": {
			className: "kotlin.reflect.KFunctions",
			want:      label.NoLabel,
		},
		"suffix after arity": {
			className: "kotlin.reflect.KFunction3Suffix",
			want:      label.NoLabel,
		},
		"nested suffix after arity": {
			className: "kotlin.reflect.KFunction3.Inner",
			want:      label.NoLabel,
		},
		"non-ASCII digit": {
			className: "kotlin.reflect.KFunction٣",
			want:      label.NoLabel,
		},
		"other reflection type": {
			className: "kotlin.reflect.KProperty0",
			want:      label.NoLabel,
		},
		"nested reflection package": {
			className: "kotlin.reflect.full.KFunction3",
			want:      label.NoLabel,
		},
	} {
		t.Run(name, func(t *testing.T) {
			className, err := types.ParseClassName(tc.className)
			if err != nil {
				t.Fatal(err)
			}
			if got := resolveKotlinReflectionFunctionClass(config, *className); got != tc.want {
				t.Errorf("resolveKotlinReflectionFunctionClass(%q) = %s, want %s", tc.className, got, tc.want)
			}
		})
	}
}

func TestResolveMavenWholePackageClass(t *testing.T) {
	lang := &javaLang{mavenResolver: NewTestMavenResolver()}
	resolver := NewResolver(lang)
	config := javaconfig.New(".")
	className, err := types.ParseClassName("com.google.common.primitives.Ints")
	if err != nil {
		t.Fatal(err)
	}

	got, err := resolver.resolveMavenWholePackageClass(config, *className)
	if err != nil {
		t.Fatal(err)
	}
	want := label.New("maven", "", "com_google_guava_guava")
	if got != want {
		t.Fatalf("resolveMavenWholePackageClass() = %s, want %s", got, want)
	}
}

func TestResolveMavenWholePackageClassPrefersKotlinReflectionFunction(t *testing.T) {
	lang := &javaLang{mavenResolver: NewTestMavenResolver()}
	resolver := NewResolver(lang)
	config := javaconfig.New(".")
	className, err := types.ParseClassName("kotlin.reflect.KFunction3")
	if err != nil {
		t.Fatal(err)
	}

	got, err := resolver.resolveMavenWholePackageClass(config, *className)
	if err != nil {
		t.Fatal(err)
	}
	want := maven.LabelFromArtifact("maven", "org.jetbrains.kotlin:kotlin-reflect")
	if got != want {
		t.Fatalf("resolveMavenWholePackageClass() = %s, want %s", got, want)
	}
}

func TestProcessorOverridesSelectPluginLabels(t *testing.T) {
	for name, tc := range map[string]struct {
		directives string
		processor  string
		want       string
	}{
		"class override selects native plugin": {
			directives: "# gazelle:resolve java example.processor.ValueProcessor //processors:value_with_extensions",
			want:       "//processors:value_with_extensions",
		},
		"class override takes precedence over package override": {
			directives: `# gazelle:resolve java example.processor //processors:default
# gazelle:resolve java example.processor.ValueProcessor //processors:value_with_extensions`,
			want: "//processors:value_with_extensions",
		},
		"class override preserves generated plugin name": {
			directives: "# gazelle:resolve java example.processor.ValueProcessor @maven//:processor__java_plugin__example_processor_ValueProcessor",
			want:       "@maven//:processor__java_plugin__example_processor_ValueProcessor",
		},
		"package override retains generated plugin name": {
			directives: "# gazelle:resolve java example.processor //processors:default",
			want:       "//processors:default__java_plugin__example_processor_ValueProcessor",
		},
		"Maven fallback retains generated plugin name": {
			want: "@maven//:processor__java_plugin__example_processor_ValueProcessor",
		},
		"nested processor ignores enclosing library override with Maven fallback": {
			directives: "# gazelle:resolve java example.processor.ValueProcessor //libraries:value",
			processor:  "ValueProcessor.Nested",
			want:       "@maven//:processor__java_plugin__example_processor_ValueProcessor_Nested",
		},
		"nested processor ignores enclosing library override with package fallback": {
			directives: `# gazelle:resolve java example.processor //processors:default
# gazelle:resolve java example.processor.ValueProcessor //libraries:value`,
			processor: "ValueProcessor.Nested",
			want:      "//processors:default__java_plugin__example_processor_ValueProcessor_Nested",
		},
		"nested processor exact override takes precedence over enclosing library override": {
			directives: `# gazelle:resolve java example.processor.ValueProcessor //libraries:value
# gazelle:resolve java example.processor.ValueProcessor.Nested //processors:nested`,
			processor: "ValueProcessor.Nested",
			want:      "//processors:nested",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, langs, configurers := testConfig(t)
			file, err := rule.LoadData("BUILD.bazel", "", []byte(tc.directives))
			if err != nil {
				t.Fatal(err)
			}
			for _, configurer := range configurers {
				configurer.Configure(c, "", file)
			}
			resolvers, extensions := InitTestResolversAndExtensions(langs)
			index := resolve.NewRuleIndex(resolvers.Resolver, extensions...)
			index.Finish()
			lang := langs[1].(*javaLang)
			lang.mavenResolver = prefixMavenResolver{
				"example.processor": label.New("maven", "", "processor"),
			}
			if tc.processor == "" {
				tc.processor = "ValueProcessor"
			}
			processor, err := types.ParseClassName("example.processor." + tc.processor)
			if err != nil {
				t.Fatal(err)
			}
			input := types.ResolveInput{
				PackageNames:         sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
				AnnotationProcessors: sorted_set.NewSortedSetFn([]types.ClassName{*processor}, types.ClassNameLess),
			}
			consumer := rule.NewRule("java_library", "consumer")
			configs := c.Exts[languageName].(javaconfig.Configs)
			lang.Resolver.(*Resolver).populatePluginsAttr(
				c, index, input, configs[""], label.New("", "consumer", "consumer"), false, consumer,
			)
			if got := consumer.AttrStrings("plugins"); !reflect.DeepEqual(got, []string{tc.want}) {
				t.Fatalf("plugins = %v, want [%s]", got, tc.want)
			}
		})
	}
}

func TestSetLabelAttrIncludingExistingValuesPreservesPlugins(t *testing.T) {
	r := rule.NewRule("java_library", "app")
	r.SetAttr("plugins", []string{"//processors:manual"})
	labels := sorted_set.NewSortedSetFn(
		[]label.Label{label.New("", "processors", "inferred")},
		sorted_set.LabelLess,
	)

	setLabelAttrIncludingExistingValues(r, "plugins", labels)

	want := []string{
		"//processors:inferred",
		"//processors:manual",
	}
	if got := r.AttrStrings("plugins"); !reflect.DeepEqual(got, want) {
		t.Errorf("plugins mismatch:\n got: %v\nwant: %v", got, want)
	}
}
