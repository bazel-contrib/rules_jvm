package gazelle

import (
	"reflect"
	"testing"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/javaconfig"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/bazelbuild/bazel-gazelle/config"
	"github.com/bazelbuild/bazel-gazelle/label"
	"github.com/bazelbuild/bazel-gazelle/rule"
)

func TestKotlinAssociateDependenciesUseLabelIdentity(t *testing.T) {
	for _, tc := range []struct{ associate, dependency string }{
		{":friend", "//module:friend"},
		{"//module:friend", ":friend"},
		{"@workspace//module:friend", ":friend"},
		{"//module", "//module:module"},
		{"@external//module:friend", "@external//module:friend"},
	} {
		t.Run(tc.associate+"/"+tc.dependency, func(t *testing.T) {
			c := config.New()
			c.RepoName = "workspace"
			r := rule.NewRule("kt_jvm_library", "consumer")
			r.SetAttr("associates", []string{tc.associate})
			unrelated := []string{"//other:friend", "@other//module:friend"}
			r.SetAttr("deps", append([]string{tc.dependency}, unrelated...))
			excludeKotlinAssociatesFromDeps(c, r, label.New("workspace", "module", "consumer"))
			if got := r.AttrStrings("deps"); !reflect.DeepEqual(got, unrelated) {
				t.Fatalf("deps = %v, want %v", got, unrelated)
			}
			r.SetAttr("deps", []string{tc.dependency})
			excludeKotlinAssociatesFromDeps(c, r, label.New("workspace", "module", "consumer"))
			if r.Attr("deps") != nil {
				t.Fatal("deps must be removed when every dependency is an associate")
			}
		})
	}
}

func TestExplicitModuleNamePreservesCompilerInputBeforeAutomaticFriends(t *testing.T) {
	c := config.New()
	pc := javaconfig.New(".")
	pc.SetModuleGranularity("scc")
	c.Exts[languageName] = javaconfig.Configs{"module": pc}
	l := NewLanguage().(*javaLang)
	l.kotlinLibraries["//module:dependency"] = true
	r := rule.NewRule("kt_jvm_library", "owner")
	r.SetAttr("srcs", []string{"Owner.kt"})
	r.SetAttr("module_name", "retained")
	r.SetAttr("deps", []string{":dependency"})
	l.Resolver.populateAssociatesAttr(c, nil, types.ResolveInput{}, r, false, label.New("", "module", "owner"))
	excludeKotlinAssociatesFromDeps(c, r, label.New("", "module", "owner"))
	if r.AttrString("module_name") != "retained" || r.Attr("associates") != nil || len(r.AttrStrings("deps")) != 1 {
		t.Fatalf("explicit compiler input was replaced by automatic friends: %s", r.AttrString("module_name"))
	}
}

func TestGeneratedModuleNameIsRecalculatedAfterDirectiveChange(t *testing.T) {
	c := config.New()
	pc := javaconfig.New(".")
	pc.SetModuleGranularity("scc")
	pc.SetKotlinModuleName("first")
	c.Exts[languageName] = javaconfig.Configs{"module": pc}
	jr := NewLanguage().(*javaLang).Resolver
	first := rule.NewRule("kt_jvm_library", "leaf")
	first.SetAttr("srcs", []string{"Leaf.kt"})
	jr.populateAssociatesAttr(c, nil, types.ResolveInput{}, first, false, label.New("", "module", "leaf"))
	f := rule.EmptyFile("module/BUILD.bazel", "module")
	first.Insert(f)
	f.Sync()
	pc.SetKotlinModuleName("second")
	next := rule.NewRule("kt_jvm_library", "leaf")
	next.SetAttr("srcs", []string{"Leaf.kt"})
	copyExistingModuleName(f, next, pc)
	jr.populateAssociatesAttr(c, nil, types.ResolveInput{}, next, false, label.New("", "module", "leaf"))
	if got := next.AttrString("module_name"); got != "second" {
		t.Fatalf("module_name = %q, want updated directive", got)
	}
}

func TestGeneratedSccLeafCanGainAnAutomaticFriend(t *testing.T) {
	c := config.New()
	pc := javaconfig.New(".")
	pc.SetModuleGranularity("scc")
	c.Exts[languageName] = javaconfig.Configs{"module": pc}
	l := NewLanguage().(*javaLang)
	jr := l.Resolver
	first := rule.NewRule("kt_jvm_library", "leaf")
	first.SetAttr("srcs", []string{"Leaf.kt"})
	jr.populateAssociatesAttr(c, nil, types.ResolveInput{}, first, false, label.New("", "module", "leaf"))
	f := rule.EmptyFile("module/BUILD.bazel", "module")
	first.Insert(f)
	f.Sync()
	next := rule.NewRule("kt_jvm_library", "leaf")
	next.SetAttr("srcs", []string{"Leaf.kt"})
	copyExistingModuleName(f, next, pc)
	next.SetAttr("deps", []string{":base"})
	l.kotlinLibraries["//module:base"] = true
	jr.populateAssociatesAttr(c, nil, types.ResolveInput{}, next, false, label.New("", "module", "leaf"))
	if got := next.AttrStrings("associates"); len(got) != 1 || got[0] != ":base" || next.Attr("module_name") != nil {
		t.Fatalf("leaf retained stale module_name instead of friendship: %v", got)
	}
}

func TestCopyModuleNamePreservesExplicitAndKeptInputs(t *testing.T) {
	pc := javaconfig.New(".")
	pc.SetModuleGranularity("scc")
	for _, declaration := range []string{
		`module_name = "custom",`,
		`module_name = "module", # keep`,
		`# keep
 module_name = "old", # gazelle:generated module_name`,
	} {
		f, err := rule.LoadData("module/BUILD.bazel", "module", []byte("kt_jvm_library(name = \"library\",\n"+declaration+"\n)"))
		if err != nil {
			t.Fatal(err)
		}
		// The kept legacy default must survive alongside custom compiler inputs.
		generated := rule.NewRule("kt_jvm_library", "library")
		copyExistingModuleName(f, generated, pc)
		if generated.AttrString("module_name") != f.Rules[0].AttrString("module_name") {
			t.Fatalf("explicit input lost: %s", declaration)
		}
	}
}

func TestGeneratedModuleNameSurvivesRuleMerge(t *testing.T) {
	c := config.New()
	pc := javaconfig.New(".")
	pc.SetModuleGranularity("scc")
	c.Exts[languageName] = javaconfig.Configs{"module": pc}
	generated := rule.NewRule("kt_jvm_library", "library")
	generated.SetAttr("srcs", []string{"Library.kt"})
	NewLanguage().(*javaLang).Resolver.populateAssociatesAttr(c, nil, types.ResolveInput{}, generated, false, label.New("", "module", "library"))
	merged := rule.NewRule("kt_jvm_library", "library")
	rule.MergeRules(generated, merged, map[string]bool{"module_name": true}, "BUILD.bazel")
	f := rule.EmptyFile("module/BUILD.bazel", "module")
	merged.Insert(f)
	parsed, err := rule.LoadData(f.Path, f.Pkg, f.Format())
	if err != nil {
		t.Fatal(err)
	}
	if !generatedModuleName(parsed.Rules[0]) {
		t.Fatal("BUILD emission lost managed module-name provenance")
	}
}
