package gazelle

import (
	"bytes"
	"strings"
	"testing"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/javaconfig"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/sorted_set"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/bazelbuild/bazel-gazelle/config"
	"github.com/bazelbuild/bazel-gazelle/label"
	"github.com/bazelbuild/bazel-gazelle/language"
	"github.com/bazelbuild/bazel-gazelle/resolve"
	"github.com/bazelbuild/bazel-gazelle/rule"
	"github.com/bazelbuild/bazel-gazelle/testtools"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestFlagParsing(t *testing.T) {
	configurer := NewConfigurer(NewLanguage().(*javaLang))

	gazelleConfig := testtools.NewTestConfig(t,
		[]config.Configurer{configurer},
		[]language.Language{},
		[]string{
			"-java-annotation-to-attribute=com.example.annotations.FlakyTest=flaky=True",
			"-java-maven-install-file=install_maven.json",
		})

	// Command line value made it to the configurer
	require.Equal(t, "install_maven.json", configurer.mavenInstallFile)

	// Command line value made it to the java config
	javaConfig := gazelleConfig.Exts[languageName].(javaconfig.Configs)
	require.Equal(t, "install_maven.json", javaConfig[""].MavenInstallFile())
}

func TestConfigureWarnsOnDuplicateResolveDirectives(t *testing.T) {
	lang := NewLanguage().(*javaLang)
	var logs bytes.Buffer
	lang.logger = zerolog.New(&logs)
	configurer := NewConfigurer(lang)

	c := testtools.NewTestConfig(t, []config.Configurer{configurer}, []language.Language{}, nil)

	f, err := rule.LoadData("BUILD.bazel", "", []byte(
		"# gazelle:resolve java com.example @maven//:one\n"+
			"# gazelle:resolve java com.example @maven//:two\n"))
	require.NoError(t, err)

	configurer.Configure(c, "", f)

	require.Contains(t, logs.String(), "conflicting gazelle:resolve directives")
	require.Contains(t, logs.String(), "@maven//:one")
	require.Contains(t, logs.String(), "@maven//:two")
}

func TestKotlinModuleNameDirective(t *testing.T) {
	c, _, configurers := testConfig(t)
	parentFile, err := rule.LoadData("service/BUILD.bazel", "service", []byte(`# gazelle:java_kotlin_module_name service_module
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, configurer := range configurers {
		configurer.Configure(c, "service", parentFile)
	}

	childFile := rule.EmptyFile("service/child/BUILD.bazel", "service/child")
	for _, configurer := range configurers {
		configurer.Configure(c, "service/child", childFile)
	}

	configs := c.Exts[languageName].(javaconfig.Configs)
	if got := configs["service/child"].KotlinModuleName(); got != "service_module" {
		t.Fatalf("child KotlinModuleName() = %q, want service_module", got)
	}
}

func TestSourceSetDetectionIncludesKotlin(t *testing.T) {
	for _, directory := range []string{"java", "kotlin", "resources"} {
		for _, sourceSet := range []string{"main", "test", "sample"} {
			t.Run(sourceSet+"/"+directory, func(t *testing.T) {
				c, langs, configurers := testConfig(t, "-repo_root="+t.TempDir(), "-java-batch-size=0")
				root := "service/src/" + sourceSet
				rel := root + "/" + directory + "/com/example"
				for _, pkg := range []string{"", "service", "service/src", root, root + "/" + directory, root + "/" + directory + "/com", rel} {
					for _, configurer := range configurers {
						configurer.Configure(c, pkg, nil)
					}
				}
				t.Cleanup(langs[1].(*javaLang).parser.ServerManager().Shutdown)
				cfg := c.Exts[languageName].(javaconfig.Configs)[rel]
				require.Equal(t, root, cfg.SourcesetRoot())
				require.Equal(t, root+"/resources", cfg.StripResourcesPrefix())
			})
		}
	}
}

func TestKotlinTestFriendsUseConfiguredSourceSetRoots(t *testing.T) {
	for _, layout := range []string{"src", "sources"} {
		t.Run(layout, func(t *testing.T) {
			c, langs, configurers := testConfig(t, "-repo_root="+t.TempDir(), "-java-batch-size=0")
			l := langs[1].(*javaLang)
			ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return l.Resolver })
			pkg := types.NewPackageName("com.example")
			ownMain := "sample/core/" + layout + "/main/java/com/example"
			foreignMain := "sample/support/" + layout + "/main/kotlin/com/example"
			testDirectory := "sample/core/" + layout + "/test/kotlin/com/example"
			for _, source := range []struct{ directory, root string }{
				{ownMain, "sample/core/" + layout + "/main"},
				{foreignMain, "sample/support/" + layout + "/main"},
				{testDirectory, "sample/core/" + layout + "/test"},
			} {
				directory, root := source.directory, source.root
				f := rule.EmptyFile(directory+"/BUILD.bazel", directory)
				if layout == "sources" {
					f.Directives = append(f.Directives, rule.Directive{Key: javaconfig.JavaSourcesetRoot, Value: root})
				}
				parts := strings.Split(directory, "/")
				for i := range parts {
					rel := strings.Join(parts[:i+1], "/")
					if c.Exts[languageName].(javaconfig.Configs)[rel] != nil {
						continue
					}
					var file *rule.File
					if rel == directory {
						file = f
					}
					for _, configurer := range configurers {
						configurer.Configure(c, rel, file)
					}
				}
				require.Equal(t, root, c.Exts[languageName].(javaconfig.Configs)[directory].SourcesetRoot())
				if directory == testDirectory {
					continue
				}
				r := rule.NewRule("kt_jvm_library", "library")
				r.SetAttr("srcs", []string{"Main.kt"})
				r.SetPrivateAttr(packagesKey, []types.ResolvableJavaPackage{*types.NewResolvableJavaPackage(pkg, false, false)})
				l.kotlinLibraries["//"+directory+":library"] = true
				ix.AddRule(c, r, f)
			}
			t.Cleanup(l.parser.ServerManager().Shutdown)
			ix.Finish()
			consumer := rule.NewRule("java_test_suite", "example")
			consumer.SetAttr("srcs", []string{"ExampleTest.kt"})
			input := types.ResolveInput{PackageNames: sorted_set.NewSortedSetFn([]types.PackageName{pkg}, types.PackageNameLess)}
			l.Resolver.populateAssociatesAttr(c, ix, input, consumer, true, label.New("", testDirectory, "example"))
			excludeKotlinAssociatesFromDeps(c, consumer, label.New("", testDirectory, "example"))
			require.Equal(t, []string{"//" + ownMain + ":library"}, consumer.AttrStrings("associates"))
		})
	}
}

func TestAdditionalExportKindsAreInheritedAndCanBeReplaced(t *testing.T) {
	c, _, configurers := testConfig(t)
	for _, tc := range []struct{ pkg, directive string }{
		{"service", "generated_jvm_library custom_library"},
		{"service/child", ""},
		{"service/override", "other_library"},
		{"service/cleared", " "},
	} {
		content := ""
		if tc.directive != "" {
			content = "# gazelle:java_export_additional_kinds " + tc.directive + "\n"
		}
		f, err := rule.LoadData(tc.pkg+"/BUILD.bazel", tc.pkg, []byte(content))
		require.NoError(t, err)
		for _, configurer := range configurers {
			configurer.Configure(c, tc.pkg, f)
		}
	}
	configs := c.Exts[languageName].(javaconfig.Configs)
	require.Equal(t, []string{"generated_jvm_library", "custom_library"}, configs["service/child"].AdditionalExportKinds())
	require.Equal(t, []string{"other_library"}, configs["service/override"].AdditionalExportKinds())
	require.Empty(t, configs["service/cleared"].AdditionalExportKinds())
	require.Equal(t, configs["service/child"].AdditionalExportKinds(), configs["service"].AdditionalExportKinds())
}

func TestResolveToJavaExportsDirectiveScopesActualDependencies(t *testing.T) {
	c, langs, configurers := testConfig(t, "-java-batch-size=0")
	l := langs[1].(*javaLang)
	l.mavenResolver = NewTestMavenResolver()
	for _, entry := range []struct{ directory, directive string }{
		{"", "true"},
		{"module", ""},
		{"source", "false"},
		{"source/inherited", ""},
		{"source/publication", "true"},
		{"source/publication/inherited", ""},
		{"sibling", ""},
	} {
		content := ""
		if entry.directive != "" {
			content = "# gazelle:java_resolve_to_java_exports " + entry.directive + "\n"
		}
		file, err := rule.LoadData(entry.directory+"/BUILD.bazel", entry.directory, []byte(content))
		require.NoError(t, err)
		for _, configurer := range configurers {
			configurer.Configure(c, entry.directory, file)
		}
	}
	t.Cleanup(l.parser.ServerManager().Shutdown)
	producer, err := rule.LoadData("module/BUILD.bazel", "module", []byte(`
java_library(name = "member", srcs = ["Api.java"], visibility = ["//visibility:public"])
java_export(name = "publication", exports = [":member"], visibility = ["//visibility:public"])
`))
	require.NoError(t, err)
	pkg := types.NewPackageName("example.api")
	api := types.NewClassName(pkg, "Api")
	member := producer.Rules[0]
	member.SetPrivateAttr(packagesKey, []types.ResolvableJavaPackage{*types.NewResolvableJavaPackage(pkg, false, false)})
	member.SetPrivateAttr(classesKey, []types.ClassName{api})
	ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return l.Resolver })
	for _, declaration := range producer.Rules {
		ix.AddRule(c, declaration, producer)
	}
	ix.Finish()
	jr := l.Resolver
	jr.ensureProviders(c)
	for _, entry := range []struct{ directory, target string }{
		{"source", "member"},
		{"source/inherited", "member"},
		{"source/publication", "publication"},
		{"source/publication/inherited", "publication"},
		{"sibling", "publication"},
	} {
		t.Run(entry.directory, func(t *testing.T) {
			consumer := rule.NewRule("java_library", "consumer")
			input := types.ResolveInput{
				PackageNames:         sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
				ImportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{pkg}, types.PackageNameLess),
				ImportedClasses:      sorted_set.NewSortedSetFn([]types.ClassName{api}, types.ClassNameLess),
				ExportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
				ExportedClassNames:   sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
			}
			jr.Resolve(c, ix, nil, consumer, input, label.New("", entry.directory, "consumer"))
			require.Equal(t, []string{"//module:" + entry.target}, consumer.AttrStrings("deps"))
		})
	}
}
