package gazelle

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/javaconfig"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/compilation"
	"github.com/bazelbuild/bazel-gazelle/rule"
	bzl "github.com/bazelbuild/buildtools/build"
)

func TestExplicitResourcesOverrideSourceSetInference(t *testing.T) {
	for _, resources := range []string{
		`["//other:manual"]`,
		`[RESOURCE_LABEL]`,
		`COMMON_RESOURCES + ["//other:manual"]`,
		`["//other:manual"] + COMMON_RESOURCES`,
		`select({"//conditions:default": ["//other:manual"]})`,
		`["//src/sample/resources", "//other:manual"]`,
	} {
		t.Run(resources, func(t *testing.T) {
			cfg := javaconfig.New(".")
			cfg.SetSourcesetRoot("src/sample")
			cfg.SetStripResourcesPrefix("src/sample/resources")
			file, err := rule.LoadData("module/BUILD.bazel", "module", []byte(`kt_jvm_library(name = "library", resources = `+resources+`)`))
			if err != nil {
				t.Fatal(err)
			}
			file, err = rule.LoadData(file.Path, file.Pkg, file.Format())
			if err != nil {
				t.Fatal(err)
			}
			want := resourceExpressionContents(file.Rules[0].Attr("resources"))
			for range 2 {
				generated := rule.NewRule("kt_jvm_library", "library")
				setDirectSourceSetResources(generated, file, cfg, []string{"//src/sample/resources:resources"})
				file, err = rule.LoadData(file.Path, file.Pkg, file.Format())
				if err != nil {
					t.Fatal(err)
				}
				if got := resourceExpressionContents(file.Rules[0].Attr("resources")); !slices.Equal(got, want) {
					t.Fatalf("resources = %v, want explicit expression %s", got, resources)
				}
				if file.Rules[0].Attr("resource_strip_prefix") != nil {
					t.Fatal("inference imposed a strip prefix on explicit resources")
				}
			}
		})
	}
}

func TestAnnotationResourcesPreserveExplicitPrefixExpressions(t *testing.T) {
	cfg := javaconfig.New(".")
	file, err := rule.LoadData("javatests/BUILD.bazel", "javatests", []byte(`java_test(
        name = "test",
        resource_strip_prefix = RESOURCE_PREFIX,
    )`))
	if err != nil {
		t.Fatal(err)
	}
	generated := rule.NewRule("java_test", "test")
	generated.SetAttr("resources", []string{"//other:manual"})
	setDirectSourceSetResources(generated, file, cfg, nil)
	if got := file.Rules[0].Attr("resource_strip_prefix"); got == nil || bzl.FormatString(got) != "RESOURCE_PREFIX" {
		t.Fatalf("strip prefix = %v, want explicit expression", got)
	}
}

func TestResourceCleanupPreservesPrefixForRemainingInputs(t *testing.T) {
	cfg := javaconfig.New(".")
	cfg.SetSourcesetRoot("src/sample")
	cfg.SetStripResourcesPrefix("src/sample/resources")
	file, err := rule.LoadData("module/BUILD.bazel", "module", []byte(`kt_jvm_library(
        name = "library",
        resources = ["//src/sample/resources", "//src/sample/resources:keep.txt"],
        resource_strip_prefix = "src/sample/resources",
    )`))
	if err != nil {
		t.Fatal(err)
	}
	removeStaleSourceSetResources("", file, cfg, kindClassifier{}, nil, "", nil, "")
	if got := file.Rules[0].AttrStrings("resources"); len(got) != 1 || got[0] != "//src/sample/resources:keep.txt" {
		t.Fatalf("resources = %v, want retained input", got)
	}
	if got := file.Rules[0].AttrString("resource_strip_prefix"); got != cfg.StripResourcesPrefix() {
		t.Fatalf("strip prefix = %q, want retained prefix", got)
	}
}

func TestResourceCleanupPreservesBinaryInputs(t *testing.T) {
	cfg := javaconfig.New(".")
	cfg.SetSourcesetRoot("src/sample")
	cfg.SetStripResourcesPrefix("src/sample/resources")
	file, err := rule.LoadData("module/BUILD.bazel", "module", []byte(`java_binary(
        name = "app",
        resources = ["//src/sample/resources"],
        resource_strip_prefix = "src/sample/resources",
        runtime_deps = ["//src/sample/resources:resources_lib"],
    )`))
	if err != nil {
		t.Fatal(err)
	}
	want := string(file.Format())
	removeStaleSourceSetResources("", file, cfg, kindClassifier{}, nil, "", nil, "")
	if got := string(file.Format()); got != want {
		t.Fatalf("cleanup changed explicit binary inputs:\n%s", got)
	}
}

func TestResourceDiscoveryDistinguishesMissingDirectoriesFromReadErrors(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "not-a-directory")
	if err := os.WriteFile(file, []byte("resource"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, owned, err := compilation.DiscoverResourceFacts(root, "not-a-directory", productionSourceSet); err == nil || owned {
		t.Fatalf("discovery = (%v, %v), want read error", owned, err)
	}
	if _, owned, err := compilation.DiscoverResourceFacts(root, "missing", productionSourceSet); err != nil || owned {
		t.Fatalf("discovery = (%v, %v), want confirmed absence", owned, err)
	}
}

func resourceExpressionContents(expression bzl.Expr) []string {
	var contents []string
	bzl.Walk(expression, func(value bzl.Expr, _ []bzl.Expr) {
		switch value := value.(type) {
		case *bzl.StringExpr:
			contents = append(contents, "string:"+value.Value)
		case *bzl.Ident:
			contents = append(contents, "identifier:"+value.Name)
		default:
			contents = append(contents, fmt.Sprintf("%T", value))
		}
	})
	return contents
}

func TestResourceReconciliationPreservesOtherRuleInputs(t *testing.T) {
	cfg := javaconfig.New(".")
	cfg.SetStripResourcesPrefix("src/sample/resources")
	file, err := rule.LoadData("module/BUILD.bazel", "module", []byte(`kt_jvm_library(name = "library", srcs = ["Explicit.kt"])`))
	if err != nil {
		t.Fatal(err)
	}
	existing := file.Rules[0]
	existing.SetPrivateAttr("metadata", "retained")
	generated := rule.NewRule("kt_jvm_library", "library")
	generated.SetPrivateAttr("metadata", "generated")
	generated.SetAttr("deps", []string{"//other:planned"})
	setDirectSourceSetResources(generated, file, cfg, []string{"//src/sample/resources:resources"})
	if got := existing.PrivateAttr("metadata"); got != "retained" {
		t.Fatalf("retained metadata = %v, want original value", got)
	}
	if existing.Attr("deps") != nil {
		t.Fatal("resource reconciliation changed dependency ownership")
	}
}
