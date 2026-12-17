package gazelle

import (
	"bytes"
	"testing"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/javaconfig"
	"github.com/bazelbuild/bazel-gazelle/config"
	"github.com/bazelbuild/bazel-gazelle/language"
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
