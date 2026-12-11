package maven

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func Test_loadConfiguration_v1(t *testing.T) {
	cfg, err := loadConfiguration("testdata/v1_maven_install.json")
	require.NoError(t, err)

	require.ElementsMatch(t, cfg.ListDependencies(), []string{
		"com.google.code.findbugs:jsr305:3.0.2",
		"com.google.errorprone:error_prone_annotations:2.11.0",
		"com.google.guava:failureaccess:1.0.1",
		"com.google.guava:guava:31.1-jre",
		"com.google.guava:listenablefuture:9999.0-empty-to-avoid-conflict-with-guava",
		"com.google.j2objc:j2objc-annotations:1.3",
		"org.checkerframework:checker-qual:3.12.0",
	})

	require.Equal(t, cfg.GetDependencyCoordinates("com.google.guava:guava:31.1-jre"), "com.google.guava:guava:31.1-jre")
	require.ElementsMatch(t, cfg.ListDirectDependencies("com.google.guava:guava:31.1-jre"), []string{
		"com.google.code.findbugs:jsr305:3.0.2",
		"com.google.errorprone:error_prone_annotations:2.11.0",
		"com.google.guava:failureaccess:1.0.1",
		"com.google.guava:listenablefuture:9999.0-empty-to-avoid-conflict-with-guava",
		"com.google.j2objc:j2objc-annotations:1.3",
		"org.checkerframework:checker-qual:3.12.0",
	})

	require.ElementsMatch(t, cfg.ListDependencyPackages("com.google.guava:guava:31.1-jre"), []string{
		"com.google.common.annotations",
		"com.google.common.base.internal",
		"com.google.common.base",
		"com.google.common.cache",
		"com.google.common.collect",
		"com.google.common.escape",
		"com.google.common.eventbus",
		"com.google.common.graph",
		"com.google.common.hash",
		"com.google.common.html",
		"com.google.common.io",
		"com.google.common.math",
		"com.google.common.net",
		"com.google.common.primitives",
		"com.google.common.reflect",
		"com.google.common.util.concurrent",
		"com.google.common.xml",
		"com.google.thirdparty.publicsuffix",
	})
}

func Test_loadConfiguration_v2(t *testing.T) {
	cfg, err := loadConfiguration("testdata/v2_maven_install.json")
	require.NoError(t, err)

	require.ElementsMatch(t, cfg.ListDependencies(), []string{
		"com.google.code.findbugs:jsr305",
		"com.google.errorprone:error_prone_annotations",
		"com.google.guava:failureaccess",
		"com.google.guava:guava",
		"com.google.guava:listenablefuture",
		"com.google.j2objc:j2objc-annotations",
		"org.checkerframework:checker-qual",
	})

	require.Equal(t, cfg.GetDependencyCoordinates("com.google.guava:guava"), "com.google.guava:guava:31.1-jre")
	require.ElementsMatch(t, cfg.ListDirectDependencies("com.google.guava:guava"), []string{
		"com.google.code.findbugs:jsr305",
		"com.google.errorprone:error_prone_annotations",
		"com.google.guava:failureaccess",
		"com.google.guava:listenablefuture",
		"com.google.j2objc:j2objc-annotations",
		"org.checkerframework:checker-qual",
	})

	require.ElementsMatch(t, cfg.ListDependencyPackages("com.google.guava:guava"), []string{
		"com.google.common.annotations",
		"com.google.common.base.internal",
		"com.google.common.base",
		"com.google.common.cache",
		"com.google.common.collect",
		"com.google.common.escape",
		"com.google.common.eventbus",
		"com.google.common.graph",
		"com.google.common.hash",
		"com.google.common.html",
		"com.google.common.io",
		"com.google.common.math",
		"com.google.common.net",
		"com.google.common.primitives",
		"com.google.common.reflect",
		"com.google.common.util.concurrent",
		"com.google.common.xml",
		"com.google.thirdparty.publicsuffix",
	})
}

