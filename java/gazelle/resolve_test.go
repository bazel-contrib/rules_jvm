package gazelle

import (
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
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
	"github.com/bazelbuild/bazel-gazelle/language/proto"
	"github.com/bazelbuild/bazel-gazelle/pathtools"
	"github.com/bazelbuild/bazel-gazelle/repo"
	"github.com/bazelbuild/bazel-gazelle/resolve"
	"github.com/bazelbuild/bazel-gazelle/rule"
	"github.com/bazelbuild/bazel-gazelle/testtools"
	"github.com/bazelbuild/bazel-gazelle/walk"
	bzl "github.com/bazelbuild/buildtools/build"
	"github.com/rs/zerolog"
	"github.com/sergi/go-diff/diffmatchpatch"
	"golang.org/x/tools/go/vcs"
)

func recordTestProviderFiles(t *testing.T, repoName string, files map[string]string) (*Resolver, *config.Config) {
	t.Helper()
	c, langs, _ := testConfig(t)
	c.RepoName = repoName
	lang := langs[1].(*javaLang)
	jr := lang.Resolver
	for pkg, content := range files {
		buildPath := "BUILD.bazel"
		if pkg != "" {
			buildPath = filepath.Join(filepath.FromSlash(pkg), "BUILD.bazel")
		}
		file, err := rule.LoadData(buildPath, pkg, []byte(content))
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range file.Rules {
			jr.Imports(c, r, file)
		}
	}
	jr.ensureProviders(c)
	return jr, c
}

func TestPublishedLibraryDoesNotDependOnItsOwnMavenArtifact(t *testing.T) {
	for name, tc := range map[string]struct {
		coordinates  string
		directExport bool
	}{
		"literal version":       {coordinates: `"com.example:library:1.0"`},
		"formatted version":     {coordinates: `"com.example:library:%s" % VERSION`},
		"source-bearing export": {coordinates: `"com.example:library:1.0"`, directExport: true},
	} {
		t.Run(name, func(t *testing.T) {
			c, langs, _ := testConfig(t)
			lang := langs[1].(*javaLang)
			content := `java_export(name = "published", maven_coordinates = ` + tc.coordinates + `, exports = [":library"])
kt_jvm_library(name = "library", srcs = ["Library.kt"])
`
			if tc.directExport {
				content = `java_export(name = "library", maven_coordinates = ` + tc.coordinates + `, srcs = ["Library.java"])
`
			}
			file, err := rule.LoadData("BUILD.bazel", "", []byte(content))
			if err != nil {
				t.Fatal(err)
			}
			pkg := types.NewPackageName("com.example.library")
			input := types.ResolveInput{
				PackageNames:         testPackageNames(pkg),
				ImportedPackageNames: testPackageNames(),
				ImportedClasses:      testClassNames(types.NewClassName(pkg, "InheritedType")),
				ExportedPackageNames: testPackageNames(),
				ExportedClassNames:   testClassNames(),
				AnnotationProcessors: testClassNames(),
			}
			library := file.Rules[len(file.Rules)-1]
			resolvers, extensions := InitTestResolversAndExtensions(langs)
			lang.mavenResolver = prefixMavenResolver{
				"com.example.library": label.New("maven", "", "com_example_library"),
			}
			index := resolve.NewRuleIndex(resolvers.Resolver, extensions...)
			for _, r := range file.Rules {
				index.AddRule(c, r, file)
			}
			index.Finish()
			lang.Resolver.ensureProviders(c)
			lang.Resolver.Resolve(c, index, testRemoteCache(nil), library, input, label.New("", "", "library"))
			if got := library.AttrStrings("deps"); len(got) != 0 {
				t.Fatalf("deps = %v, want no dependency on the library's own artefact", got)
			}
			if len(c.Exts[languageName].(javaconfig.Configs)[""].ExcludedArtifacts()) != 0 {
				t.Fatal("export-specific exclusions leaked into the package configuration")
			}
		})
	}
}

func TestJavaExportResolutionNormalizesCurrentRepositoryLabels(t *testing.T) {
	resolver, _ := recordTestProviderFiles(t, "example", map[string]string{
		"lib": `
java_export(name = "lib_export", exports = [":base"])
java_library(name = "base", srcs = ["Base.java"])
`,
	})
	results := []resolve.FindResult{{Label: label.New("example", "lib", "base")}}
	from := label.New("example", "consumer", "consumer")
	got := resolver.tryResolvingToJavaExport(results, "example", from)
	want := []resolve.FindResult{{Label: label.New("", "lib", "lib_export")}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("tryResolvingToJavaExport() = %v, want %v", got, want)
	}
}

func TestTryResolvingToJavaExportNormalizesDeduplicatedLabel(t *testing.T) {
	resolver, _ := recordTestProviderFiles(t, "java", map[string]string{
		"exports": `java_export(name = "protos")`,
	})
	workspaceLabel := label.New("", "exports", "protos")
	explicitCurrentRepoLabel := label.New("java", "exports", "protos")
	orders := []struct {
		name    string
		results []resolve.FindResult
	}{
		{
			name: "workspace spelling first",
			results: []resolve.FindResult{
				{Label: workspaceLabel},
				{Label: explicitCurrentRepoLabel},
			},
		},
		{
			name: "explicit current repository spelling first",
			results: []resolve.FindResult{
				{Label: explicitCurrentRepoLabel},
				{Label: workspaceLabel},
			},
		},
	}

	from := label.New("java", "consumer", "consumer")
	want := []resolve.FindResult{{Label: workspaceLabel}}
	for _, order := range orders {
		t.Run(order.name, func(t *testing.T) {
			got := resolver.tryResolvingToJavaExport(order.results, "java", from)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("tryResolvingToJavaExport() = %v, want %v", got, want)
			}
		})
	}
}

func TestTryResolvingToJavaExportDeduplicatesProvidersFromSameExport(t *testing.T) {
	t.Parallel()

	resolver, _ := recordTestProviderFiles(t, "", map[string]string{
		"exports": `java_export(name = "protos", exports = ["//protos:api", "//protos:service"])`,
		"protos": `
java_library(name = "api", srcs = ["Api.java"])
java_library(name = "service", srcs = ["Service.java"])
`,
	})

	results := []resolve.FindResult{
		{Label: label.New("", "protos", "api")},
		{Label: label.New("", "protos", "service")},
	}
	got := resolver.tryResolvingToJavaExport(results, "", label.New("", "consumer", "consumer"))
	want := []resolve.FindResult{{Label: label.New("", "exports", "protos")}}
	if resolver.lang.hasHadErrors {
		t.Fatal("same java_export was reported as multiple owners")
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("tryResolvingToJavaExport() = %v, want %v", got, want)
	}
}

func TestTryResolvingToJavaExportPreservesUncoveredOwners(t *testing.T) {
	resolver, _ := recordTestProviderFiles(t, "", map[string]string{
		"exports": `java_export(name = "protos", exports = ["//protos:api"])`,
		"protos":  `java_library(name = "api", srcs = ["Api.java"])`,
		"schemas": `java_library(name = "extra_provider", srcs = ["Extra.java"])`,
	})

	results := []resolve.FindResult{
		{Label: label.New("", "protos", "api")},
		{Label: label.New("", "schemas", "extra_provider")},
	}
	got := resolver.tryResolvingToJavaExport(results, "", label.New("", "consumer", "consumer"))
	want := []resolve.FindResult{
		{Label: label.New("", "exports", "protos")},
		{Label: label.New("", "schemas", "extra_provider")},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("tryResolvingToJavaExport() = %v, want %v", got, want)
	}
}

func TestTryResolvingToJavaExportKeepsDistinctExportsAmbiguous(t *testing.T) {
	t.Parallel()

	resolver, _ := recordTestProviderFiles(t, "", map[string]string{
		"exports": `
java_export(name = "api")
java_export(name = "service")
`,
	})

	results := []resolve.FindResult{
		{Label: label.New("", "exports", "api")},
		{Label: label.New("", "exports", "service")},
	}
	got := resolver.tryResolvingToJavaExport(results, "", label.New("", "consumer", "consumer"))
	if resolver.lang.hasHadErrors {
		t.Fatal("distinct java_exports terminated resolution before exact-class fallback")
	}
	if !reflect.DeepEqual(got, results) {
		t.Fatalf("tryResolvingToJavaExport() = %v, want all distinct exports %v", got, results)
	}
}

func TestPackageWithDistinctJavaExportsFallsBackToExactClass(t *testing.T) {
	t.Parallel()

	c, langs, _ := testConfig(t)
	lang := langs[1].(*javaLang)
	jr := lang.Resolver
	for _, tc := range []struct {
		pkg      string
		export   string
		provider string
	}{
		{pkg: "a", export: "api_export", provider: "message"},
		{pkg: "b", export: "service_export", provider: "message"},
	} {
		content := fmt.Sprintf("java_export(name = %q, exports = [%q])\njava_library(name = %q, srcs = [\"Message.java\"])\n", tc.export, ":"+tc.provider, tc.provider)
		file, err := rule.LoadData(tc.pkg+"/BUILD.bazel", tc.pkg, []byte(content))
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range file.Rules {
			jr.Imports(c, r, file)
		}
	}
	jr.ensureProviders(c)

	resolvers, extensions := InitTestResolversAndExtensions(langs)
	pkg := types.NewPackageName("com.example.generated")
	className := types.NewClassName(pkg, "Message")
	aProvider := label.New("", "a", "message")
	bProvider := label.New("", "b", "message")
	extensions = append(extensions, &fakeMultiClassCrossResolver{
		classToLabels: map[string][]label.Label{
			pkg.Name:                            {aProvider, bProvider},
			className.FullyQualifiedClassName(): {aProvider},
		},
	})
	ix := resolve.NewRuleIndex(resolvers.Resolver, extensions...)
	ix.Finish()

	consumer := rule.NewRule("java_library", "consumer")
	packageConfig := javaconfig.New(".")
	packageConfig.SetResolveToJavaExports(true)
	jr.populateAttr(
		c, packageConfig, consumer, "deps", testPackageNames(pkg), testClassNames(className),
		ix, false, label.New("", "consumer", "consumer"), testPackageNames(),
	)
	if lang.hasHadErrors {
		t.Fatal("multiple package exports terminated resolution before exact-class fallback")
	}
	if got, want := consumer.AttrStrings("deps"), []string{"//a:api_export"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("deps = %v, want exact class export %v", got, want)
	}
}

func TestPackageFallbackPrefersExportForUniqueClassProvider(t *testing.T) {
	c, langs, _ := testConfig(t)
	lang := langs[1].(*javaLang)
	pkg := types.NewPackageName("com.example.shared")
	exportedClass := types.NewClassName(pkg, "Exported")
	otherClass := types.NewClassName(pkg, "Other")

	exportedFile, err := rule.LoadData("a/BUILD.bazel", "a", []byte(`
java_export(name = "published", exports = [":provider"])
java_library(name = "provider", srcs = ["Provider.java"], _packages = ["com.example.shared"])
`))
	if err != nil {
		t.Fatal(err)
	}
	exportedProvider := exportedFile.Rules[1]
	setPackagesPrivateAttr(exportedProvider)
	exportedProvider.SetPrivateAttr(classesKey, []types.ClassName{exportedClass})

	otherFile, err := rule.LoadData("b/BUILD.bazel", "b", []byte(`
java_library(name = "provider", srcs = ["Provider.java"], _packages = ["com.example.shared"])
`))
	if err != nil {
		t.Fatal(err)
	}
	otherProvider := otherFile.Rules[0]
	setPackagesPrivateAttr(otherProvider)
	otherProvider.SetPrivateAttr(classesKey, []types.ClassName{otherClass})

	resolvers, extensions := InitTestResolversAndExtensions(langs)
	index := resolve.NewRuleIndex(resolvers.Resolver, extensions...)
	index.AddRule(c, exportedFile.Rules[0], exportedFile)
	index.AddRule(c, exportedProvider, exportedFile)
	index.AddRule(c, otherProvider, otherFile)
	index.Finish()
	jr := lang.Resolver
	jr.ensureProviders(c)

	consumer := rule.NewRule("java_library", "consumer")
	packageConfig := javaconfig.New(".")
	packageConfig.SetResolveToJavaExports(true)
	jr.populateAttr(
		c, packageConfig, consumer, "deps", testPackageNames(pkg), testClassNames(exportedClass),
		index, false, label.New("", "consumer", "consumer"), testPackageNames(),
	)
	if got, want := consumer.AttrStrings("deps"), []string{"//a:published"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("deps = %v, want exported dependency %v", got, want)
	}
}

