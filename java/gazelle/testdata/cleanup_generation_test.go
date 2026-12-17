package testdata_test

import (
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bazelbuild/bazel-gazelle/testtools"
	"github.com/bazelbuild/rules_go/go/runfiles"
)

var gazelleBinaryPath = flag.String("gazelle_binary_path", "", "Runfiles path to the JVM+proto Gazelle binary.")

func fixtureContent(t *testing.T, path string) string {
	t.Helper()
	location, err := runfiles.Rlocation("contrib_rules_jvm/java/gazelle/testdata/aggregate_proto_cleanup/" + path)
	if err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(location)
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(content), "\r\n", "\n")
}

func TestAggregateCleanupPreservesProtoAndRemovesJvmOnlyBuildsAcrossRuns(t *testing.T) {
	binary, err := runfiles.Rlocation(*gazelleBinaryPath)
	if err != nil {
		t.Fatal(err)
	}
	binary, err = filepath.Abs(binary)
	if err != nil {
		t.Fatal(err)
	}
	for _, granularity := range []string{"module", "scc"} {
		for _, proto := range []bool{false, true} {
			name := granularity + "/jvm"
			if proto {
				name += "+proto"
			}
			t.Run(name, func(t *testing.T) {
				var inputs []testtools.FileSpec
				for _, path := range []string{"WORKSPACE", "maven_install.json", "a/BUILD.in", "a/sub/BUILD.in", "a/sub/Shared.java", "a/sub/example.proto"} {
					if !proto && strings.HasSuffix(path, ".proto") {
						continue
					}
					content := fixtureContent(t, path)
					if path == "a/BUILD.in" {
						content = strings.ReplaceAll(content, "granularity module", "granularity "+granularity)
					}
					if proto && path == "a/sub/Shared.java" {
						content = "package consumer;\nimport example.ExampleOuterClass;\npublic class Shared { private ExampleOuterClass value; }\n"
					}
					inputs = append(inputs, testtools.FileSpec{Path: strings.ReplaceAll(path, ".in", ".bazel"), Content: content})
				}
				root, cleanup := testtools.CreateFiles(t, inputs)
				defer cleanup()
				var firstRoot []byte
				for run := 1; run <= 2; run++ {
					cmd := exec.Command(binary, "-repo_root="+root)
					cmd.Dir = root
					cmd.Env = append(os.Environ(), "BUILD_WORKSPACE_DIRECTORY="+root)
					if output, err := cmd.CombinedOutput(); err != nil {
						t.Fatalf("run %d: %v\n%s", run, err, output)
					}
					if run == 1 {
						firstRoot, err = os.ReadFile(filepath.Join(root, "a/BUILD.bazel"))
						if err != nil {
							t.Fatal(err)
						}
						if proto && !strings.Contains(string(firstRoot), `deps = ["//a/sub:example_java_library"]`) {
							t.Fatalf("generated proto provider was not resolved:\n%s", firstRoot)
						}
					}
					goldens := []testtools.FileSpec{{Path: "a/BUILD.bazel", Content: string(firstRoot)}}
					if proto {
						goldens = append(goldens, testtools.FileSpec{Path: "a/sub/BUILD.bazel", Content: fixtureContent(t, "a/sub/BUILD.out")})
					} else if _, err := os.Stat(filepath.Join(root, "a/sub/BUILD.bazel")); !os.IsNotExist(err) {
						t.Fatalf("run %d: obsolete JVM BUILD still exists, error %v", run, err)
					}
					for _, golden := range goldens {
						got, err := os.ReadFile(filepath.Join(root, golden.Path))
						if err != nil || string(got) != golden.Content {
							t.Fatalf("run %d: %s changed: error %v\n%s", run, golden.Path, err, got)
						}
					}
				}
			})
		}
	}
}

func gazelleBinary(t *testing.T) string {
	t.Helper()
	binary, err := runfiles.Rlocation(*gazelleBinaryPath)
	if err != nil {
		t.Fatal(err)
	}
	abs, err := filepath.Abs(binary)
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

func runGazelle(t *testing.T, binary, root string, run int) []byte {
	t.Helper()
	cmd := exec.Command(binary, "-repo_root="+root)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "BUILD_WORKSPACE_DIRECTORY="+root)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("run %d: %v\n%s", run, err, output)
	}
	got, err := os.ReadFile(filepath.Join(root, "a/BUILD.bazel"))
	if err != nil {
		t.Fatal(err)
	}
	return got
}

type dependencyCleanupCase struct {
	subBuild    string
	wantSrc     string
	wantDeleted bool
}

func verifyDependencyBearingCleanup(t *testing.T, binary string, tc dependencyCleanupCase) {
	t.Helper()
	inputs := []testtools.FileSpec{
		{Path: "WORKSPACE", Content: fixtureContent(t, "WORKSPACE")},
		{Path: "maven_install.json", Content: fixtureContent(t, "maven_install.json")},
		{Path: "a/BUILD.bazel", Content: fixtureContent(t, "a/BUILD.in")},
		{Path: "a/sub/BUILD.bazel", Content: tc.subBuild},
		{Path: "a/sub/Shared.java", Content: fixtureContent(t, "a/sub/Shared.java")},
	}
	root, cleanup := testtools.CreateFiles(t, inputs)
	defer cleanup()

	firstRoot := runGazelle(t, binary, root, 1)
	if !strings.Contains(string(firstRoot), tc.wantSrc) {
		t.Fatalf("run 1: a/BUILD.bazel missing %s:\n%s", tc.wantSrc, firstRoot)
	}
	secondRoot := runGazelle(t, binary, root, 2)
	if string(secondRoot) != string(firstRoot) {
		t.Fatalf("run 2 changed a/BUILD.bazel:\nrun 1:\n%s\nrun 2:\n%s", firstRoot, secondRoot)
	}
	_, statErr := os.Stat(filepath.Join(root, "a/sub/BUILD.bazel"))
	if tc.wantDeleted && !os.IsNotExist(statErr) {
		t.Fatalf("obsolete child BUILD still exists, error %v", statErr)
	}
	if !tc.wantDeleted && statErr != nil {
		t.Fatalf("expected child BUILD to survive, error %v", statErr)
	}
}

func TestAggregateCleanupProjectsSourceLabelsForDependencyBearingBuilds(t *testing.T) {
	binary := gazelleBinary(t)
	t.Run("unkept deps deleted on first run", func(t *testing.T) {
		verifyDependencyBearingCleanup(t, binary, dependencyCleanupCase{
			subBuild: `load("@rules_java//java:defs.bzl", "java_library")

java_library(
    name = "sub",
    srcs = ["Shared.java"],
    deps = ["//other"],
    exports = ["//other"],
)
`,
			wantSrc:     `srcs = ["sub/Shared.java"]`,
			wantDeleted: true,
		})
	})
	t.Run("kept dep preserves subpackage label", func(t *testing.T) {
		verifyDependencyBearingCleanup(t, binary, dependencyCleanupCase{
			subBuild: `load("@rules_java//java:defs.bzl", "java_library")

java_library(
    name = "sub",
    srcs = ["Shared.java"],
    deps = [
        "//other",  # keep
    ],
)
`,
			wantSrc:     `srcs = ["//a/sub:Shared.java"]`,
			wantDeleted: false,
		})
	})
}