func Test_loadConfiguration_v3(t *testing.T) {
	cfg, err := loadConfiguration("testdata/v3_maven_install.json")
	require.NoError(t, err)

	require.ElementsMatch(t, cfg.ListDependencies(), []string{
		"com.google.code.findbugs:jsr305",
		"com.google.errorprone:error_prone_annotations",
		"com.google.guava:failureaccess",
		"com.google.guava:guava",
		"com.google.guava:listenablefuture",
		"com.google.j2objc:j2objc-annotations",
		"org.checkerframework:checker-qual",
	})

	require.Equal(t, cfg.GetDependencyCoordinates("com.google.guava:guava"), "com.google.guava:guava:31.1-jre")
	require.ElementsMatch(t, cfg.ListDirectDependencies("com.google.guava:guava"), []string{
		"com.google.code.findbugs:jsr305",
		"com.google.errorprone:error_prone_annotations",
		"com.google.guava:failureaccess",
		"com.google.guava:listenablefuture",
		"com.google.j2objc:j2objc-annotations",
		"org.checkerframework:checker-qual",
	})

	require.ElementsMatch(t, cfg.ListDependencyPackages("com.google.guava:guava"), []string{
		"com.google.common.annotations",
		"com.google.common.base.internal",
		"com.google.common.base",
		"com.google.common.cache",
		"com.google.common.collect",
		"com.google.common.escape",
		"com.google.common.eventbus",
		"com.google.common.graph",
		"com.google.common.hash",
		"com.google.common.html",
		"com.google.common.io",
		"com.google.common.math",
		"com.google.common.net",
		"com.google.common.primitives",
		"com.google.common.reflect",
		"com.google.common.util.concurrent",
		"com.google.common.xml",
		"com.google.thirdparty.publicsuffix",
	})
}

func Test_loadConfiguration_v4(t *testing.T) {
	cfg, err := loadConfiguration("testdata/v4_maven_install.json")
	require.NoError(t, err)

	require.ElementsMatch(t, cfg.ListDependencies(), []string{
		"android.arch.core:runtime:aar",
		"com.example:lib",
		"com.example:lib:jar:test-fixtures",
		"com.google.code.findbugs:jsr305",
		"com.google.errorprone:error_prone_annotations",
		"com.google.guava:failureaccess",
		"com.google.guava:guava",
		"com.google.guava:guava-bom",
		"com.google.guava:listenablefuture",
		"com.google.j2objc:j2objc-annotations",
		"com.google.protobuf:protoc:exe:linux-x86_64",
		"net.sf.json-lib:json-lib",
		"net.sf.json-lib:json-lib:jar:jdk15",
		"org.checkerframework:checker-qual",
	})

	require.Equal(t, "com.google.guava:guava:31.1-jre", cfg.GetDependencyCoordinates("com.google.guava:guava"))
	require.Equal(t, "android.arch.core:runtime:aar:1.1.1", cfg.GetDependencyCoordinates("android.arch.core:runtime:aar"))
	require.Equal(t, "com.example:lib:jar:test-fixtures:1.0", cfg.GetDependencyCoordinates("com.example:lib:jar:test-fixtures"))
	require.Equal(t, "com.google.protobuf:protoc:exe:linux-x86_64:3.21.12", cfg.GetDependencyCoordinates("com.google.protobuf:protoc:exe:linux-x86_64"))
	require.Equal(t, "com.google.guava:guava-bom:31.1-jre", cfg.GetDependencyCoordinates("com.google.guava:guava-bom"))
	require.ElementsMatch(t, cfg.ListDirectDependencies("com.google.guava:guava"), []string{
		"com.google.code.findbugs:jsr305",
		"com.google.errorprone:error_prone_annotations",
		"com.google.guava:failureaccess",
		"com.google.guava:listenablefuture",
		"com.google.j2objc:j2objc-annotations",
		"org.checkerframework:checker-qual",
	})
	require.Nil(t, cfg.ListDependencyPackages("com.google.guava:guava"))
	require.Nil(t, cfg.ListDependencyClasses("com.google.guava:guava"))
}

func Test_loadConfiguration_v4_minimalAndErrors(t *testing.T) {
	writeTemp := func(t *testing.T, content string) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "maven_install.json")
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
		return p
	}

	t.Run("minimal empty v4", func(t *testing.T) {
		cfg, err := loadConfiguration(writeTemp(t, `{"version": "4", "artifacts": []}`))
		require.NoError(t, err)
		require.Empty(t, cfg.ListDependencies())
	})

	t.Run("invalid row length", func(t *testing.T) {
		_, err := loadConfiguration(writeTemp(t, `{"version": "4", "artifacts": [["g:a:1", "sha"]]}`))
		require.Error(t, err)
	})

	t.Run("null coordinate", func(t *testing.T) {
		_, err := loadConfiguration(writeTemp(t, `{"version": "4", "artifacts": [[null, null, 1]]}`))
		require.Error(t, err)
	})

	t.Run("invalid coordinate", func(t *testing.T) {
		_, err := loadConfiguration(writeTemp(t, `{"version": "4", "artifacts": [["g:a", null, 1]]}`))
		require.Error(t, err)
	})

	t.Run("duplicate identity", func(t *testing.T) {
		_, err := loadConfiguration(writeTemp(t, `{"version": "4", "artifacts": [["g:a:1", null, 1], ["g:a:2", null, 2]]}`))
		require.Error(t, err)
	})
}