func TestResolveSingleClassPreservesUniqueProvider(t *testing.T) {
	c, langs, _ := testConfig(t)
	lang := langs[1].(*javaLang)
	jr := lang.Resolver
	javaPackage := types.NewPackageName("com.example.library")
	className := types.NewClassName(javaPackage, "Provider")
	provider := label.New("", "library/internal", "provider")

	exportFile, err := rule.LoadData("library/BUILD.bazel", "library", []byte(`
java_export(
    name = "library",
    exports = [
        "//library/consumer",
        "//library/internal:provider",
    ],
)
`))
	if err != nil {
		t.Fatal(err)
	}
	providerFile, err := rule.LoadData("library/internal/BUILD.bazel", "library/internal", []byte(`
java_library(
    name = "provider",
    srcs = ["Provider.java"],
    _packages = ["com.example.library"],
)
`))
	if err != nil {
		t.Fatal(err)
	}
	setPackagesPrivateAttr(providerFile.Rules[0])
	providerFile.Rules[0].SetPrivateAttr(classesKey, []types.ClassName{className})
	consumerFile, err := rule.LoadData("library/consumer/BUILD.bazel", "library/consumer", []byte(`
java_library(name = "consumer", srcs = ["Consumer.java"])
`))
	if err != nil {
		t.Fatal(err)
	}

	jr.Imports(c, exportFile.Rules[0], exportFile)
	jr.Imports(c, providerFile.Rules[0], providerFile)
	jr.Imports(c, consumerFile.Rules[0], consumerFile)
	jr.ensureProviders(c)

	for name, tc := range map[string]struct {
		from label.Label
		want label.Label
	}{
		"cross-artifact dependency projects to export": {
			from: label.New("", "other", "consumer"),
			want: label.New("", "library", "library"),
		},
		"same-artifact dependency stays fine-grained": {
			from: label.New("", "library/consumer", "consumer"),
			want: provider,
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, _ := jr.resolveProviderClass(
				c,
				javaconfig.New("."),
				className,
				nil,
				tc.from,
				false,
				nil,
			)
			if got != tc.want {
				t.Errorf("resolveProviderClass() = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestPopulateAttrPreservesUniqueProviderDependencies(t *testing.T) {
	c, langs, _ := testConfig(t)
	lang := langs[1].(*javaLang)
	javaPackage := types.NewPackageName("com.example.library")
	className := types.NewClassName(javaPackage, "Provider")

	providerFile, err := rule.LoadData("library/internal/BUILD.bazel", "library/internal", []byte(`
java_library(
    name = "provider",
    srcs = ["Provider.java"],
    _packages = ["com.example.library"],
)
`))
	if err != nil {
		t.Fatal(err)
	}
	provider := providerFile.Rules[0]
	setPackagesPrivateAttr(provider)
	provider.SetPrivateAttr(classesKey, []types.ClassName{className})

	exportFile, err := rule.LoadData("library/BUILD.bazel", "library", []byte(`
java_export(
    name = "library",
    exports = [
        "//library/consumer",
        "//library/internal:provider",
    ],
)
`))
	if err != nil {
		t.Fatal(err)
	}

	resolvers, extensions := InitTestResolversAndExtensions(langs)
	index := resolve.NewRuleIndex(resolvers.Resolver, extensions...)
	index.AddRule(c, exportFile.Rules[0], exportFile)
	index.AddRule(c, provider, providerFile)
	index.Finish()
	jr := lang.Resolver
	jr.ensureProviders(c)

	for name, tc := range map[string]struct {
		from label.Label
		want []string
	}{
		"cross-artifact dependency projects to export": {
			from: label.New("", "other", "consumer"),
			want: []string{"//generated:proto", "//library"},
		},
		"same-artifact dependency stays fine-grained": {
			from: label.New("", "library/consumer", "consumer"),
			want: []string{"//generated:proto", "//library/internal:provider"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			consumer := rule.NewRule("java_library", "consumer")
			consumer.SetAttr("deps", []string{
				"//generated:proto",
				"//library/internal:provider",
			})
			jr.populateAttr(
				c,
				javaconfig.New("."),
				consumer,
				"deps",
				testPackageNames(javaPackage),
				testClassNames(className),
				index,
				true,
				tc.from,
				testPackageNames(),
			)
			if got := consumer.AttrStrings("deps"); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("deps = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestTryResolvingToJavaExportKeepsSourceBearingExportOnce(t *testing.T) {
	resolver, _ := recordTestProviderFiles(t, "", map[string]string{
		"lib": `
java_export(name = "export", srcs = ["Export.java"], exports = [":library"])
java_library(name = "library", srcs = ["Library.java"])
`,
	})
	results := []resolve.FindResult{
		{Label: label.New("", "lib", "export")},
		{Label: label.New("", "lib", "library")},
	}
	got := resolver.tryResolvingToJavaExport(results, "", label.New("", "consumer", "consumer"))
	want := []resolve.FindResult{{Label: label.New("", "lib", "export")}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("tryResolvingToJavaExport() = %v, want one source-bearing export %v", got, want)
	}
}

func TestPackageResolveOverridesRemainAuthoritative(t *testing.T) {
	for name, extraDirective := range map[string]string{
		"package overrides Maven fallback":       "",
		"class override refines package default": "# gazelle:resolve java com.example.api.Client //generated:specific_client",
	} {
		t.Run(name, func(t *testing.T) {
			c, langs, configurers := testConfig(t)
			file, err := rule.LoadData("BUILD.bazel", "", []byte(
				"# gazelle:resolve java com.example.api //generated:client\n"+extraDirective+"\n",
			))
			if err != nil {
				t.Fatal(err)
			}
			for _, configurer := range configurers {
				configurer.Configure(c, "", file)
			}
			resolvers, extensions := InitTestResolversAndExtensions(langs)
			lang := langs[1].(*javaLang)
			lang.mavenResolver = prefixMavenResolver{
				"com.example.api": label.New("maven", "", "api_proto"),
			}
			index := resolve.NewRuleIndex(resolvers.Resolver, extensions...)
			index.Finish()
			pkg := types.NewPackageName("com.example.api")
			classes := sorted_set.NewSortedSetFn([]types.ClassName{
				types.NewClassName(pkg, "Client"),
				types.NewClassName(pkg, "Message"),
			}, types.ClassNameLess)
			consumer := rule.NewRule("java_library", "consumer")
			configs := c.Exts[languageName].(javaconfig.Configs)
			lang.Resolver.populateAttr(
				c, configs[""], consumer, "deps", stringsToPackageNames([]string{pkg.Name}),
				classes, index, false, label.New("", "consumer", "consumer"), stringsToPackageNames(nil),
			)
			want := []string{"//generated:client"}
			if extraDirective != "" {
				want = append(want, "//generated:specific_client")
			}
			if got := consumer.AttrStrings("deps"); !reflect.DeepEqual(got, want) {
				t.Fatalf("deps = %v, want %v", got, want)
			}
		})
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
				PackageNames:         testPackageNames(),
				AnnotationProcessors: testClassNames(*processor),
			}
			consumer := rule.NewRule("java_library", "consumer")
			configs := c.Exts[languageName].(javaconfig.Configs)
			lang.Resolver.populatePluginsAttr(
				c, index, input, configs[""], label.New("", "consumer", "consumer"), false, consumer,
			)
			if got := consumer.AttrStrings("plugins"); !reflect.DeepEqual(got, []string{tc.want}) {
				t.Fatalf("plugins = %v, want [%s]", got, tc.want)
			}
		})
	}
}

func TestClassOverridePackagePrefersWorkspaceClassesOverMaven(t *testing.T) {
	c, langs, configurers := testConfig(t)
	directives, err := rule.LoadData("BUILD.bazel", "", []byte(
		"# gazelle:resolve java com.example.shared.Overridden //generated:overridden\n",
	))
	if err != nil {
		t.Fatal(err)
	}
	for _, configurer := range configurers {
		configurer.Configure(c, "", directives)
	}

	javaPackage := types.NewPackageName("com.example.shared")
	localClass := types.NewClassName(javaPackage, "LocalPublished")
	providerFile, err := rule.LoadData("library/internal/BUILD.bazel", "library/internal", []byte(`
java_library(
    name = "provider",
    srcs = ["Provider.java"],
    _packages = ["com.example.shared"],
)
`))
	if err != nil {
		t.Fatal(err)
	}
	provider := providerFile.Rules[0]
	setPackagesPrivateAttr(provider)
	provider.SetPrivateAttr(classesKey, []types.ClassName{localClass})

	lang := langs[1].(*javaLang)
	exportFile, err := rule.LoadData("library/BUILD.bazel", "library", []byte(`
java_export(
    name = "library",
    exports = ["//library/internal:provider"],
)
`))
	if err != nil {
		t.Fatal(err)
	}

	resolvers, extensions := InitTestResolversAndExtensions(langs)
	lang.mavenResolver = &mixedOverrideMavenResolver{classToLabel: map[string]label.Label{
		"com.example.shared.LocalPublished": label.New("maven", "", "com_example_library"),
		"com.example.shared.MavenOnly":      label.New("maven", "", "com_example_external"),
		"com.example.shared.Overridden":     label.New("maven", "", "com_example_overridden"),
	}}
	index := resolve.NewRuleIndex(resolvers.Resolver, extensions...)
	index.AddRule(c, exportFile.Rules[0], exportFile)
	index.AddRule(c, provider, providerFile)
	index.Finish()
	jr := lang.Resolver
	jr.ensureProviders(c)

	consumer := rule.NewRule("java_library", "consumer")
	packageConfig := javaconfig.New(".")
	packageConfig.SetResolveToJavaExports(true)
	jr.populateAttr(
		c,
		packageConfig,
		consumer,
		"deps",
		testPackageNames(javaPackage),
		testClassNames(
			localClass,
			types.NewClassName(javaPackage, "MavenOnly"),
			types.NewClassName(javaPackage, "Overridden"),
		),
		index,
		false,
		label.New("", "consumer", "consumer"),
		testPackageNames(),
	)

	want := []string{
		"//generated:overridden",
		"//library",
		"@maven//:com_example_external",
	}
	if got := consumer.AttrStrings("deps"); !reflect.DeepEqual(got, want) {
		t.Fatalf("deps = %v, want %v", got, want)
	}
}

type mixedOverrideMavenResolver struct {
	classToLabel map[string]label.Label
}

func (r *mixedOverrideMavenResolver) Resolve(pkg types.PackageName, _ map[string]struct{}, _ string) (label.Label, error) {
	return label.NoLabel, &maven.NoExternalImportsError{PackageName: pkg.Name}
}

func (r *mixedOverrideMavenResolver) ResolveClass(className types.ClassName, _ map[string]struct{}, _ string) (label.Label, error) {
	return r.classToLabel[className.FullyQualifiedClassName()], nil
}

func TestSetLabelAttrIncludingExistingValuesPreservesGeneratedAndInferredLabels(t *testing.T) {
	r := rule.NewRule("java_library", "app")
	r.SetAttr("deps", []string{":proto"})
	labels := sorted_set.NewSortedSetFn(
		[]label.Label{label.New("maven", "", "joda_time_joda_time")},
		sorted_set.LabelLess,
	)

	setLabelAttrIncludingExistingValues(r, "deps", labels)

	want := []string{":proto", "@maven//:joda_time_joda_time"}
	if got := r.AttrStrings("deps"); !reflect.DeepEqual(got, want) {
		t.Errorf("deps mismatch:\n got: %v\nwant: %v", got, want)
	}
}

func TestSetManagedLabelAttrReplacesASTExpression(t *testing.T) {
	r := rule.NewRule("java_library", "app")
	oldExpr := &bzl.ListExpr{List: []bzl.Expr{
		&bzl.StringExpr{Value: "@maven//:org_jruby_jruby_complete"},
	}}
	r.SetAttr("deps", oldExpr)
	labels := sorted_set.NewSortedSetFn(
		[]label.Label{label.New("maven", "", "joda_time_joda_time")},
		sorted_set.LabelLess,
	)

	setManagedLabelAttr(r, "deps", labels)

	if got := r.Attr("deps"); got == oldExpr {
		t.Fatal("deps still references the destination AST expression")
	}
	want := []string{"@maven//:joda_time_joda_time"}
	if got := r.AttrStrings("deps"); !reflect.DeepEqual(got, want) {
		t.Errorf("deps mismatch:\n got: %v\nwant: %v", got, want)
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

func TestResolveSingleClassPrefersSelfCandidate(t *testing.T) {
	javaPackage := types.NewPackageName("com.example.duplicate")
	className := types.NewClassName(javaPackage, "Duplicate")

	for name, from := range map[string]label.Label{
		"explicit current repository spelling": label.New("java", "consumer", "app"),
		"absolute workspace spelling":          label.New("", "consumer", "app"),
	} {
		t.Run(name, func(t *testing.T) {
			c, langs, _ := testConfig(t)
			c.RepoName = "java"
			jr := langs[1].(*javaLang).Resolver
			for _, spec := range []struct{ pkg, name string }{
				{pkg: "consumer", name: "app"},
				{pkg: "provider_b", name: "lib"},
			} {
				file, err := rule.LoadData(spec.pkg+"/BUILD.bazel", spec.pkg, []byte(fmt.Sprintf(`
java_library(name = %q, srcs = ["Duplicate.java"], _packages = ["com.example.duplicate"])
`, spec.name)))
				if err != nil {
					t.Fatal(err)
				}
				setPackagesPrivateAttr(file.Rules[0])
				file.Rules[0].SetPrivateAttr(classesKey, []types.ClassName{className})
				jr.Imports(c, file.Rules[0], file)
			}
			jr.ensureProviders(c)

			consumer := rule.NewRule("java_library", "app")
			consumer.SetAttr("deps", []string{"@java//provider_b:lib"})
			preferences := collectExistingLabelPreferences(consumer, "deps", c.RepoName, from)

			got, _ := jr.resolveProviderClass(
				c,
				javaconfig.New("."),
				className,
				nil,
				from,
				false,
				preferences,
			)
			if got != label.NoLabel {
				t.Errorf("resolveProviderClass() = %s, want ambiguity (NoLabel) so self participates in diagnosis", got)
			}
		})
	}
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

func TestResolveSingleClassPrefersConsumerExistingCandidate(t *testing.T) {
	javaPackage := types.NewPackageName("com.example.duplicate")
	className := types.NewClassName(javaPackage, "Duplicate")
	from := label.New("java", "consumer", "app")

	for name, tc := range map[string]struct {
		existing []string
		want     label.Label
	}{
		"relative native edge selects candidate": {
			existing: []string{":provider_a"},
			want:     label.Label{Pkg: "consumer", Name: "provider_a", Relative: true},
		},
		"explicit current repository edge selects candidate": {
			existing: []string{"@java//provider_b:lib"},
			want:     label.New("", "provider_b", "lib"),
		},
		"no existing edge remains ambiguous": {
			want: label.NoLabel,
		},
		"stale non-candidate edge remains ambiguous": {
			existing: []string{"//stale:lib"},
			want:     label.NoLabel,
		},
		"multiple matching existing edges remain ambiguous": {
			existing: []string{":provider_a", "//provider_b:lib"},
			want:     label.NoLabel,
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, langs, _ := testConfig(t)
			c.RepoName = "java"
			jr := langs[1].(*javaLang).Resolver
			for _, spec := range []struct{ pkg, name string }{
				{pkg: "consumer", name: "provider_a"},
				{pkg: "provider_b", name: "lib"},
			} {
				file, err := rule.LoadData(spec.pkg+"/BUILD.bazel", spec.pkg, []byte(fmt.Sprintf(`
java_library(name = %q, srcs = ["Duplicate.java"], _packages = ["com.example.duplicate"])
`, spec.name)))
				if err != nil {
					t.Fatal(err)
				}
				setPackagesPrivateAttr(file.Rules[0])
				file.Rules[0].SetPrivateAttr(classesKey, []types.ClassName{className})
				jr.Imports(c, file.Rules[0], file)
			}
			jr.ensureProviders(c)

			consumer := rule.NewRule("java_library", "app")
			if len(tc.existing) > 0 {
				consumer.SetAttr("deps", tc.existing)
			}
			preferences := collectExistingLabelPreferences(consumer, "deps", c.RepoName, from)

			got, _ := jr.resolveProviderClass(
				c,
				javaconfig.New("."),
				className,
				nil,
				from,
				false,
				preferences,
			)
			if got != tc.want {
				t.Errorf("resolveProviderClass() = %s, want %s", got, tc.want)
			}
		})
	}
}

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

func TestKotlinExportsAreAlsoCompileDeps(t *testing.T) {
	c, langs, _ := testConfig(t)
	mrslv, exts := InitTestResolversAndExtensions(langs)
	ix := resolve.NewRuleIndex(mrslv.Resolver, exts...)
	ix.Finish()

	r := rule.NewRule("kt_jvm_library", "consumer")
	r.SetAttr("srcs", []string{"Consumer.kt"})
	emptyPackages := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
	emptyClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
	exportedPackages := sorted_set.NewSortedSetFn(
		[]types.PackageName{types.NewPackageName("com.google.common.primitives")},
		types.PackageNameLess,
	)
	resolveInput := types.ResolveInput{
		PackageNames:         emptyPackages,
		ImportedPackageNames: emptyPackages,
		ImportedClasses:      emptyClasses,
		ExportedPackageNames: exportedPackages,
		ExportedClassNames:   emptyClasses,
		AnnotationProcessors: emptyClasses,
	}

	mrslv.Resolver(r, "").Resolve(
		c,
		ix,
		testRemoteCache(nil),
		r,
		resolveInput,
		label.New("", "", r.Name()),
	)

	want := []string{"@maven//:com_google_guava_guava"}
	if got := r.AttrStrings("exports"); !reflect.DeepEqual(got, want) {
		t.Errorf("exports mismatch:\n got: %v\nwant: %v", got, want)
	}
	if got := r.AttrStrings("deps"); !reflect.DeepEqual(got, want) {
		t.Errorf("deps mismatch:\n got: %v\nwant: %v", got, want)
	}
}

func TestKotlinMavenCompileCompanions(t *testing.T) {
	tests := []struct {
		name          string
		kind          string
		src           string
		importedClass string
		wantDeps      []string
		wantNoErrors  bool
	}{
		{
			name:          "exact JVM-owned top-level function",
			kind:          "kt_jvm_library",
			src:           "Consumer.kt",
			importedClass: "io.mockk.every",
			wantDeps: []string{
				"@maven//:io_mockk_mockk_dsl_jvm",
				"@maven//:io_mockk_mockk_jvm",
			},
		},
		{
			name:         "package-only wildcard import",
			kind:         "kt_jvm_library",
			src:          "Consumer.kt",
			wantNoErrors: true,
			wantDeps: []string{
				"@maven//:io_mockk_mockk_dsl_jvm",
				"@maven//:io_mockk_mockk_jvm",
			},
		},
		{
			name:          "DSL-owned symbol does not pull JVM artifact backwards",
			kind:          "kt_jvm_library",
			src:           "Consumer.kt",
			importedClass: "io.mockk.Runs",
			wantDeps:      []string{"@maven//:io_mockk_mockk_dsl_jvm"},
		},
		{
			name:          "Java resolution is unchanged",
			kind:          "java_library",
			src:           "Consumer.java",
			importedClass: "io.mockk.every",
			wantDeps:      []string{"@maven//:io_mockk_mockk_jvm"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, langs, _ := testConfig(t)
			mrslv, exts := InitTestResolversAndExtensions(langs)
			var javaLanguage *javaLang
			for _, lang := range langs {
				if l, ok := lang.(*javaLang); ok {
					javaLanguage = l
					break
				}
			}
			if javaLanguage == nil {
				t.Fatal("Java language not initialized")
			}
			javaLanguage.mavenResolver = &mockKCompileResolver{}

			ix := resolve.NewRuleIndex(mrslv.Resolver, exts...)
			ix.Finish()
			r := rule.NewRule(tc.kind, "consumer")
			r.SetAttr("srcs", []string{tc.src})
			emptyPackages := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
			importedPackages := sorted_set.NewSortedSetFn(
				[]types.PackageName{types.NewPackageName("io.mockk")},
				types.PackageNameLess,
			)
			emptyClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
			importedClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
			if tc.importedClass != "" {
				className, err := types.ParseClassName(tc.importedClass)
				if err != nil {
					t.Fatal(err)
				}
				importedClasses.Add(*className)
			}
			resolveInput := types.ResolveInput{
				PackageNames:         emptyPackages,
				ImportedPackageNames: importedPackages,
				ImportedClasses:      importedClasses,
				ExportedPackageNames: emptyPackages,
				ExportedClassNames:   emptyClasses,
				AnnotationProcessors: emptyClasses,
			}

			mrslv.Resolver(r, "").Resolve(
				c,
				ix,
				testRemoteCache(nil),
				r,
				resolveInput,
				label.New("", "", r.Name()),
			)

			if got := r.AttrStrings("deps"); !reflect.DeepEqual(got, tc.wantDeps) {
				t.Errorf("deps mismatch:\n got: %v\nwant: %v", got, tc.wantDeps)
			}
			if tc.wantNoErrors && javaLanguage.hasHadErrors {
				t.Error("package-only compile group was reported as unresolved")
			}
		})
	}
}

type mockKCompileResolver struct{}

func (*mockKCompileResolver) Resolve(pkg types.PackageName, excludedArtifacts map[string]struct{}, mavenRepositoryName string) (label.Label, error) {
	if pkg.Name == "io.mockk" {
		return label.NoLabel, &maven.MultipleExternalImportsError{
			PackageName: pkg.Name,
			PossiblePackages: []string{
				"@maven//:io_mockk_mockk_dsl_jvm",
				"@maven//:io_mockk_mockk_jvm",
			},
		}
	}
	return label.NoLabel, &maven.NoExternalImportsError{PackageName: pkg.Name}
}

func (*mockKCompileResolver) ResolveClass(className types.ClassName, excludedArtifacts map[string]struct{}, mavenRepositoryName string) (label.Label, error) {
	switch className.FullyQualifiedClassName() {
	case "io.mockk.every", "io.mockk.MockKAnnotations":
		return label.New(mavenRepositoryName, "", "io_mockk_mockk_jvm"), nil
	case "io.mockk.Runs", "io.mockk.MockKStubScope":
		return label.New(mavenRepositoryName, "", "io_mockk_mockk_dsl_jvm"), nil
	default:
		return label.NoLabel, nil
	}
}

func (*mockKCompileResolver) ResolveCompilePackage(pkg types.PackageName, excludedArtifacts map[string]struct{}, mavenRepositoryName string) ([]label.Label, error) {
	if pkg.Name != "io.mockk" {
		return nil, &maven.NoExternalImportsError{PackageName: pkg.Name}
	}
	return []label.Label{
		label.New(mavenRepositoryName, "", "io_mockk_mockk_jvm"),
		label.New(mavenRepositoryName, "", "io_mockk_mockk_dsl_jvm"),
	}, nil
}

func (*mockKCompileResolver) CompileCompanions(pkg types.PackageName, selected []label.Label, excludedArtifacts map[string]struct{}, mavenRepositoryName string) []label.Label {
	if pkg.Name != "io.mockk" {
		return nil
	}
	dsl := label.New(mavenRepositoryName, "", "io_mockk_mockk_dsl_jvm")
	jvm := label.New(mavenRepositoryName, "", "io_mockk_mockk_jvm")
	for _, l := range selected {
		if l == jvm {
			return []label.Label{jvm, dsl}
		}
	}
	for _, l := range selected {
		if l == dsl {
			return []label.Label{dsl}
		}
	}
	return nil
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
	javaLangInstance := l.(*javaLang)
	javaLangInstance.mavenResolver = &testResolver{}
	t.Cleanup(func() {
		if javaLangInstance.parser != nil && javaLangInstance.parser.ServerManager() != nil {
			javaLangInstance.parser.ServerManager().Shutdown()
		}
	})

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

func TestKotlinReflectStdlibAndSyntheticKFunctionResolution(t *testing.T) {
	c, _, _ := testConfig(t)
	javaLangImpl := &javaLang{mavenResolver: NewTestMavenResolver()}
	jr := NewResolver(javaLangImpl)
	ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return jr })
	pc := javaconfig.New(".")

	kClass := mustParseResolveClass(t, "kotlin.reflect.KClass")
	kFunction := mustParseResolveClass(t, "kotlin.reflect.KFunction3")
	kClasses := mustParseResolveClass(t, "kotlin.reflect.full.KClasses")

	t.Run("synthetic KFunction3 routes to kotlin-reflect", func(t *testing.T) {
		r := rule.NewRule("kt_jvm_library", "consumer")
		r.SetAttr("srcs", []string{"Consumer.kt"})
		jr.populateAttr(
			c, pc, r, "deps",
			sorted_set.NewSortedSetFn([]types.PackageName{kClass.PackageName()}, types.PackageNameLess),
			sorted_set.NewSortedSetFn([]types.ClassName{kClass, kFunction}, types.ClassNameLess),
			ix, false, label.New("", "app", "consumer"), nil,
		)
		wantReflect := maven.LabelFromArtifact("maven", "org.jetbrains.kotlin:kotlin-reflect").String()
		if gotDeps := r.AttrStrings("deps"); !reflect.DeepEqual(gotDeps, []string{wantReflect}) {
			t.Fatalf("deps for KClass + KFunction3 = %v, want [%s]", gotDeps, wantReflect)
		}
		if javaLangImpl.hasHadErrors {
			t.Fatal("expected no resolution errors for KClass + KFunction3")
		}
	})

	t.Run("root kotlin.reflect.KClass stays implicit stdlib", func(t *testing.T) {
		rStdlib := rule.NewRule("kt_jvm_library", "stdlib_only")
		rStdlib.SetAttr("srcs", []string{"StdlibOnly.kt"})
		jr.populateAttr(
			c, pc, rStdlib, "deps",
			sorted_set.NewSortedSetFn([]types.PackageName{kClass.PackageName()}, types.PackageNameLess),
			sorted_set.NewSortedSetFn([]types.ClassName{kClass}, types.ClassNameLess),
			ix, false, label.New("", "app", "stdlib_only"), nil,
		)
		if got := rStdlib.AttrStrings("deps"); len(got) != 0 {
			t.Fatalf("deps for KClass alone = %v, want empty", got)
		}
	})

	t.Run("kotlin.reflect.full is not implicit stdlib", func(t *testing.T) {
		if jr.implicitProviderClass(true, label.New("", "app", "consumer"), "deps", kClasses) {
			t.Fatal("expected kotlin.reflect.full.KClasses not to be implicit stdlib")
		}
	})
}

func mustParseResolveClass(t *testing.T, fqn string) types.ClassName {
	t.Helper()
	parsed, err := types.ParseClassName(fqn)
	if err != nil {
		t.Fatal(err)
	}
	return *parsed
}

func TestUppercasePackageEnclosingAndOverrideResolution(t *testing.T) {
	c, _, _ := testConfig(t)
	wantWidget := label.New("", "vendor", "widget")
	wantPkg := label.New("", "vendor", "api")

	c.Repos = nil
	c.Exts[languageName] = javaconfig.New(".")
	// Class override on com.Example.api.Widget should match nested com.Example.api.Widget.Builder.
	// Package override on com.Example.api should match com.Example.api.Helper.
	widgetNested, err := types.ParseClassName("com.Example.api.Widget.Builder")
	if err != nil {
		t.Fatal(err)
	}
	helperClass, err := types.ParseClassName("com.Example.api.Helper")
	if err != nil {
		t.Fatal(err)
	}

	directives := []rule.Directive{
		{Key: "resolve", Value: "java com.Example.api.Widget //vendor:widget"},
		{Key: "resolve", Value: "java com.Example.api //vendor:api"},
	}
	// Apply resolve directives via standard Gazelle config override map.
	resolveConfigurer := &resolve.Configurer{}
	resolveConfigurer.Configure(c, "", &rule.File{Directives: directives})

	if got, found := findClassRuleWithOverride(c, *widgetNested); !found || got != wantWidget {
		t.Fatalf("findClassRuleWithOverride(%q) = (%s, %v), want (%s, true)", widgetNested.FullyQualifiedClassName(), got, found, wantWidget)
	}
	if got, found := findPackageRuleWithOverride(c, *helperClass); !found || got != wantPkg {
		t.Fatalf("findPackageRuleWithOverride(%q) = (%s, %v), want (%s, true)", helperClass.FullyQualifiedClassName(), got, found, wantPkg)
	}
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
	httpRule.SetPrivateAttr(classesKey, []types.ClassName{
		types.NewClassName(javaPackage, "Http"),
		types.NewClassName(javaPackage, "Request"),
	})
	ix.AddRule(c, httpRule, httpFile)

	sawmillRule := sawmillFile.Rules[0]
	setPackagesPrivateAttr(sawmillRule)
	sawmillLabel := label.New("", pkg, "sawmill_raw_http_request_java_library")
	sawmillRule.SetPrivateAttr(classesKey, []types.ClassName{
		types.NewClassName(javaPackage, "SawmillRawHttpRequest"),
	})
	ix.AddRule(c, sawmillRule, sawmillFile)

	ix.Finish()

	importSpec := resolve.ImportSpec{Lang: "java", Imp: javaPackage.Name}
	matches := ix.FindRulesByImportWithConfig(c, importSpec, "java")
	if len(matches) != 2 {
		t.Fatalf("expected 2 providers for the package, got %d", len(matches))
	}

	resolver := javaLangInstance.Resolver
	resolver.ensureProviders(c)
	from := label.New("", "consumer", "consumer")
	pc := javaconfig.New(".")

	for class, want := range map[string]label.Label{
		"Http":                  httpLabel,
		"Request":               httpLabel,
		"SawmillRawHttpRequest": sawmillLabel,
	} {
		got, _ := resolver.resolveProviderClass(c, pc, types.NewClassName(javaPackage, class), ix, from, false, nil)
		if got != want {
			t.Errorf("%s should resolve to %s, got %s", class, want, got)
		}
	}
}

func TestPackageClassIndexUsesTestSuiteHelperLibrary(t *testing.T) {
	c, langs, _ := testConfig(t)
	mrslv, exts := InitTestResolversAndExtensions(langs)
	ix := resolve.NewRuleIndex(mrslv.Resolver, exts...)

	const pkg = "tests/helpers"
	const suiteName = "helpers-tests"
	javaPackage := types.NewPackageName("com.example.testing")
	buildPath := filepath.Join(filepath.FromSlash(pkg), "BUILD.bazel")
	file, err := rule.LoadData(buildPath, pkg, []byte(`java_test_suite(name = "helpers-tests")`))
	if err != nil {
		t.Fatal(err)
	}
	suiteRule := file.Rules[0]
	suiteRule.SetPrivateAttr(packagesKey, []types.ResolvableJavaPackage{
		*types.NewResolvableJavaPackage(javaPackage, true, true),
	})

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

	helperLabel := label.New("", pkg, testHelperLibname(suiteName))
	suiteRule.SetPrivateAttr(testSuiteHelperClassesKey, []types.ClassName{types.NewClassName(javaPackage, "TestHelper")})
	ix.AddRule(c, suiteRule, file)
	ix.Finish()

	resolver := javaLangInstance.Resolver
	resolver.ensureProviders(c)
	got, _ := resolver.resolveProviderClass(c, javaconfig.New("."), types.NewClassName(javaPackage, "TestHelper"), ix, label.New("", "tests/consumer", "consumer"), true, nil)
	if got != helperLabel {
		t.Fatalf("TestHelper provider = %s, want %s", got, helperLabel)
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

type fakeMultiClassCrossResolver struct {
	classToLabels map[string][]label.Label
}

func (f *fakeMultiClassCrossResolver) CrossResolve(c *config.Config, ix *resolve.RuleIndex, imp resolve.ImportSpec, lang string) []resolve.FindResult {
	if imp.Lang != languageName {
		return nil
	}
	var results []resolve.FindResult
	for _, l := range f.classToLabels[imp.Imp] {
		results = append(results, resolve.FindResult{Label: l})
	}
	return results
}

type fakeClassMavenResolver struct {
	maven.Resolver
	classToLabel map[string]label.Label
}

func (f *fakeClassMavenResolver) ResolveClass(className types.ClassName, _ map[string]struct{}, _ string) (label.Label, error) {
	return f.classToLabel[className.FullyQualifiedClassName()], nil
}

type fallbackClassMavenResolver struct {
	classLabel       label.Label
	classResolveCall int
}

func (*fallbackClassMavenResolver) Resolve(pkg types.PackageName, _ map[string]struct{}, _ string) (label.Label, error) {
	return label.NoLabel, &maven.NoExternalImportsError{PackageName: pkg.Name}
}

func (r *fallbackClassMavenResolver) ResolveClass(types.ClassName, map[string]struct{}, string) (label.Label, error) {
	r.classResolveCall++
	return r.classLabel, nil
}

func TestAmbiguousCrossResolverClassDoesNotFallThroughToMaven(t *testing.T) {
	c, langs, _ := testConfig(t)
	javaLang := langs[1].(*javaLang)
	mavenResolver := &fallbackClassMavenResolver{
		classLabel: label.New("maven", "", "unrelated_artifact"),
	}
	javaLang.mavenResolver = mavenResolver

	resolverByKind, extensions := InitTestResolversAndExtensions(langs)
	javaLang.mavenResolver = mavenResolver
	pkg := types.NewPackageName("com.example.generated")
	className := types.NewClassName(pkg, "Message")
	classImport := className.FullyQualifiedClassName()
	extensions = append(extensions, &fakeMultiClassCrossResolver{
		classToLabels: map[string][]label.Label{
			classImport: {
				label.New("schema", "generated", "message"),
				label.New("manifest", "generated", "message"),
			},
		},
	})
	ix := resolve.NewRuleIndex(resolverByKind.Resolver, extensions...)
	ix.Finish()

	consumer := rule.NewRule("java_library", "consumer")
	from := label.New("", "consumer", "consumer")
	packageConfig := c.Exts[languageName].(javaconfig.Configs)[""]
	javaLang.Resolver.populateAttr(
		c, packageConfig, consumer, "deps", testPackageNames(pkg), testClassNames(className),
		ix, false, from, testPackageNames(),
	)

	if got := consumer.AttrStrings("deps"); len(got) != 0 {
		t.Fatalf("deps = %v, want no unrelated Maven dependency", got)
	}
	if mavenResolver.classResolveCall != 0 {
		t.Fatalf("Maven ResolveClass called %d times after exact owners were ambiguous", mavenResolver.classResolveCall)
	}
}

func TestWorkspaceClassProviderWinsOverAmbiguousCrossResolverOwners(t *testing.T) {
	c, langs, _ := testConfig(t)
	lang := langs[1].(*javaLang)
	resolvers, extensions := InitTestResolversAndExtensions(langs)
	pkg := types.NewPackageName("com.example.generated")
	className := types.NewClassName(pkg, "Message")

	providerFile, err := rule.LoadData("workspace/BUILD.bazel", "workspace", []byte(`
java_library(name = "provider", _packages = ["com.example.generated"])
`))
	if err != nil {
		t.Fatal(err)
	}
	provider := providerFile.Rules[0]
	setPackagesPrivateAttr(provider)
	providerLabel := label.New("", "workspace", "provider")
	provider.SetPrivateAttr(classesKey, []types.ClassName{className})

	schemaOwner := label.New("schema", "generated", "message")
	manifestOwner := label.New("manifest", "generated", "message")
	extensions = append(extensions, &fakeMultiClassCrossResolver{
		classToLabels: map[string][]label.Label{
			pkg.Name:                            {schemaOwner, manifestOwner},
			className.FullyQualifiedClassName(): {schemaOwner, manifestOwner},
		},
	})
	ix := resolve.NewRuleIndex(resolvers.Resolver, extensions...)
	ix.AddRule(c, provider, providerFile)
	ix.Finish()

	jr := lang.Resolver
	jr.ensureProviders(c)
	got, ambiguous := jr.resolveProviderClass(
		c, javaconfig.New("."), className, ix,
		label.New("", "consumer", "consumer"), false, nil,
	)
	if ambiguous || got != providerLabel {
		t.Fatalf("resolveProviderClass() = (%s, %t), want (%s, false)", got, ambiguous, providerLabel)
	}

	consumer := rule.NewRule("java_library", "consumer")
	lang.Resolver.populateAttr(
		c, javaconfig.New("."), consumer, "deps", testPackageNames(pkg), testClassNames(className),
		ix, false, label.New("", "consumer", "consumer"), testPackageNames(),
	)
	if got, want := consumer.AttrStrings("deps"), []string{"//workspace:provider"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("deps = %v, want the unique workspace owner %v", got, want)
	}
	if lang.hasHadErrors {
		t.Fatal("a unique workspace provider was treated as an unresolved cross-resolver ambiguity")
	}
}

func TestCrossResolverDeduplicatesCurrentRepositoryAliases(t *testing.T) {
	c, langs, _ := testConfig(t)
	c.RepoName = "java"
	resolvers, extensions := InitTestResolversAndExtensions(langs)
	pkg := types.NewPackageName("com.example.generated")
	className := types.NewClassName(pkg, "Message")
	workspaceLabel := label.New("", "generated", "message")
	explicitRepoLabel := label.New("java", "generated", "message")
	extensions = append(extensions, &fakeMultiClassCrossResolver{
		classToLabels: map[string][]label.Label{
			className.FullyQualifiedClassName(): {explicitRepoLabel, workspaceLabel},
		},
	})
	ix := resolve.NewRuleIndex(resolvers.Resolver, extensions...)
	ix.Finish()

	lang := langs[1].(*javaLang)
	jr := lang.Resolver
	jr.ensureProviders(c)
	got, ambiguous := jr.resolveProviderClass(
		c, javaconfig.New("."), className, ix, label.New("", "consumer", "consumer"), false, nil,
	)
	if ambiguous || got != workspaceLabel {
		t.Fatalf("resolveProviderClass() = (%s, %t), want (%s, false)", got, ambiguous, workspaceLabel)
	}
}

func TestAmbiguousGeneratedClassesMarkResolutionFailure(t *testing.T) {
	for _, tc := range []struct {
		name           string
		resolvePackage bool
	}{
		{name: "split package with another resolved class", resolvePackage: true},
		{name: "consumer-owned package", resolvePackage: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, langs, _ := testConfig(t)
			lang := langs[1].(*javaLang)
			resolvers, extensions := InitTestResolversAndExtensions(langs)
			pkg := types.NewPackageName("com.example.generated")
			availableClass := types.NewClassName(pkg, "Available")
			ambiguousClass := types.NewClassName(pkg, "Ambiguous")
			availableOwner := label.New("wire", "", "available")
			schemaOwner := label.New("schema", "generated", "ambiguous")
			manifestOwner := label.New("manifest", "generated", "ambiguous")
			classToLabels := map[string][]label.Label{
				availableClass.FullyQualifiedClassName(): {availableOwner},
				ambiguousClass.FullyQualifiedClassName(): {schemaOwner, manifestOwner},
			}
			if tc.resolvePackage {
				classToLabels[pkg.Name] = []label.Label{schemaOwner, manifestOwner}
			}
			extensions = append(extensions, &fakeMultiClassCrossResolver{classToLabels: classToLabels})
			ix := resolve.NewRuleIndex(resolvers.Resolver, extensions...)
			ix.Finish()

			requiredPackages := testPackageNames()
			ownPackages := testPackageNames(pkg)
			if tc.resolvePackage {
				requiredPackages = testPackageNames(pkg)
				ownPackages = testPackageNames()
			}
			consumer := rule.NewRule("java_library", "consumer")
			lang.Resolver.populateAttr(
				c, javaconfig.New("."), consumer, "deps", requiredPackages,
				testClassNames(availableClass, ambiguousClass), ix, false,
				label.New("", "consumer", "consumer"), ownPackages,
			)
			if got, want := consumer.AttrStrings("deps"), []string{"@wire//:available"}; !reflect.DeepEqual(got, want) {
				t.Fatalf("deps = %v, want resolved class plus omitted ambiguity %v", got, want)
			}
			if !lang.hasHadErrors {
				t.Fatal("ambiguous class owner did not mark resolution as failed")
			}
		})
	}
}

// TestCrossResolverClassLevelResolutionTakesPrecedenceOverMaven covers a package
// that is split between an in-repo java_library and an external plugin. The exact
// class resolution supplied by the plugin must win over Maven's fallback owner.
func TestCrossResolverClassLevelResolutionTakesPrecedenceOverMaven(t *testing.T) {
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
	jLang.mavenResolver = &fakeClassMavenResolver{
		Resolver: jLang.mavenResolver,
		classToLabel: map[string]label.Label{
			"com.example.foo.WireMessage.Builder": label.New("maven", "", "shaded_wire"),
		},
	}

	fooRule := fooFile.Rules[0]
	setPackagesPrivateAttr(fooRule)
	fooRule.SetPrivateAttr(classesKey, []types.ClassName{types.NewClassName(javaPackage, "HandWritten")})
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
	nestedWireMessage, err := types.ParseClassName("com.example.foo.WireMessage.Builder")
	if err != nil {
		t.Fatal(err)
	}

	resolveInput := types.ResolveInput{
		PackageNames:         sorted_set.NewSortedSetFn([]types.PackageName{types.NewPackageName("com.example.app")}, types.PackageNameLess),
		ImportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{javaPackage}, types.PackageNameLess),
		ImportedClasses: sorted_set.NewSortedSetFn([]types.ClassName{
			types.NewClassName(javaPackage, "HandWritten"),
			types.NewClassName(javaPackage, "WireMessage"),
			*nestedWireMessage,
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

// TestMavenClassLevelSplitPackage covers a package with one in-repo helper and
// all remaining classes in a compact whole-package Maven index. The importer
// uses one class from each owner and must not assign the Maven class to the
// workspace helper merely because that helper is the package's lone workspace
// provider.
func TestMavenClassLevelSplitPackage(t *testing.T) {
	c, langs, _ := testConfig(t)
	mrslv, exts := InitTestResolversAndExtensions(langs)
	ix := resolve.NewRuleIndex(mrslv.Resolver, exts...)
	rc := testRemoteCache(nil)

	javaPackage := types.NewPackageName("com.google.common.primitives")
	localContent := `load("@rules_java//java:defs.bzl", "java_library")

java_library(
    name = "local_helper",
    _packages = ["com.google.common.primitives"],
    visibility = ["//:__subpackages__"],
)
`
	localFile, err := rule.LoadData(filepath.Join("local", "BUILD.bazel"), "local", []byte(localContent))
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

	localRule := localFile.Rules[0]
	setPackagesPrivateAttr(localRule)
	localRule.SetPrivateAttr(classesKey, []types.ClassName{types.NewClassName(javaPackage, "LocalHelper")})
	ix.AddRule(c, localRule, localFile)
	ix.Finish()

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
			types.NewClassName(javaPackage, "Ints"),
			types.NewClassName(javaPackage, "LocalHelper"),
		}, types.ClassNameLess),
		ExportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
		ExportedClassNames:   sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
		AnnotationProcessors: sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
	}

	mrslv.Resolver(importerRule, "").Resolve(c, ix, rc, importerRule, resolveInput, label.New("", "", "app"))

	got := importerRule.AttrStrings("deps")
	sort.Strings(got)
	want := []string{"//local:local_helper", "@maven//:com_google_guava_guava"}
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("deps mismatch:\n got: %v\nwant: %v", got, want)
	}
}

func TestWorkspaceClassInOwnedPackage(t *testing.T) {
	c, langs, _ := testConfig(t)
	mrslv, exts := InitTestResolversAndExtensions(langs)
	ix := resolve.NewRuleIndex(mrslv.Resolver, exts...)
	rc := testRemoteCache(nil)

	javaPackage := types.NewPackageName("com.example.common.ids")
	providerContent := `load("@rules_java//java:defs.bzl", "java_library")

java_library(
    name = "ids",
    _packages = ["com.example.common.ids"],
)
`
	providerFile, err := rule.LoadData(filepath.Join("common", "BUILD.bazel"), "common", []byte(providerContent))
	if err != nil {
		t.Fatal(err)
	}
	providerRule := providerFile.Rules[0]
	setPackagesPrivateAttr(providerRule)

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
	providerRule.SetPrivateAttr(classesKey, []types.ClassName{types.NewClassName(javaPackage, "SampleIdSupplier")})
	ix.AddRule(c, providerRule, providerFile)
	ix.Finish()

	consumerContent := `load("@rules_java//java:defs.bzl", "java_library")

java_library(
    name = "id_testing",
    srcs = ["FixtureIdSupplier.java"],
)
`
	consumerFile, err := rule.LoadData("BUILD.bazel", "", []byte(consumerContent))
	if err != nil {
		t.Fatal(err)
	}
	consumerRule := consumerFile.Rules[0]
	resolveInput := types.ResolveInput{
		PackageNames:         sorted_set.NewSortedSetFn([]types.PackageName{javaPackage}, types.PackageNameLess),
		ImportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
		ImportedClasses: sorted_set.NewSortedSetFn([]types.ClassName{
			types.NewClassName(javaPackage, "SampleIdSupplier"),
		}, types.ClassNameLess),
		ExportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
		ExportedClassNames:   sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
		AnnotationProcessors: sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
	}

	mrslv.Resolver(consumerRule, "").Resolve(c, ix, rc, consumerRule, resolveInput, label.New("", "", "id_testing"))

	got := consumerRule.AttrStrings("deps")
	want := []string{"//common:ids"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("deps mismatch:\n got: %v\nwant: %v", got, want)
	}
}

func TestMavenClassInOwnedPackage(t *testing.T) {
	c, langs, _ := testConfig(t)
	mrslv, exts := InitTestResolversAndExtensions(langs)
	ix := resolve.NewRuleIndex(mrslv.Resolver, exts...)
	ix.Finish()
	rc := testRemoteCache(nil)

	javaPackage := types.NewPackageName("com.google.common.primitives")
	content := `load("@rules_java//java:defs.bzl", "java_library")

java_library(
    name = "app",
    srcs = ["App.java"],
    visibility = ["//:__subpackages__"],
)
`
	f, err := rule.LoadData("BUILD.bazel", "", []byte(content))
	if err != nil {
		t.Fatal(err)
	}
	r := f.Rules[0]
	resolveInput := types.ResolveInput{
		PackageNames:         sorted_set.NewSortedSetFn([]types.PackageName{javaPackage}, types.PackageNameLess),
		ImportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
		ImportedClasses: sorted_set.NewSortedSetFn([]types.ClassName{
			types.NewClassName(javaPackage, "Ints"),
		}, types.ClassNameLess),
		ExportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
		ExportedClassNames:   sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
		AnnotationProcessors: sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
	}

	mrslv.Resolver(r, "").Resolve(c, ix, rc, r, resolveInput, label.New("", "", "app"))

	got := r.AttrStrings("deps")
	want := []string{"@maven//:com_google_guava_guava"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("deps mismatch:\n got: %v\nwant: %v", got, want)
	}
}

func TestKotlinExplicitAssociatesAreExcludedFromResolvedDeps(t *testing.T) {
	for _, granularity := range []string{"package", "module", "scc"} {
		for _, kind := range []string{"kt_jvm_library", "support", "java_test_suite"} {
			for _, friend := range []string{"//friend:library", "@workspace//friend:library"} {
				t.Run(granularity+"/"+kind+"/"+friend, func(t *testing.T) {
					c, langs, _ := testConfig(t)
					c.RepoName = "workspace"
					pc := c.Exts[languageName].(javaconfig.Configs)[""]
					if err := pc.SetModuleGranularity(granularity); err != nil {
						t.Fatal(err)
					}
					l := langs[1].(*javaLang)
					ruleKind := kind
					if kind == "support" {
						ruleKind = "kt_jvm_library"
					}
					file, err := rule.LoadData("BUILD.bazel", "", []byte(fmt.Sprintf(`%s(
    name = "consumer",
    srcs = ["Consumer.kt"],
    associates = [%q], # keep
    exports = ["//friend:library"],
    runtime_deps = ["//friend:library"],
)`, ruleKind, friend)))
					if err != nil {
						t.Fatal(err)
					}
					consumer := file.Rules[0]
					if kind == "support" {
						consumer.SetAttr("testonly", true)
					}
					resolvers, extensions := InitTestResolversAndExtensions(langs)
					l.mavenResolver = prefixMavenResolver{
						"example.friend": label.New("", "friend", "library"),
						"example.other":  label.New("", "other", "library"),
					}
					index := resolve.NewRuleIndex(resolvers.Resolver, extensions...)
					index.Finish()
					input := types.ResolveInput{
						PackageNames: testPackageNames(),
						ImportedPackageNames: testPackageNames(
							types.NewPackageName("example.friend"), types.NewPackageName("example.other")),
						ImportedClasses:      testClassNames(),
						ExportedPackageNames: testPackageNames(),
						ExportedClassNames:   testClassNames(),
						AnnotationProcessors: testClassNames(),
					}
					l.Resolver.Resolve(c, index, testRemoteCache(nil), consumer, input, label.New("", "", "consumer"))
					if got := consumer.AttrStrings("deps"); !reflect.DeepEqual(got, []string{"//other:library"}) {
						t.Errorf("deps = %v, want only the unrelated dependency", got)
					}
					for _, attr := range []string{"exports", "runtime_deps"} {
						if got := consumer.AttrStrings(attr); !reflect.DeepEqual(got, []string{"//friend:library"}) {
							t.Errorf("%s = %v, want the original friend label retained", attr, got)
						}
					}
					if len(consumer.AttrStrings("associates")) != 1 || consumer.Attr("module_name") != nil {
						t.Errorf("explicit friend was replaced: %s", file.Format())
					}
				})
			}
		}
	}
}

func TestProductionAssociatesRespectKeepScope(t *testing.T) {
	for name, tc := range map[string]struct {
		associates     string
		wantAssociates []string
		wantDeps       []string
	}{
		"kept entry permits automatic friends": {
			associates: `[":manual", # keep
        ":stale",
    ],`,
			wantAssociates: []string{":automatic", ":manual"},
			wantDeps:       []string{":unrelated"},
		},
		"kept attribute fixes the friend list": {
			associates:     `[":manual"], # keep`,
			wantAssociates: []string{":manual"},
			wantDeps:       []string{":automatic", ":unrelated"},
		},
		"kept entry replaces an equivalent inferred label": {
			associates: `["//:automatic", # keep
    ],`,
			wantAssociates: []string{"//:automatic"},
			wantDeps:       []string{":manual", ":unrelated"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, langs, _ := testConfig(t)
			if err := c.Exts[languageName].(javaconfig.Configs)[""].SetModuleGranularity("scc"); err != nil {
				t.Fatal(err)
			}
			file, err := rule.LoadData("BUILD.bazel", "", []byte(`kt_jvm_library(
    name = "consumer",
    srcs = ["Consumer.kt"],
    associates = `+tc.associates+`
    deps = [":automatic", ":manual", ":unrelated"],
)`))
			if err != nil {
				t.Fatal(err)
			}
			l := langs[1].(*javaLang)
			l.kotlinLibraries["//:automatic"] = true
			consumer := file.Rules[0]
			l.Resolver.populateAssociatesAttr(c, nil, types.ResolveInput{}, consumer, false, label.New("", "", "consumer"))
			excludeKotlinAssociatesFromDeps(c, consumer, label.New("", "", "consumer"))
			if got := consumer.AttrStrings("associates"); !reflect.DeepEqual(got, tc.wantAssociates) {
				t.Errorf("associates = %v, want %v", got, tc.wantAssociates)
			}
			if got := consumer.AttrStrings("deps"); !reflect.DeepEqual(got, tc.wantDeps) {
				t.Errorf("deps = %v, want %v", got, tc.wantDeps)
			}
		})
	}
}

func TestProductionAssociatesDiscardUnkeptValues(t *testing.T) {
	for _, moduleName := range []string{"", "explicit"} {
		t.Run(moduleName, func(t *testing.T) {
			c, langs, _ := testConfig(t)
			consumer := rule.NewRule("kt_jvm_library", "consumer")
			consumer.SetAttr("srcs", []string{"Consumer.kt"})
			consumer.SetAttr("associates", []string{":stale"})
			if moduleName != "" {
				consumer.SetAttr("module_name", moduleName)
			}
			langs[1].(*javaLang).Resolver.populateAssociatesAttr(c, nil,
				types.ResolveInput{}, consumer, false, label.New("", "", "consumer"))
			if got := consumer.AttrStrings("associates"); len(got) != 0 {
				t.Fatalf("associates = %v, want stale friends removed", got)
			}
		})
	}
}

func TestKotlinTestKeptAssociatesAreNotDemotedToDependencies(t *testing.T) {
	c, langs, _ := testConfig(t)
	lang := langs[1].(*javaLang)
	file, err := rule.LoadData("BUILD.bazel", "test", []byte(`java_test_suite(
    name = "test",
    srcs = ["Test.kt"],
    associates = ["//main:library", "//main/internal:library"], # keep
    deps = ["//unrelated:library"],
)`))
	if err != nil {
		t.Fatal(err)
	}
	generated := rule.NewRule("java_test_suite", "test")
	generated.SetAttr("srcs", []string{"Test.kt"})
	generated.SetAttr("deps", []string{"//unrelated:library"})
	copyExistingAssociates(file, generated)
	lang.Resolver.populateAssociatesAttr(c, nil,
		types.ResolveInput{PackageNames: testPackageNames(types.NewPackageName("com.example"))},
		generated, true, label.New("", "test", "test"))
	excludeKotlinAssociatesFromDeps(c, generated, label.New("", "test", "test"))
	rule.MergeRules(generated, file.Rules[0], lang.Kinds()["java_test_suite"].ResolveAttrs, file.Path)
	if got, want := file.Rules[0].AttrStrings("associates"), []string{"//main:library", "//main/internal:library"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("associates = %v, want %v", got, want)
	}
	if got, want := file.Rules[0].AttrStrings("deps"), []string{"//unrelated:library"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("deps = %v, want kept friends excluded from ordinary dependencies %v", got, want)
	}
}

func TestKotlinTestAssociatesRespectKeptModule(t *testing.T) {
	for name, tc := range map[string]struct {
		associates       string
		differentPackage bool
		wantAssociates   []string
	}{
		"kept value": {
			associates: `["//main_b:library", # keep
        ]`,
			wantAssociates: []string{"//main_b:library"},
		},
		"kept attribute": {
			associates:     `["//main_b:library"], # keep`,
			wantAssociates: []string{"//main_b:library"},
		},
		"kept empty attribute leaves dependencies unchanged": {associates: `[], # keep`, wantAssociates: []string{}},
		"kept module excludes another package provider": {
			associates: `["//main_b:library", # keep
        ]`,
			differentPackage: true,
			wantAssociates:   []string{"//main_b:library"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, langs, _ := testConfig(t)
			resolvers, extensions := InitTestResolversAndExtensions(langs)
			index := resolve.NewRuleIndex(resolvers.Resolver, extensions...)
			lang := langs[1].(*javaLang)
			pkg := types.NewPackageName("com.example.shared")
			for _, dir := range []string{"main_a", "main_b"} {
				file := rule.EmptyFile(filepath.Join(dir, "BUILD.bazel"), dir)
				provider := rule.NewRule("kt_jvm_library", "library")
				providerPackage := pkg
				if tc.differentPackage && dir == "main_b" {
					providerPackage = types.NewPackageName("com.example.other")
				}
				provider.SetPrivateAttr(packagesKey, []types.ResolvableJavaPackage{
					*types.NewResolvableJavaPackage(providerPackage, false, false),
				})
				lang.kotlinLibraries[label.New("", dir, "library").String()] = true
				index.AddRule(c, provider, file)
			}
			index.Finish()
			file, err := rule.LoadData("BUILD.bazel", "test", []byte(`java_test_suite(
    name = "test",
    srcs = ["Test.kt"],
    deps = ["//main_a:library"],
    associates = `+tc.associates+`
)`))
			if err != nil {
				t.Fatal(err)
			}
			consumer := rule.NewRule("java_test_suite", "test")
			consumer.SetAttr("srcs", []string{"Test.kt"})
			consumer.SetAttr("deps", []string{"//main_a:library"})
			copyExistingAssociates(file, consumer)
			lang.Resolver.populateAssociatesAttr(
				c, index, types.ResolveInput{PackageNames: testPackageNames(pkg)},
				consumer, true, label.New("", "test", "test"),
			)
			excludeKotlinAssociatesFromDeps(c, consumer, label.New("", "test", "test"))
			rule.MergeRules(consumer, file.Rules[0], lang.Kinds()["java_test_suite"].ResolveAttrs, file.Path)
			consumer = file.Rules[0]
			if got, want := consumer.AttrStrings("associates"), tc.wantAssociates; !reflect.DeepEqual(got, want) {
				t.Errorf("associates = %v, want %v", got, want)
			}
			if got, want := consumer.AttrStrings("deps"), []string{"//main_a:library"}; !reflect.DeepEqual(got, want) {
				t.Errorf("deps = %v, want %v", got, want)
			}
		})
	}
}

func TestKotlinTestAssociatesResolvedSplitPackageProvider(t *testing.T) {
	for name, dependencies := range map[string][]string{
		"one resolved provider becomes a friend":       {"//main_a:library"},
		"multiple resolved providers remain ambiguous": {"//main_a:library", "//main_b:library"},
	} {
		t.Run(name, func(t *testing.T) {
			c, langs, _ := testConfig(t)
			resolvers, extensions := InitTestResolversAndExtensions(langs)
			index := resolve.NewRuleIndex(resolvers.Resolver, extensions...)
			lang := langs[1].(*javaLang)
			pkg := types.NewPackageName("com.example.shared")
			for _, dir := range []string{"main_a", "main_b"} {
				file := rule.EmptyFile(filepath.Join(dir, "BUILD.bazel"), dir)
				provider := rule.NewRule("kt_jvm_library", "library")
				provider.SetPrivateAttr(packagesKey, []types.ResolvableJavaPackage{
					*types.NewResolvableJavaPackage(pkg, false, false),
				})
				lang.kotlinLibraries[label.New("", dir, "library").String()] = true
				index.AddRule(c, provider, file)
			}
			index.Finish()
			consumer := rule.NewRule("kt_jvm_test", "test")
			consumer.SetAttr("srcs", []string{"Test.kt"})
			consumer.SetAttr("deps", dependencies)
			lang.Resolver.populateAssociatesAttr(
				c, index, types.ResolveInput{PackageNames: testPackageNames(pkg)},
				consumer, true, label.New("", "test", "test"),
			)
			excludeKotlinAssociatesFromDeps(c, consumer, label.New("", "test", "test"))
			var want []string
			if len(dependencies) == 1 {
				want = dependencies
			}
			if got := consumer.AttrStrings("associates"); !reflect.DeepEqual(got, want) {
				t.Fatalf("associates = %v, want %v", got, want)
			}
		})
	}
}

func TestKotlinTestAssociatesOnlyKotlinProductionLibrary(t *testing.T) {
	for _, tc := range []struct {
		name           string
		mainKind       string
		mainSource     string
		wantAssociates []string
		wantDeps       []string
	}{
		{
			name:       "java production library stays a dependency",
			mainKind:   "java_library",
			mainSource: "Main.java",
			wantDeps:   []string{"//:main", ":unrelated"},
		},
		{
			name:           "kotlin production library becomes an associate",
			mainKind:       "kt_jvm_library",
			mainSource:     "Main.kt",
			wantAssociates: []string{":main"},
			wantDeps:       []string{":unrelated"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, langs, _ := testConfig(t)
			mrslv, exts := InitTestResolversAndExtensions(langs)
			ix := resolve.NewRuleIndex(mrslv.Resolver, exts...)

			content := fmt.Sprintf(`%s(
    name = "main",
    srcs = ["%s"],
    _packages = ["com.example"],
)`, tc.mainKind, tc.mainSource)
			f, err := rule.LoadData("BUILD.bazel", "", []byte(content))
			if err != nil {
				t.Fatal(err)
			}
			mainRule := f.Rules[0]
			setPackagesPrivateAttr(mainRule)
			ix.AddRule(c, mainRule, f)

			jLang := langs[1].(*javaLang)
			if tc.mainKind == "kt_jvm_library" {
				jLang.kotlinLibraries[label.New("", "", "main").String()] = true
			}
			ix.Finish()

			testRule := rule.NewRule("kt_jvm_test", "test")
			testRule.SetAttr("srcs", []string{"Test.kt"})
			oldDepsExpr := &bzl.ListExpr{List: []bzl.Expr{
				&bzl.StringExpr{Value: "//:main"},
				&bzl.StringExpr{Value: ":unrelated"},
			}}
			testRule.SetAttr("deps", oldDepsExpr)
			resolveInput := types.ResolveInput{
				PackageNames: sorted_set.NewSortedSetFn(
					[]types.PackageName{types.NewPackageName("com.example")},
					types.PackageNameLess,
				),
			}

			jLang.Resolver.populateAssociatesAttr(
				c, ix, resolveInput, testRule, true, label.New("", "", "test"),
			)
			excludeKotlinAssociatesFromDeps(c, testRule, label.New("", "", "test"))

			if tc.mainKind == "kt_jvm_library" && testRule.Attr("deps") == oldDepsExpr {
				t.Fatal("deps still references the destination AST expression")
			}
			if got := testRule.AttrStrings("associates"); !reflect.DeepEqual(got, tc.wantAssociates) {
				t.Errorf("associates mismatch:\n got: %v\nwant: %v", got, tc.wantAssociates)
			}
			if got := testRule.AttrStrings("deps"); !reflect.DeepEqual(got, tc.wantDeps) {
				t.Errorf("deps mismatch:\n got: %v\nwant: %v", got, tc.wantDeps)
			}
		})
	}
}

func TestJavaTestSuiteManagesResolvedPackageAssociate(t *testing.T) {
	c, langs, _ := testConfig(t)
	c.RepoName = "java"
	c.KindMap = map[string]config.MappedKind{
		"kt_jvm_library": {
			FromKind: "kt_jvm_library",
			KindName: "custom_kotlin_library",
		},
		"java_test_suite": {
			FromKind: "java_test_suite",
			KindName: "custom_test_suite",
		},
	}
	mrslv, exts := InitTestResolversAndExtensions(langs)
	ix := resolve.NewRuleIndex(mrslv.Resolver, exts...)
	jLang := langs[1].(*javaLang)
	mrslv["custom_kotlin_library"] = jLang
	kinds := jLang.Kinds()

	if !kinds["java_test_suite"].ResolveAttrs["associates"] {
		t.Fatal("java_test_suite does not manage associates during the post-resolve merge")
	}
	for _, kind := range []string{"java_binary", "java_test"} {
		if kinds[kind].ResolveAttrs["associates"] {
			t.Errorf("%s unexpectedly manages associates", kind)
		}
	}

	const productionPkg = "src/main/kotlin/com/example"
	javaPackage := types.NewPackageName("com.example")
	productionFile, err := rule.LoadData(
		filepath.Join(productionPkg, "BUILD.bazel"),
		productionPkg,
		[]byte(`load("@rules_kotlin//kotlin:jvm.bzl", custom_kotlin_library = "kt_jvm_library")
custom_kotlin_library(
    name = "example",
    srcs = ["Main.kt"],
    _packages = ["com.example"],
)`),
	)
	if err != nil {
		t.Fatal(err)
	}
	productionRule := productionFile.Rules[0]
	setPackagesPrivateAttr(productionRule)
	productionLabel := label.New("", productionPkg, "example")
	jLang.kotlinLibraries[productionLabel.String()] = true
	ix.AddRule(c, productionRule, productionFile)
	ix.Finish()

	generated := rule.NewRule("custom_test_suite", "example")
	generated.SetAttr("srcs", []string{"ExampleTest.kt"})
	packageNames := sorted_set.NewSortedSetFn(
		[]types.PackageName{javaPackage},
		types.PackageNameLess,
	)
	emptyPackages := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
	emptyClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
	resolveInput := types.ResolveInput{
		PackageNames:         packageNames,
		ImportedPackageNames: packageNames.Clone(),
		ImportedClasses:      emptyClasses,
		ExportedPackageNames: emptyPackages,
		ExportedClassNames:   emptyClasses,
		AnnotationProcessors: emptyClasses,
	}
	from := label.New("java", "", "example")
	jLang.Resolver.Resolve(c, ix, testRemoteCache(nil), generated, resolveInput, from)

	wantAssociate := simplifyLabel(c.RepoName, productionLabel, from).String()
	if got := generated.AttrStrings("associates"); !reflect.DeepEqual(got, []string{wantAssociate}) {
		t.Fatalf("generated associates mismatch:\n got: %v\nwant: %v", got, []string{wantAssociate})
	}
	if got := generated.AttrStrings("deps"); len(got) != 0 {
		t.Fatalf("generated deps = %v, want the associate removed", got)
	}

	existingFile, err := rule.LoadData("BUILD.bazel", from.Pkg, []byte(`custom_test_suite(
    name = "example",
    srcs = ["ExampleTest.kt"],
    associates = ["//stale:main"],
    deps = ["//stale:dep"],
)`))
	if err != nil {
		t.Fatal(err)
	}
	existing := existingFile.Rules[0]
	rule.MergeRules(generated, existing, kinds["java_test_suite"].ResolveAttrs, existingFile.Path)

	if got := existing.AttrStrings("associates"); !reflect.DeepEqual(got, []string{wantAssociate}) {
		t.Errorf("merged associates mismatch:\n got: %v\nwant: %v", got, []string{wantAssociate})
	}
	if got := existing.AttrStrings("deps"); len(got) != 0 {
		t.Errorf("merged deps = %v, want stale deps removed", got)
	}
}

func TestKindClassifiersFollowMapKindChains(t *testing.T) {
	c := &config.Config{KindMap: map[string]config.MappedKind{
		"java_export":           {FromKind: "java_export", KindName: "custom_java_export"},
		"custom_java_export":    {FromKind: "custom_java_export", KindName: "final_java_export"},
		"kt_jvm_export":         {FromKind: "kt_jvm_export", KindName: "custom_kotlin_export"},
		"custom_kotlin_export":  {FromKind: "custom_kotlin_export", KindName: "final_kotlin_export"},
		"java_library":          {FromKind: "java_library", KindName: "custom_java_library"},
		"custom_java_library":   {FromKind: "custom_java_library", KindName: "final_java_library"},
		"kt_jvm_library":        {FromKind: "kt_jvm_library", KindName: "custom_kotlin_library"},
		"custom_kotlin_library": {FromKind: "custom_kotlin_library", KindName: "final_kotlin_library"},
		"java_proto_library":    {FromKind: "java_proto_library", KindName: "custom_proto_library"},
		"custom_proto_library":  {FromKind: "custom_proto_library", KindName: "final_proto_library"},
		"java_test_suite":       {FromKind: "java_test_suite", KindName: "custom_test_suite"},
		"custom_test_suite":     {FromKind: "custom_test_suite", KindName: "final_test_suite"},
		"cycle_a":               {FromKind: "cycle_a", KindName: "cycle_b"},
		"cycle_b":               {FromKind: "cycle_b", KindName: "cycle_a"},
	}}
	packageConfig := javaconfig.New(".")

	for _, tc := range []struct {
		kind   string
		jvm    bool
		kotlin bool
		proto  bool
		test   bool
		export bool
	}{
		{kind: "final_java_export", jvm: true, export: true},
		{kind: "final_kotlin_export", jvm: true, kotlin: true, export: true},
		{kind: "java_library", jvm: true},
		{kind: "final_java_library", jvm: true},
		{kind: "final_kotlin_library", jvm: true, kotlin: true},
		{kind: "final_proto_library", jvm: true, proto: true},
		{kind: "final_test_suite", test: true},
		{kind: "cycle_a"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			if got := isJvmLibrary(c, tc.kind); got != tc.jvm {
				t.Errorf("isJvmLibrary() = %t, want %t", got, tc.jvm)
			}
			if got := isKotlinLibrary(c, tc.kind); got != tc.kotlin {
				t.Errorf("isKotlinLibrary() = %t, want %t", got, tc.kotlin)
			}
			if got := isJavaProtoLibrary(c, tc.kind); got != tc.proto {
				t.Errorf("isJavaProtoLibrary() = %t, want %t", got, tc.proto)
			}
			if got := isTestRuleKind(c, packageConfig, tc.kind); got != tc.test {
				t.Errorf("isTestRuleKind() = %t, want %t", got, tc.test)
			}
			if got := classifierFor(c).hasRole(tc.kind, roleExport); got != tc.export {
				t.Errorf("hasRole(roleExport) = %t, want %t", got, tc.export)
			}
		})
	}
}

func TestProductionAssociatesCrossPackageWithConfiguredKotlinModule(t *testing.T) {
	c, langs, _ := testConfig(t)
	configs := c.Exts[languageName].(javaconfig.Configs)
	for _, pkg := range []string{"main/a", "main/b"} {
		pc := javaconfig.New(c.RepoRoot)
		if err := pc.SetKotlinModuleName("shared_main"); err != nil {
			t.Fatal(err)
		}
		configs[pkg] = pc
	}

	jLang := langs[1].(*javaLang)
	jLang.kotlinLibraries[label.New("", "main/b", "b").String()] = true
	consumer := rule.NewRule("kt_jvm_library", "a")
	consumer.SetAttr("srcs", []string{"A.kt"})
	consumer.SetAttr("deps", []string{"//main/b:b"})
	fromA := label.New("", "main/a", "a")
	jLang.Resolver.populateAssociatesAttr(
		c, nil, types.ResolveInput{}, consumer, false, fromA,
	)
	excludeKotlinAssociatesFromDeps(c, consumer, fromA)

	if got := consumer.AttrStrings("associates"); !reflect.DeepEqual(got, []string{"//main/b:b"}) {
		t.Fatalf("associates = %v, want [//main/b:b]", got)
	}
	if got := consumer.AttrStrings("deps"); len(got) != 0 {
		t.Fatalf("deps = %v, want none", got)
	}
	if got := consumer.AttrString("module_name"); got != "" {
		t.Fatalf("non-leaf module_name = %q, want inherited module", got)
	}

	leaf := rule.NewRule("kt_jvm_library", "b")
	leaf.SetAttr("srcs", []string{"B.kt"})
	jLang.Resolver.populateAssociatesAttr(
		c, nil, types.ResolveInput{}, leaf, false, label.New("", "main/b", "b"),
	)
	if got := leaf.AttrString("module_name"); got != "shared_main" {
		t.Fatalf("leaf module_name = %q, want shared_main", got)
	}
}

func TestKotlinTestAssociatesRequireOneModuleIdentity(t *testing.T) {
	for _, tc := range []struct {
		name           string
		moduleA        string
		moduleB        string
		wantAssociates []string
		wantDeps       []string
	}{
		{
			name:           "same explicit identity",
			moduleA:        "shared_main",
			moduleB:        "shared_main",
			wantAssociates: []string{"//main/a", "//main/b"},
			wantDeps:       []string{":unrelated"},
		},
		{
			name:     "different explicit identities stay dependencies",
			moduleA:  "main_a",
			moduleB:  "main_b",
			wantDeps: []string{":unrelated", "//main/a", "//main/b"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, langs, _ := testConfig(t)
			configs := c.Exts[languageName].(javaconfig.Configs)
			for pkg, moduleName := range map[string]string{
				"main/a": tc.moduleA,
				"main/b": tc.moduleB,
			} {
				pc := javaconfig.New(c.RepoRoot)
				if err := pc.SetKotlinModuleName(moduleName); err != nil {
					t.Fatal(err)
				}
				configs[pkg] = pc
			}

			mrslv, exts := InitTestResolversAndExtensions(langs)
			ix := resolve.NewRuleIndex(mrslv.Resolver, exts...)
			jLang := langs[1].(*javaLang)
			for _, main := range []struct {
				pkg     string
				name    string
				javaPkg string
				source  string
			}{
				{pkg: "main/a", name: "a", javaPkg: "com.example.a", source: "A.kt"},
				{pkg: "main/b", name: "b", javaPkg: "com.example.b", source: "B.kt"},
			} {
				content := fmt.Sprintf(`kt_jvm_library(
    name = %q,
    srcs = [%q],
    _packages = [%q],
)`, main.name, main.source, main.javaPkg)
				f, err := rule.LoadData(filepath.Join(main.pkg, "BUILD.bazel"), main.pkg, []byte(content))
				if err != nil {
					t.Fatal(err)
				}
				productionRule := f.Rules[0]
				setPackagesPrivateAttr(productionRule)
				jLang.kotlinLibraries[label.New("", main.pkg, main.name).String()] = true
				ix.AddRule(c, productionRule, f)
			}
			ix.Finish()

			testRule := rule.NewRule("kt_jvm_test", "test")
			testRule.SetAttr("srcs", []string{"Test.kt"})
			testRule.SetAttr("deps", []string{"//main/a:a", "//main/b:b", ":unrelated"})
			resolveInput := types.ResolveInput{
				PackageNames: sorted_set.NewSortedSetFn(
					[]types.PackageName{
						types.NewPackageName("com.example.a"),
						types.NewPackageName("com.example.b"),
					},
					types.PackageNameLess,
				),
			}
			jLang.Resolver.populateAssociatesAttr(
				c, ix, resolveInput, testRule, true, label.New("", "test", "test"),
			)
			excludeKotlinAssociatesFromDeps(c, testRule, label.New("", "test", "test"))

			if got := testRule.AttrStrings("associates"); !reflect.DeepEqual(got, tc.wantAssociates) {
				t.Fatalf("associates = %v, want %v", got, tc.wantAssociates)
			}
			if got := testRule.AttrStrings("deps"); !reflect.DeepEqual(got, tc.wantDeps) {
				t.Fatalf("deps = %v, want %v", got, tc.wantDeps)
			}
		})
	}
}

// TestInRepoClassLevelSplitPackageWithinOwnedPackage covers an SCC group that
// references a class supplied by another in-repo target in a Java package the
// group itself owns. SCC generation removes that package from package-level
// imports, so the retained class must still resolve through the class index.
func TestInRepoClassLevelSplitPackageWithinOwnedPackage(t *testing.T) {
	c, langs, _ := testConfig(t)
	mrslv, exts := InitTestResolversAndExtensions(langs)
	ix := resolve.NewRuleIndex(mrslv.Resolver, exts...)
	rc := testRemoteCache(nil)

	javaPackage := types.NewPackageName("com.example.foo")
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
	fooRule.SetPrivateAttr(classesKey, []types.ClassName{types.NewClassName(javaPackage, "HandWritten")})
	ix.AddRule(c, fooRule, fooFile)
	ix.Finish()

	importerRule := rule.NewRule("java_library", "app")
	resolveInput := types.ResolveInput{
		PackageNames:         sorted_set.NewSortedSetFn([]types.PackageName{javaPackage}, types.PackageNameLess),
		ImportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
		ImportedClasses: sorted_set.NewSortedSetFn([]types.ClassName{
			types.NewClassName(javaPackage, "HandWritten"),
		}, types.ClassNameLess),
		ExportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
		ExportedClassNames:   sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
		AnnotationProcessors: sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
	}

	mrslv.Resolver(importerRule, "").Resolve(c, ix, rc, importerRule, resolveInput, label.New("", "", "app"))

	if got, want := importerRule.AttrStrings("deps"), []string{"//foo"}; !reflect.DeepEqual(got, want) {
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

// TestSourceBearingExportInfersDependenciesAtClassGranularity covers a split package:
// two libraries declare com.example.shared, and a source-bearing export imports a class
// from exactly one of them. Attributing by package would pick an arbitrary declarer and
// make the export claim (and restrict the visibility of) a target it never uses.
func TestSourceBearingExportInfersDependenciesAtClassGranularity(t *testing.T) {
	c, langs, _ := testConfig(t)
	pc := javaconfig.New(".")
	pc.SetResolveToJavaExports(true)
	c.Exts[languageName] = javaconfig.Configs{"production": pc, "export": pc}
	lang := langs[1].(*javaLang)
	jr := lang.Resolver
	sharedPackage := types.NewPackageName("com.example.shared")

	providers, err := rule.LoadData("production/BUILD.bazel", "production", []byte(`
java_library(name = "one", srcs = ["One.java"])
java_library(name = "two", srcs = ["Two.java"])
`))
	if err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"One", "Two"} {
		r := providers.Rules[i]
		r.SetPrivateAttr(packagesKey, []types.ResolvableJavaPackage{*types.NewResolvableJavaPackage(sharedPackage, false, false)})
		r.SetPrivateAttr(classesKey, []types.ClassName{types.NewClassName(sharedPackage, name)})
		jr.Imports(c, r, providers)
	}

	exportFile, err := rule.LoadData("export/BUILD.bazel", "export", []byte(`
java_export(name = "export", srcs = ["Export.java"])
`))
	if err != nil {
		t.Fatal(err)
	}
	exportRule := exportFile.Rules[0]
	exportPkg := types.NewPackageName("com.example.export")
	exportFacts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
		Directory:       "export",
		SourceSet:       productionSourceSet,
		Files:           []string{"export/Export.java"},
		PackageName:     exportPkg,
		DeclaredClasses: []types.ClassName{types.NewClassName(exportPkg, "Export")},
		ImportedClasses: []types.ClassName{types.NewClassName(sharedPackage, "One")},
	})
	if err != nil {
		t.Fatal(err)
	}
	lang.sourceFacts["export"] = exportFacts
	exportRule.SetPrivateAttr(packagesKey, []types.ResolvableJavaPackage{*types.NewResolvableJavaPackage(exportPkg, false, false)})
	exportRule.SetPrivateAttr(classesKey, []types.ClassName{types.NewClassName(exportPkg, "Export")})
	jr.Imports(c, exportRule, exportFile)
	jr.ensureProviders(c)

	// "two" is recorded last, so package-granularity attribution would point at it:
	// only class granularity can attribute the dependency to "one".
	usedProvider := label.New("", "production", "one")
	unusedProvider := label.New("", "production", "two")
	exportLabel := label.New("", "export", "export")
	if owners := jr.publicationsForProvider(usedProvider, true); !slices.Contains(owners, exportLabel) {
		t.Errorf("%v publications = %v, want %v", usedProvider, owners, exportLabel)
	}
	if owners := jr.publicationsForProvider(unusedProvider, true); slices.Contains(owners, exportLabel) {
		t.Errorf("%v shares a package with the imported class but is never used; it must not be claimed (%v)", unusedProvider, owners)
	}
}

func TestExactSelectionRetainsResolvedPackageEvidenceForFallback(t *testing.T) {
	c, langs, _ := testConfig(t)
	l := langs[1].(*javaLang)
	l.mavenResolver = &noExternalMavenResolver{}
	jr := l.Resolver
	pc := javaconfig.New(".")
	c.Exts[languageName] = javaconfig.Configs{"one": pc, "two": pc}
	ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return jr })
	pkg := types.NewPackageName("example")
	known := types.NewClassName(pkg, "Known")
	for name, class := range map[string]types.ClassName{"one": known, "two": types.NewClassName(pkg, "Other")} {
		r := rule.NewRule("java_library", name)
		r.SetPrivateAttr(packagesKey, []types.ResolvableJavaPackage{*types.NewResolvableJavaPackage(pkg, false, false)})
		r.SetPrivateAttr(classesKey, []types.ClassName{class})
		ix.AddRule(c, r, rule.EmptyFile(name+"/BUILD.bazel", name))
	}
	ix.Finish()
	jr.ensureProviders(c)
	r := rule.NewRule("java_library", "consumer")
	jr.populateAttr(c, pc, r, "deps", stringsToPackageNames([]string{"example"}),
		sorted_set.NewSortedSetFn([]types.ClassName{known, types.NewClassName(pkg, "InheritedResult")}, types.ClassNameLess),
		ix, false, label.New("", "consumer", "consumer"), stringsToPackageNames(nil))
	if l.hasHadErrors {
		t.Fatal("exact selection lost the package evidence needed by inherited type references")
	}
	if got := r.AttrStrings("deps"); len(got) != 1 || got[0] != "//one" {
		t.Fatalf("deps = %v, want exact owner", got)
	}
}

func TestExistingDependencyDoesNotHideGeneratedOwnerAmbiguity(t *testing.T) {
	c, langs, _ := testConfig(t)
	l := langs[1].(*javaLang)
	jr := l.Resolver
	resolvers, extensions := InitTestResolversAndExtensions(langs)
	class := types.NewClassName(types.NewPackageName("example"), "Generated")
	canonical := label.New("", "generated", "canonical")
	shaded := label.New("", "generated", "shaded")
	extensions = append(extensions, &fakeMultiClassCrossResolver{classToLabels: map[string][]label.Label{class.FullyQualifiedClassName(): {canonical, shaded}}})
	ix := resolve.NewRuleIndex(resolvers.Resolver, extensions...)
	ix.Finish()
	consumer := rule.NewRule("java_library", "consumer")
	jr.Imports(c, consumer, rule.EmptyFile("BUILD.bazel", ""))
	jr.ensureProviders(c)
	pc := c.Exts[languageName].(javaconfig.Configs)[""]
	_, err := jr.selectProviderImport(c, pc, class, ix, label.New("", "", "consumer"), false, false, map[label.Label]struct{}{canonical: {}})
	if err == nil {
		t.Fatal("existing dependency hid two generated owners")
	}
}

func TestNamedImportsOnlySuppressJdkMavenDependencies(t *testing.T) {
	for _, tc := range []struct {
		pkg      string
		class    string
		artifact string
		want     []string
	}{
		{pkg: "org.w3c.dom.html", class: "HTMLDocument", artifact: "xml_apis_xml_apis"},
		{pkg: "javax.annotation.processing", class: "Generated", artifact: "annotation_api"},
		{pkg: "javax.annotation.security", class: "RolesAllowed", artifact: "javax_annotation_javax_annotation_api", want: []string{"@maven//:javax_annotation_javax_annotation_api"}},
	} {
		t.Run(tc.pkg+"."+tc.class, func(t *testing.T) {
			c, langs, _ := testConfig(t)
			l := langs[1].(*javaLang)
			jr := l.Resolver
			l.mavenResolver = &fallbackClassMavenResolver{classLabel: label.New("maven", "", tc.artifact)}
			class := types.NewClassName(types.NewPackageName(tc.pkg), tc.class)
			consumer := rule.NewRule("java_library", "consumer")
			jr.Imports(c, consumer, rule.EmptyFile("BUILD.bazel", ""))
			ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return jr })
			ix.Finish()
			jr.ensureProviders(c)
			for _, attr := range []string{"deps", "exports"} {
				jr.populateAttr(c, c.Exts[languageName].(javaconfig.Configs)[""], consumer, attr, testPackageNames(class.PackageName()), testClassNames(class), ix, false, label.New("", "", "consumer"), testPackageNames())
				if got := consumer.AttrStrings(attr); !reflect.DeepEqual(got, tc.want) {
					t.Errorf("%s = %v, want %v", attr, got, tc.want)
				}
			}
		})
	}
}

