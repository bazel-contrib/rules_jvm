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
