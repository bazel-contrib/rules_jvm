package compilation

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestResourceFactsSortAndCopyFilesWithoutChangingInputs(t *testing.T) {
	files := []string{"assets/z.conf", "assets/a.conf", "assets/z.conf"}
	facts, err := NewResourceFacts(ResourceFactsInput{
		Directory: "./assets/",
		SourceSet: Test,
		Files:     files,
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"assets/z.conf", "assets/a.conf", "assets/z.conf"}; !reflect.DeepEqual(files, want) {
		t.Errorf("input files = %v, want %v", files, want)
	}
	files[0] = "changed"
	facts.Files()[0] = "also-changed"
	if got, want := facts.Files(), []string{"assets/a.conf", "assets/z.conf"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Files() = %v, want %v", got, want)
	}
	if got, want := facts.PackageRelativeFiles(), []string{"a.conf", "z.conf"}; !reflect.DeepEqual(got, want) {
		t.Errorf("PackageRelativeFiles() = %v, want %v", got, want)
	}
	if got := facts.Directory(); got != "assets" {
		t.Errorf("Directory() = %q, want assets", got)
	}
	if got := facts.SourceSet(); got != Test {
		t.Errorf("SourceSet() = %s, want test", got)
	}
}

func TestResourceFactsRequireAValidOwningSourceSet(t *testing.T) {
	for _, sourceSet := range []SourceSet{"", " ", "main:other"} {
		if _, err := NewResourceFacts(ResourceFactsInput{SourceSet: sourceSet}); err == nil {
			t.Errorf("NewResourceFacts() accepted source set %q", sourceSet)
		}
	}
}

func TestDiscoverResourceFactsExcludesJvmSourcesAndStopsAtPackageBoundaries(t *testing.T) {
	repoRoot := t.TempDir()
	resDir := filepath.Join(repoRoot, "src/main/resources")
	for _, sub := range []string{"nested", "subpkg_build", "subpkg_bazel", "only_jvm"} {
		if err := os.MkdirAll(filepath.Join(resDir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range map[string]string{
		"BUILD.bazel":              "# root build",
		"root.conf":                "root",
		"Root.java":                "class Root {}",
		"Root.kt":                  "class Root",
		"nested/kept.yaml":         "kept: true",
		"nested/Ignored.kt":        "class Ignored",
		"only_jvm/Ignored.java":    "class Ignored {}",
		"subpkg_build/BUILD":       "filegroup(name = \"resources\")",
		"subpkg_build/owned.txt":   "owned by subpkg",
		"subpkg_bazel/BUILD.bazel": "filegroup(name = \"resources\")",
		"subpkg_bazel/owned.txt":   "owned by subpkg",
	} {
		if err := os.WriteFile(filepath.Join(resDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	facts, owned, err := DiscoverResourceFacts(repoRoot, "src/main/resources", Production)
	if err != nil {
		t.Fatal(err)
	}
	if !owned {
		t.Fatal("DiscoverResourceFacts() owned = false, want true")
	}
	if got, want := facts.Directory(), "src/main/resources"; got != want {
		t.Errorf("Directory() = %q, want %q", got, want)
	}
	if got, want := facts.Files(), []string{
		"src/main/resources/nested/kept.yaml",
		"src/main/resources/root.conf",
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("Files() = %v, want %v", got, want)
	}
	if got, want := facts.PackageRelativeFiles(), []string{
		"nested/kept.yaml",
		"root.conf",
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("PackageRelativeFiles() = %v, want %v", got, want)
	}
}

func TestDiscoverResourceFactsHandlesEmptyMissingAndUnreadableDirectories(t *testing.T) {
	repoRoot := t.TempDir()
	emptyDir := filepath.Join(repoRoot, "src/empty/resources")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(emptyDir, "BUILD.bazel"), []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(emptyDir, "Only.kt"), []byte("class Only"), 0o644); err != nil {
		t.Fatal(err)
	}

	facts, owned, err := DiscoverResourceFacts(repoRoot, "src/empty/resources", Production)
	if err != nil {
		t.Fatalf("empty dir err = %v, want nil", err)
	}
	if owned || len(facts.Files()) != 0 {
		t.Errorf("empty dir = (%v, %v), want (false, empty)", owned, facts.Files())
	}

	_, owned, err = DiscoverResourceFacts(repoRoot, "src/missing/resources", Production)
	if err != nil || owned {
		t.Errorf("missing dir = (%v, %v), want (false, nil)", owned, err)
	}

	notADir := filepath.Join(repoRoot, "not-a-directory")
	if err := os.WriteFile(notADir, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, owned, err := DiscoverResourceFacts(repoRoot, "not-a-directory", Production); err == nil || owned {
		t.Errorf("file path = (%v, %v), want read error", owned, err)
	}
	if owned, err := HasOwnedResourceFiles(repoRoot, "not-a-directory"); err == nil || owned {
		t.Errorf("HasOwnedResourceFiles(file path) = (%v, %v), want read error", owned, err)
	}
}

func TestDiscoverResourceFactsFromEntriesRespectsSeededEntries(t *testing.T) {
	repoRoot := t.TempDir()
	resDir := filepath.Join(repoRoot, "src/main/resources")
	for _, sub := range []string{"included_sub", "excluded_sub"} {
		if err := os.MkdirAll(filepath.Join(resDir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range map[string]string{
		"kept.conf":              "kept",
		"excluded.conf":          "excluded by gazelle",
		"Ignored.kt":             "class Ignored",
		"included_sub/file.yaml": "included",
		"excluded_sub/file.yaml": "excluded by gazelle",
	} {
		if err := os.WriteFile(filepath.Join(resDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	facts, owned, err := DiscoverResourceFactsFromEntries(
		repoRoot,
		"src/main/resources",
		Production,
		[]string{"kept.conf", "Ignored.kt"},
		[]string{"included_sub"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !owned {
		t.Fatal("DiscoverResourceFactsFromEntries() owned = false, want true")
	}
	if got, want := facts.PackageRelativeFiles(), []string{
		"included_sub/file.yaml",
		"kept.conf",
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("PackageRelativeFiles() = %v, want %v", got, want)
	}
}