func TestMalformedBuildLabelsRecordErrorsWithoutPanicking(t *testing.T) {
	t.Parallel()

	t.Run("setLabelAttrIncludingExistingValues", func(t *testing.T) {
		t.Parallel()
		r := rule.NewRule("java_library", "lib")
		r.SetAttr("plugins", []string{"//bad:label:syntax"})
		labels := sorted_set.NewSortedSetFn([]label.Label{}, labelLess)
		if err := setLabelAttrIncludingExistingValues(r, "plugins", labels); err == nil {
			t.Fatal("expected error for malformed label in plugins, got nil")
		}
	})

	t.Run("ensureKotlinExportsAreCompileDeps", func(t *testing.T) {
		t.Parallel()
		c, _, _ := testConfig(t)
		r := rule.NewRule("kt_jvm_library", "lib")
		r.SetAttr("exports", []string{"//bad:label:syntax"})
		if err := ensureKotlinExportsAreCompileDeps(c, r, label.New("", "pkg", "lib")); err == nil {
			t.Fatal("expected error for malformed label in exports, got nil")
		}
	})

	t.Run("collectExistingLabelAttr", func(t *testing.T) {
		t.Parallel()
		lang := NewLanguage().(*javaLang)
		lang.logger = zerolog.Nop()
		file, err := rule.LoadData("pkg/BUILD.bazel", "pkg", []byte(`
java_library(
    name = "lib",
    runtime_deps = ["//bad:label:syntax", "//good:dep"],
)
`))
		if err != nil {
			t.Fatal(err)
		}
		got := lang.collectExistingLabelAttr("lib", "runtime_deps", file)
		if !lang.hasHadErrors {
			t.Fatal("expected hasHadErrors to be true for malformed runtime_deps label")
		}
		want := []label.Label{label.New("", "good", "dep")}
		if !reflect.DeepEqual(got.SortedSlice(), want) {
			t.Fatalf("collectExistingLabelAttr() = %v, want %v", got.SortedSlice(), want)
		}
	})
}

