package gazelle

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/javaconfig"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/bazelbuild/bazel-gazelle/label"
	"github.com/rs/zerolog"
)

func writeMavenInstallJSON(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func assertSharedPackageResolves(t *testing.T, lang *javaLang, cfg *javaconfig.Config, want label.Label) {
	t.Helper()
	pkg := types.NewPackageName("com.example.shared")
	got, err := lang.mavenResolverFor(cfg).Resolve(pkg, nil, cfg.MavenRepositoryName())
	if err != nil {
		t.Fatalf("Resolve(%s) failed: %v", pkg.Name, err)
	}
	if got != want {
		t.Errorf("Resolve(%s) = %v, want %v", pkg.Name, got, want)
	}
}

func TestMavenResolversPerSubtree(t *testing.T) {
	root := t.TempDir()
	writeMavenInstallJSON(t, filepath.Join(root, "maven_install.json"), `{
  "version": "2",
  "artifacts": {"com.example:root-only": {"version": "1.0.0"}},
  "packages": {"com.example:root-only": ["com.example.shared"]}
}`)
	writeMavenInstallJSON(t, filepath.Join(root, "sub", "maven_sub_install.json"), `{
  "version": "2",
  "artifacts": {"com.example:sub-only": {"version": "2.0.0"}},
  "packages": {"com.example:sub-only": ["com.example.shared"]}
}`)

	rootCfg := javaconfig.New(root)
	rootCfg.SetMavenInstallFile("maven_install.json")
	rootCfg.SetMavenRepositoryName("maven")

	subCfg := javaconfig.New(root)
	subCfg.SetMavenInstallFile("sub/maven_sub_install.json")
	subCfg.SetMavenRepositoryName("maven_sub")

	lang := &javaLang{logger: zerolog.Nop()}
	lang.ensureMavenResolver(mavenInstallOf(rootCfg))
	first := lang.mavenResolverFor(rootCfg)

	lang.ensureMavenResolver(mavenInstallOf(rootCfg))
	if lang.mavenResolverFor(rootCfg) != first {
		t.Fatalf("expected root resolver to be reused")
	}

	lang.ensureMavenResolver(mavenInstallOf(subCfg))
	second := lang.mavenResolverFor(subCfg)
	if second == first {
		t.Fatalf("expected subtree to receive its own Maven resolver")
	}
	lang.ensureMavenResolver(mavenInstallOf(subCfg))
	if lang.mavenResolverFor(subCfg) != second {
		t.Fatalf("expected subtree resolver to be reused")
	}

	assertSharedPackageResolves(t, lang, rootCfg, label.New("maven", "", "com_example_root_only"))
	assertSharedPackageResolves(t, lang, subCfg, label.New("maven_sub", "", "com_example_sub_only"))

	if lang.mavenResolverFor(nil) != first {
		t.Errorf("expected nil config to fall back to first resolver")
	}
}

func TestEnsureMavenResolverPreservesPresetResolver(t *testing.T) {
	root := t.TempDir()
	preset := NewTestMavenResolver()
	lang := &javaLang{
		logger:        zerolog.Nop(),
		mavenResolver: preset,
	}

	cfg := javaconfig.New(root)
	cfg.SetMavenInstallFile("nonexistent.json")
	lang.ensureMavenResolver(mavenInstallOf(cfg))

	if lang.mavenResolverFor(cfg) != preset {
		t.Fatalf("expected pre-populated mavenResolver to be preserved for first install")
	}
}