func TestDefaultImportSamePackageCandidateResolution(t *testing.T) {
	t.Parallel()

	c, _, _ := testConfig(t)
	configs := c.Exts[languageName].(javaconfig.Configs)
	configs["a"] = javaconfig.New(".")
	configs["b"] = javaconfig.New(".")
	javaLangImpl := &javaLang{mavenResolver: NewTestMavenResolver(), logger: zerolog.Nop()}
	jr := NewResolver(javaLangImpl)

	pkgP := types.NewPackageName("p")
	pResult := types.NewClassName(pkgP, "Result")

	// Case 1: Split-package target //a:result declares p.Result -> exact match binds deps & exports.
	resultRule := rule.NewRule("kt_jvm_library", "result")
	resultRule.SetPrivateAttr(packagesKey, []types.ResolvableJavaPackage{*types.NewResolvableJavaPackage(pkgP, false, false)})
	resultRule.SetPrivateAttr(classesKey, []types.ClassName{pResult})

	ixWithDecl := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return jr })
	ixWithDecl.AddRule(c, resultRule, &rule.File{Pkg: "a"})
	ixWithDecl.Finish()

	consumerWithDecl := rule.NewRule("kt_jvm_library", "echo")
	consumerWithDecl.SetAttr("srcs", []string{"Echo.kt"})
	jr.Resolve(c, ixWithDecl, nil, consumerWithDecl, types.ResolveInput{
		PackageNames:                            sorted_set.NewSortedSetFn([]types.PackageName{pkgP}, types.PackageNameLess),
		ImportedPackageNames:                    sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
		ImportedClasses:                         sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
		ExportedPackageNames:                    sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
		ExportedClassNames:                      sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
		DefaultImportSamePackageClasses:         sorted_set.NewSortedSetFn([]types.ClassName{pResult}, types.ClassNameLess),
		DefaultImportSamePackageExportedClasses: sorted_set.NewSortedSetFn([]types.ClassName{pResult}, types.ClassNameLess),
		AnnotationProcessors:                    sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
	}, label.New("", "b", "echo"))

	if got := consumerWithDecl.AttrStrings("deps"); !reflect.DeepEqual(got, []string{"//a:result"}) {
		t.Fatalf("deps with split-package Result = %v, want [//a:result]", got)
	}
	if got := consumerWithDecl.AttrStrings("exports"); !reflect.DeepEqual(got, []string{"//a:result"}) {
		t.Fatalf("exports with split-package Result = %v, want [//a:result]", got)
	}
	if javaLangImpl.hasHadErrors {
		t.Fatal("unexpected resolver error when exact split-package Result exists")
	}

	// Case 2: Another target //a:other is in package p but does NOT declare p.Result ->
	// must NOT fall back to whole-package resolution and must NOT report an unresolved error.
	javaLangWithoutDecl := &javaLang{mavenResolver: NewTestMavenResolver(), logger: zerolog.Nop()}
	jrWithoutDecl := NewResolver(javaLangWithoutDecl)
	otherRule := rule.NewRule("kt_jvm_library", "other")
	otherRule.SetPrivateAttr(packagesKey, []types.ResolvableJavaPackage{*types.NewResolvableJavaPackage(pkgP, false, false)})
	otherRule.SetPrivateAttr(classesKey, []types.ClassName{types.NewClassName(pkgP, "Other")})

	ixWithoutDecl := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return jrWithoutDecl })
	ixWithoutDecl.AddRule(c, otherRule, &rule.File{Pkg: "a"})
	ixWithoutDecl.Finish()

	consumerWithoutDecl := rule.NewRule("kt_jvm_library", "echo")
	consumerWithoutDecl.SetAttr("srcs", []string{"Echo.kt"})
	jrWithoutDecl.Resolve(c, ixWithoutDecl, nil, consumerWithoutDecl, types.ResolveInput{
		PackageNames:                            sorted_set.NewSortedSetFn([]types.PackageName{pkgP}, types.PackageNameLess),
		ImportedPackageNames:                    sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
		ImportedClasses:                         sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
		ExportedPackageNames:                    sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
		ExportedClassNames:                      sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
		DefaultImportSamePackageClasses:         sorted_set.NewSortedSetFn([]types.ClassName{pResult}, types.ClassNameLess),
		DefaultImportSamePackageExportedClasses: sorted_set.NewSortedSetFn([]types.ClassName{pResult}, types.ClassNameLess),
		AnnotationProcessors:                    sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
	}, label.New("", "b", "echo"))

	if got := consumerWithoutDecl.AttrStrings("deps"); len(got) != 0 {
		t.Fatalf("deps without Result declaration = %v, want empty (no whole-package fallback)", got)
	}
	if got := consumerWithoutDecl.AttrStrings("exports"); len(got) != 0 {
		t.Fatalf("exports without Result declaration = %v, want empty", got)
	}
	if javaLangWithoutDecl.hasHadErrors {
		t.Fatal("unexpected resolver error when default-import candidate has no same-package declaration")
	}
}

func TestResolveOverrideTakesPrecedenceOverJavaStdlib(t *testing.T) {
	c, langs, configurers := testConfig(t)
	file, err := rule.LoadData("BUILD.bazel", "", []byte(
		"# gazelle:resolve java javax.xml.bind.JAXBContext //third_party:jaxb\n",
	))
	if err != nil {
		t.Fatal(err)
	}
	for _, configurer := range configurers {
		configurer.Configure(c, "", file)
		configurer.Configure(c, "demo", file)
	}
	resolvers, extensions := InitTestResolversAndExtensions(langs)
	lang := langs[1].(*javaLang)
	lang.mavenResolver = NewTestMavenResolver()
	ix := resolve.NewRuleIndex(resolvers.Resolver, extensions...)
	ix.Finish()

	jaxbClass := types.NewClassName(types.NewPackageName("javax.xml.bind"), "JAXBContext")
	consumer := rule.NewRule("java_library", "consumer")
	consumer.SetAttr("srcs", []string{"Consumer.java"})
	lang.Resolver.Resolve(c, ix, nil, consumer, types.ResolveInput{
		PackageNames:         sorted_set.NewSortedSetFn([]types.PackageName{types.NewPackageName("demo")}, types.PackageNameLess),
		ImportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{jaxbClass.PackageName()}, types.PackageNameLess),
		ImportedClasses:      sorted_set.NewSortedSetFn([]types.ClassName{jaxbClass}, types.ClassNameLess),
		ExportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
		ExportedClassNames:   sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
		AnnotationProcessors: sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
	}, label.New("", "demo", "consumer"))

	if got := consumer.AttrStrings("deps"); !reflect.DeepEqual(got, []string{"//third_party:jaxb"}) {
		t.Fatalf("deps with stdlib class override = %v, want [//third_party:jaxb]", got)
	}
	if lang.hasHadErrors {
		t.Fatal("unexpected resolver error when stdlib class override is configured")
	}
}

func TestExportDependenciesHonorsDefaultImportClassOverride(t *testing.T) {
	c, _, configurers := testConfig(t)
	file, err := rule.LoadData("BUILD.bazel", "", []byte(
		"# gazelle:resolve java p.Result //override:result\n",
	))
	if err != nil {
		t.Fatal(err)
	}
	for _, configurer := range configurers {
		configurer.Configure(c, "", file)
	}
	pkgP := types.NewPackageName("p")
	pResult := types.NewClassName(pkgP, "Result")
	pPair := types.NewClassName(pkgP, "Pair")

	explicit, remaining := exportDependencies(c, label.New("", "b", "consumer"), nil, types.ResolveInput{
		ImportedPackageNames:            sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
		ImportedClasses:                 sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
		DefaultImportSamePackageClasses: sorted_set.NewSortedSetFn([]types.ClassName{pResult, pPair}, types.ClassNameLess),
	})

	if want := []label.Label{label.New("", "override", "result")}; !reflect.DeepEqual(explicit, want) {
		t.Fatalf("explicit deps = %v, want %v", explicit, want)
	}
	if want := []types.ClassName{pPair}; !reflect.DeepEqual(remaining.DefaultImportSamePackageClasses.SortedSlice(), want) {
		t.Fatalf("remaining default-import candidates = %v, want %v", remaining.DefaultImportSamePackageClasses.SortedSlice(), want)
	}
}
