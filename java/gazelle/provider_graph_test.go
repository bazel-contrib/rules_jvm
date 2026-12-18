package gazelle

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/javaconfig"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/compilation"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/maven"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/provider"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/sorted_set"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/bazelbuild/bazel-gazelle/config"
	"github.com/bazelbuild/bazel-gazelle/label"
	"github.com/bazelbuild/bazel-gazelle/resolve"
	"github.com/bazelbuild/bazel-gazelle/rule"
)

func TestSubtreeExportsOwnSourcePackagesAcrossGranularities(t *testing.T) {
	for _, granularity := range []string{"package", "module", "scc"} {
		t.Run(granularity, func(t *testing.T) {
			c := config.New()
			pc := javaconfig.New(".")
			if err := pc.SetModuleGranularity(granularity); err != nil {
				t.Fatal(err)
			}
			cfgs := javaconfig.Configs{}
			c.Exts[languageName] = cfgs
			l := NewLanguage().(*javaLang)
			jr := l.Resolver
			for _, pkg := range []string{"module", "module/nested"} {
				cfgs[pkg] = pc.NewChild()
				f, err := rule.LoadData(pkg+"/BUILD.bazel", pkg, []byte(`java_export(name = "`+filepath.Base(pkg)+`")`))
				if err != nil {
					t.Fatal(err)
				}
				jr.Imports(c, f.Rules[0], f)
			}
			for _, directory := range []string{"module/unused", "module/nested/member", "module/support", "module_two"} {
				cfgs[directory] = pc.NewChild()
				class := types.NewClassName(types.NewPackageName(strings.ReplaceAll(directory, "/", ".")), "Type")
				facts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
					Directory: directory, SourceSet: productionSourceSet, Files: []string{directory + "/Type.java"},
					PackageName: class.PackageName(), DeclaredClasses: []types.ClassName{class},
				})
				if err != nil {
					t.Fatal(err)
				}
				l.sourceFacts[directory] = facts
				pkg := directory
				if granularity != "package" && directory != "module_two" {
					pkg = "module"
					if strings.Contains(directory, "/nested/") {
						pkg = "module/nested"
					}
				}
				r := rule.NewRule("java_library", filepath.Base(directory))
				if directory == "module/support" {
					r.SetAttr("testonly", true)
				}
				source, err := filepath.Rel(filepath.FromSlash(pkg), filepath.FromSlash(directory+"/Type.java"))
				if err != nil {
					t.Fatal(err)
				}
				r.SetAttr("srcs", []string{filepath.ToSlash(source)})
				r.SetPrivateAttr(providerFactsKey, generatedProviderFacts{kind: "java_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{facts}})
				jr.Imports(c, r, rule.EmptyFile(pkg+"/BUILD.bazel", pkg))
			}
			jr.ensureProviders(c)
			for member, want := range map[string]string{"unused": "module", "member": "module/nested", "support": "", "module_two": ""} {
				for lbl := range jr.providerRules {
					if lbl.Name != member {
						continue
					}
					owner, found := jr.components.BoundaryForMember(lbl)
					if found != (want != "") || (found && owner != label.New("", want, filepath.Base(want))) {
						t.Errorf("owner of %s = %s, %t; want %q", lbl, owner, found, want)
					}
				}
			}
			if _, owned := jr.components.BoundaryForMember(label.New("", "module/nested", "nested")); owned {
				t.Error("parent acquired ownership of nested export")
			}
		})
	}
}

func TestSubtreeOwnershipSeparatesProductionAndSupportInOneDirectory(t *testing.T) {
	c := config.New()
	pc := javaconfig.New(".")
	c.Exts[languageName] = javaconfig.Configs{"module": pc, "module/member": pc}
	jr := NewLanguage().(*javaLang).Resolver
	f, err := rule.LoadData("module/BUILD.bazel", "module", []byte(`java_export(name = "module")`))
	if err != nil {
		t.Fatal(err)
	}
	jr.Imports(c, f.Rules[0], f)
	for _, name := range []string{"Production", "Support"} {
		facts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{Directory: "module/member", SourceSet: productionSourceSet, Files: []string{"module/member/" + name + ".java"}, PackageName: types.NewPackageName("example")})
		if err != nil {
			t.Fatal(err)
		}
		r := rule.NewRule("java_library", name)
		r.SetAttr("srcs", []string{name + ".java"})
		if name == "Support" {
			r.SetAttr("testonly", true)
		}
		r.SetPrivateAttr(providerFactsKey, generatedProviderFacts{kind: "java_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{facts}})
		jr.Imports(c, r, rule.EmptyFile("module/member/BUILD.bazel", "module/member"))
	}
	edges, err := jr.subtreeExportEdges(subtreeRegistryForTest(t, jr))
	if err != nil {
		t.Fatal(err)
	}
	var members []string
	for _, edge := range edges {
		members = append(members, edge.To.Name)
	}
	if !reflect.DeepEqual(members, []string{"Production", "Production"}) {
		t.Fatalf("owned members = %v, want only production containment and export", members)
	}
}

func TestSubtreeOwnershipStopsAtManualNestedPublications(t *testing.T) {
	for _, nested := range []string{`java_export(name = "publication", exports = ["//module/nested/member"])`, "# keep\njava_export(name = \"nested\", exports = [\"//module/nested/member\"])", `kt_jvm_export(name = "publication", exports = ["//module/nested/member"])`} {
		t.Run(nested, func(t *testing.T) {
			c := config.New()
			pc := javaconfig.New(".")
			c.Exts[languageName] = javaconfig.Configs{"module": pc, "module/nested": pc, "module/nested/member": pc}
			l := NewLanguage().(*javaLang)
			jr := l.Resolver
			for pkg, content := range map[string]string{"module": `java_export(name = "module")`, "module/nested": nested} {
				f, err := rule.LoadData(pkg+"/BUILD.bazel", pkg, []byte(content))
				if err != nil {
					t.Fatal(err)
				}
				jr.Imports(c, f.Rules[0], f)
			}
			facts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{Directory: "module/nested/member", SourceSet: productionSourceSet, Files: []string{"module/nested/member/Member.java"}, PackageName: types.NewPackageName("example")})
			if err != nil {
				t.Fatal(err)
			}
			r := rule.NewRule("java_library", "member")
			r.SetAttr("srcs", []string{"Member.java"})
			r.SetPrivateAttr(providerFactsKey, generatedProviderFacts{kind: "java_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{facts}})
			jr.Imports(c, r, rule.EmptyFile("module/nested/member/BUILD.bazel", "module/nested/member"))
			edges, err := jr.subtreeExportEdges(subtreeRegistryForTest(t, jr))
			if err != nil {
				t.Fatal(err)
			}
			if len(edges) != 0 {
				t.Fatalf("parent claimed manually published members: %v", edges)
			}
		})
	}
}

func TestSubtreeExportOwnershipIncludesWholeSCCsAndRejectsConflicts(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		t.Run(map[bool]string{false: "extends beyond subtree", true: "crosses export boundary"}[conflict], func(t *testing.T) {
			c := config.New()
			new(resolve.Configurer).RegisterFlags(nil, "fix", c)
			pc := javaconfig.New(".")
			cfgs := javaconfig.Configs{}
			c.Exts[languageName] = cfgs
			l := NewLanguage().(*javaLang)
			jr := l.Resolver
			for _, pkg := range []string{"module", "other"} {
				cfgs[pkg] = pc
				if pkg == "other" && !conflict {
					continue
				}
				f, err := rule.LoadData(pkg+"/BUILD.bazel", pkg, []byte(`java_export(name = "`+pkg+`")`))
				if err != nil {
					t.Fatal(err)
				}
				jr.Imports(c, f.Rules[0], f)
			}
			for _, directory := range []string{"module/member", "other/member"} {
				cfgs[directory] = pc
				pkg, imported := "one", "two"
				if directory == "other/member" {
					pkg, imported = imported, pkg
				}
				facts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
					Directory: directory, SourceSet: productionSourceSet, Files: []string{directory + "/Type.java"},
					PackageName: types.NewPackageName(pkg), DeclaredClasses: []types.ClassName{types.NewClassName(types.NewPackageName(pkg), "Type")},
					ImportedClasses: []types.ClassName{types.NewClassName(types.NewPackageName(imported), "Type")},
				})
				if err != nil {
					t.Fatal(err)
				}
				l.sourceFacts[directory] = facts
				r := rule.NewRule("java_library", "member")
				r.SetAttr("srcs", []string{"Type.java"})
				jr.Imports(c, r, rule.EmptyFile(directory+"/BUILD.bazel", directory))
			}
			edges, err := jr.subtreeExportEdges(subtreeRegistryForTest(t, jr))
			if conflict {
				if err == nil || !strings.Contains(err.Error(), "crosses java_export ownership boundaries") {
					t.Fatalf("SCC conflict = %v, want explicit ownership error", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, pkg := range []string{"module/member", "other/member"} {
				found := false
				for _, edge := range edges {
					found = found || edge.From == label.New("", "module", "module") && edge.To == label.New("", pkg, "member")
				}
				if !found {
					t.Errorf("SCC member %s has no export owner", pkg)
				}
			}
			facts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
				Directory: "module/member", SourceSet: productionSourceSet,
				Files: []string{"module/member/Type.java"}, PackageName: types.NewPackageName("one"),
			})
			if err != nil {
				t.Fatal(err)
			}
			l.sourceFacts["module/member"] = facts
			member := label.New("", "module/member", "member")
			record := jr.providerRules[member]
			record.facts.sources = []compilation.SourceFacts{facts}
			jr.providerRules[member] = record
			edges, err = jr.subtreeExportEdges(subtreeRegistryForTest(t, jr))
			if err != nil {
				t.Fatal(err)
			}
			for _, edge := range edges {
				if edge.To.Pkg == "other/member" {
					t.Error("removed cycle retained ownership outside the subtree")
				}
			}
		})
	}
}

func TestPublishedFixtureInternalAccessPreservesExportBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, fixtureRoot string
		mainMode          string
		crossPackage      bool
		unknownCompiler   bool
		reverse, cycle    bool
		wantConflict      bool
	}{
		{name: "sibling fixtures", fixtureRoot: "module/src/testFixtures"},
		{name: "cross-package SCC main", fixtureRoot: "module/src/testFixtures", crossPackage: true, mainMode: "scc"},
		{name: "cross-package configured main", fixtureRoot: "module/src/testFixtures", crossPackage: true, mainMode: "configured"},
		{name: "cross-package default main", fixtureRoot: "module/src/testFixtures", crossPackage: true, wantConflict: true},
		{name: "cross-package foreign fixture", fixtureRoot: "other/src/testFixtures", crossPackage: true, mainMode: "scc", wantConflict: true},
		{name: "foreign fixtures", fixtureRoot: "other/src/testFixtures", wantConflict: true},
		{name: "custom source set", fixtureRoot: "module/src/sample", wantConflict: true},
		{name: "unknown compiler contract", fixtureRoot: "module/src/testFixtures", unknownCompiler: true, wantConflict: true},
		{name: "main cannot friend fixtures", fixtureRoot: "module/src/testFixtures", reverse: true, wantConflict: true},
		{name: "real cycle remains invalid", fixtureRoot: "module/src/testFixtures", cycle: true, wantConflict: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := config.New()
			new(resolve.Configurer).RegisterFlags(nil, "fix", c)
			base := javaconfig.New(".")
			configs := javaconfig.Configs{}
			c.Exts[languageName] = configs
			l := NewLanguage().(*javaLang)
			jr := l.Resolver
			for _, directory := range []string{"module", tc.fixtureRoot} {
				configs[directory] = base.NewChild()
				f, err := rule.LoadData(directory+"/BUILD.bazel", directory, []byte(`
load("@rules_jvm_external//:defs.bzl", "java_export")
java_export(name = "`+filepath.Base(directory)+`", maven_coordinates = "example:module:1")
`))
				if err != nil {
					t.Fatal(err)
				}
				jr.Imports(c, f.Rules[0], f)
			}
			pkg := types.NewPackageName("example")
			mainClass := types.NewClassName(pkg, "Main")
			nestedClass, err := types.ParseClassName("example.Main.Nested")
			if err != nil {
				t.Fatal(err)
			}
			fixturePackage := pkg
			if tc.crossPackage {
				fixturePackage = types.NewPackageName("fixture")
			}
			fixtureClass := types.NewClassName(fixturePackage, "Fixture")
			for _, source := range []struct {
				root     string
				declared types.ClassName
				imports  []types.ClassName
			}{
				{"module/src/main", mainClass, nil},
				{tc.fixtureRoot, fixtureClass, []types.ClassName{*nestedClass}},
			} {
				if source.root == "module/src/main" && (tc.reverse || tc.cycle) {
					source.imports = []types.ClassName{fixtureClass}
				}
				if source.root == tc.fixtureRoot && tc.reverse {
					source.imports = nil
				}
				directory := source.root + "/kotlin/" + source.declared.PackageName().Name
				cfg := base.NewChild()
				cfg.SetSourcesetRoot(source.root)
				if source.root == "module/src/main" {
					switch tc.mainMode {
					case "scc":
						if err := cfg.SetModuleGranularity("scc"); err != nil {
							t.Fatal(err)
						}
					case "configured":
						if err := cfg.SetKotlinModuleName("configured-main"); err != nil {
							t.Fatal(err)
						}
					}
				}
				configs[directory] = cfg
				facts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
					Directory: directory, SourceSet: productionSourceSet, Files: []string{directory + "/Type.kt"},
					PackageName: source.declared.PackageName(), DeclaredClasses: []types.ClassName{source.declared},
					InternalClasses: []types.ClassName{source.declared}, ImportedClasses: source.imports,
				})
				if err != nil {
					t.Fatal(err)
				}
				l.sourceFacts[directory] = facts
				compilerLoad := "@rules_kotlin//kotlin:jvm.bzl"
				if tc.unknownCompiler && source.root == tc.fixtureRoot {
					compilerLoad = "//custom:kotlin.bzl"
				}
				f, err := rule.LoadData(directory+"/BUILD.bazel", directory, []byte(`
load("`+compilerLoad+`", "kt_jvm_library")
kt_jvm_library(name = "example", srcs = ["Type.kt"])
`))
				if err != nil {
					t.Fatal(err)
				}
				jr.Imports(c, f.Rules[0], f)
			}
			edges, err := jr.subtreeExportEdges(subtreeRegistryForTest(t, jr))
			if tc.wantConflict {
				if err == nil || !strings.Contains(err.Error(), "crosses java_export ownership boundaries") {
					t.Fatalf("ownership error = %v, want publication conflict", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(edges) != 4 {
				t.Fatalf("ownership edges = %v, want containment and re-export for two separate members", edges)
			}
			for _, edge := range edges {
				want := label.New("", "module", "module")
				if strings.Contains(edge.To.Pkg, "/testFixtures/") {
					want = label.New("", tc.fixtureRoot, "testFixtures")
				}
				if edge.From != want {
					t.Errorf("owner of %s = %s, want %s", edge.To, edge.From, want)
				}
			}
		})
	}
}

func subtreeRegistryForTest(t *testing.T, jr *Resolver) provider.Registry {
	t.Helper()
	var providers []provider.Provider
	for lbl, record := range jr.providerRules {
		input := provider.ProviderInput{Label: lbl, Kind: record.facts.kind, SourceSet: record.facts.sourceSet, Provenance: provider.Source}
		for _, facts := range record.facts.sources {
			input.Packages = append(input.Packages, facts.PackageName())
			input.TopLevelClasses = append(input.TopLevelClasses, facts.DeclaredClasses()...)
		}
		p, err := provider.NewProvider(input)
		if err != nil {
			t.Fatal(err)
		}
		providers = append(providers, p)
	}
	registry, err := provider.NewRegistry(providers)
	if err != nil {
		t.Fatal(err)
	}
	return registry
}

func TestInferredPublicationContentPrefersMavenOwnersToWorkspaceFallbacks(t *testing.T) {
	for _, tc := range []struct {
		name, index, declared, imported string
		workspaceOwner                  bool
	}{
		{"classes", `{"split_package_classes":{"example:external":{"shared":["MavenOnly"]}}}`, "B", "MavenOnly", false},
		{"packages", `{"packages":{"example:external":["shared"]}}`, "B", "MavenOnly", false},
		{"none", `{}`, "B", "MavenOnly", true},
		{"exact nested Maven owner", `{"split_package_classes":{"example:external":{"shared":["Outer.Nested"]}}}`, "Outer", "Outer.Nested", false},
		{"enclosing workspace owner", `{}`, "Outer", "Outer.Nested", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := config.New()
			new(resolve.Configurer).RegisterFlags(nil, "fix", c)
			pc := javaconfig.New(".")
			c.Exts[languageName] = javaconfig.Configs{"member": pc, "unrelated": pc, "publication": pc}
			l := NewLanguage().(*javaLang)
			lock := filepath.Join(t.TempDir(), "maven_install.json")
			if err := os.WriteFile(lock, []byte(`{"version":"2","artifacts":{"example:external":{"version":"1","shasums":{}}}}`), 0600); err != nil {
				t.Fatal(err)
			}
			index := filepath.Join(filepath.Dir(lock), "maven_index.json")
			if err := os.WriteFile(index, []byte(tc.index), 0600); err != nil {
				t.Fatal(err)
			}
			var err error
			l.mavenResolver, err = maven.NewResolver(maven.WithInstallFile(lock), maven.WithIndexFile(index))
			if err != nil {
				t.Fatal(err)
			}
			jr := l.Resolver
			for _, pkg := range []string{"member", "unrelated"} {
				class := types.NewClassName(types.NewPackageName("shared"), tc.declared)
				if pkg == "member" {
					class = types.NewClassName(types.NewPackageName("member"), "A")
				}
				input := compilation.SourceFactsInput{Directory: pkg, SourceSet: productionSourceSet,
					Files: []string{pkg + "/Type.java"}, PackageName: class.PackageName(), DeclaredClasses: []types.ClassName{class}}
				if pkg == "member" {
					imported, err := types.ParseClassName("shared." + tc.imported)
					if err != nil {
						t.Fatal(err)
					}
					input.ImportedClasses = []types.ClassName{*imported}
				}
				facts, err := compilation.NewSourceFacts(input)
				if err != nil {
					t.Fatal(err)
				}
				r := rule.NewRule("java_library", pkg)
				r.SetAttr("srcs", []string{"Type.java"})
				r.SetPrivateAttr(providerFactsKey, generatedProviderFacts{kind: "java_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{facts}})
				jr.Imports(c, r, rule.EmptyFile(pkg+"/BUILD.bazel", pkg))
			}
			f, err := rule.LoadData("publication/BUILD.bazel", "publication", []byte(`# keep
java_export(name = "publication", exports = ["//member"], maven_coordinates = "example:published:1")`))
			if err != nil {
				t.Fatal(err)
			}
			jr.Imports(c, f.Rules[0], f)
			jr.ensureProviders(c)
			want := map[string]struct{}{}
			if tc.workspaceOwner {
				// Retain workspace fallback when no stronger owner is known.
				want["@maven//:example_published"] = struct{}{}
			}
			if got := jr.configWithoutPublishedArtifact(pc, label.New("", "unrelated", "unrelated")).ExcludedArtifacts(); !reflect.DeepEqual(got, want) {
				t.Errorf("unrelated provider exclusions = %v, want %v", got, want)
			}
		})
	}
}

func TestSubtreeOwnershipUsesEffectiveDependencyOwners(t *testing.T) {
	for _, tc := range []struct{ name, directive, index string }{
		{"class override", "# gazelle:resolve java two.Type @external//:type", "{}"},
		{"package override", "# gazelle:resolve java two @external//:package", "{}"},
		{"split Maven packages", "", `{"split_package_classes":{"example:external":{"one":["External"],"two":["External"]}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := config.New()
			configurer := new(resolve.Configurer)
			configurer.RegisterFlags(nil, "fix", c)
			f, err := rule.LoadData("BUILD.bazel", "", []byte(tc.directive))
			if err != nil {
				t.Fatal(err)
			}
			configurer.Configure(c, "", f)
			pc := javaconfig.New(".")
			cfgs := javaconfig.Configs{}
			c.Exts[languageName] = cfgs
			l := NewLanguage().(*javaLang)
			lock := filepath.Join(t.TempDir(), "maven_install.json")
			if err := os.WriteFile(lock, []byte(`{"version":"2","artifacts":{"example:external":{"version":"1","shasums":{}}}}`), 0600); err != nil {
				t.Fatal(err)
			}
			index := filepath.Join(filepath.Dir(lock), "maven_index.json")
			if err := os.WriteFile(index, []byte(tc.index), 0600); err != nil {
				t.Fatal(err)
			}
			l.mavenResolver, err = maven.NewResolver(maven.WithInstallFile(lock), maven.WithIndexFile(index))
			if err != nil {
				t.Fatal(err)
			}
			jr := l.Resolver
			for _, pkg := range []string{"one", "two"} {
				cfgs[pkg] = pc
				f, err := rule.LoadData(pkg+"/BUILD.bazel", pkg, []byte(`java_export(name = "`+pkg+`")`))
				if err != nil {
					t.Fatal(err)
				}
				jr.Imports(c, f.Rules[0], f)
				directory, imported := pkg+"/member", "two"
				if pkg == "two" {
					imported = "one"
				}
				class := "Type"
				if tc.name == "split Maven packages" {
					class = "External"
				}
				cfgs[directory] = pc
				facts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
					Directory: directory, SourceSet: productionSourceSet, Files: []string{directory + "/Type.java"},
					PackageName: types.NewPackageName(pkg), DeclaredClasses: []types.ClassName{types.NewClassName(types.NewPackageName(pkg), "Type")},
					ImportedClasses: []types.ClassName{types.NewClassName(types.NewPackageName(imported), class)},
				})
				if err != nil {
					t.Fatal(err)
				}
				l.sourceFacts[directory] = facts
				r := rule.NewRule("java_library", "member")
				r.SetAttr("srcs", []string{"Type.java"})
				jr.Imports(c, r, rule.EmptyFile(directory+"/BUILD.bazel", directory))
			}
			if _, err := jr.subtreeExportEdges(subtreeRegistryForTest(t, jr)); err != nil {
				t.Fatalf("valid dependencies rejected: %v", err)
			}
		})
	}
}

func TestInferredPublicationContentExcludesItsOwnArtifactBeforeResolution(t *testing.T) {
	for _, seeded := range []bool{false, true} {
		for _, tc := range []struct {
			directive string
			tag       string
		}{
			{},
			{directive: "# gazelle:resolve java transitive.Type @external//:type"},
			{directive: "# gazelle:resolve java transitive @external//:package"},
			{tag: "no-maven"},
			{tag: "maven:compile-only"},
			{tag: "maven_coordinates=example:separate:1"},
		} {
			c := config.New()
			new(resolve.Configurer).RegisterFlags(nil, "fix", c)
			pc := javaconfig.New(".")
			c.Exts[languageName] = javaconfig.Configs{"member": pc, "transitive": pc, "publication": pc}
			l := NewLanguage().(*javaLang)
			jr := l.Resolver
			for _, pkg := range []string{"member", "transitive"} {
				class := types.NewClassName(types.NewPackageName(pkg), "Type")
				input := compilation.SourceFactsInput{Directory: pkg, SourceSet: productionSourceSet,
					Files: []string{pkg + "/Type.java"}, PackageName: class.PackageName(), DeclaredClasses: []types.ClassName{class}}
				if pkg == "member" {
					input.ImportedClasses = []types.ClassName{types.NewClassName(types.NewPackageName("transitive"), "Type")}
				}
				facts, err := compilation.NewSourceFacts(input)
				if err != nil {
					t.Fatal(err)
				}
				f, err := rule.LoadData(pkg+"/BUILD.bazel", pkg, []byte(tc.directive+"\njava_library(name = \""+pkg+"\", srcs = [\"Type.java\"])"))
				if err != nil {
					t.Fatal(err)
				}
				new(resolve.Configurer).Configure(c, pkg, f)
				r := f.Rules[0]
				if seeded && pkg == "member" && tc.directive == "" {
					r.SetAttr("deps", []string{"//transitive"})
				}
				if pkg == "transitive" && tc.tag != "" {
					r.SetAttr("tags", []string{tc.tag})
				}
				r.SetPrivateAttr(providerFactsKey, generatedProviderFacts{kind: "java_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{facts}})
				jr.Imports(c, r, f)
			}
			f, err := rule.LoadData("publication/BUILD.bazel", "publication", []byte(`# keep
java_export(name = "publication", exports = ["//member"], maven_coordinates = "example:published:1")`))
			if err != nil {
				t.Fatal(err)
			}
			jr.Imports(c, f.Rules[0], f)
			jr.ensureProviders(c)
			transitive := label.New("", "transitive", "transitive")
			want := map[string]struct{}{}
			if tc.directive == "" && tc.tag == "" {
				want["@maven//:example_published"] = struct{}{}
			}
			if got := jr.configWithoutPublishedArtifact(pc, transitive).ExcludedArtifacts(); !reflect.DeepEqual(got, want) {
				t.Errorf("seeded=%t case=%+v: exclusions = %v, want %v", seeded, tc, got, want)
			}
			if got := jr.publicationsForProvider(transitive, false); len(got) != 0 {
				t.Errorf("inferred dependency acquired export reachability: %v", got)
			}
			if boundary, owned := jr.components.BoundaryForMember(transitive); owned {
				t.Errorf("inferred dependency acquired containment owner %s", boundary)
			}
		}
	}
}

func TestProviderSnapshotSeparatesWrappersAndCompilerSeeds(t *testing.T) {
	c := config.New()
	pc := javaconfig.New(".")
	c.Exts[languageName] = javaconfig.Configs{"": pc}
	f, err := rule.LoadData("BUILD.bazel", "", []byte(`
load("@rules_jvm_external//:kt_defs.bzl", "kt_jvm_export")
load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
kt_jvm_export(name = "published", srcs = ["Published.kt"], maven_coordinates = "example:artifact:1")
kt_jvm_library(name = "explicit", srcs = ["Explicit.kt"], module_name = "kept-seed")
kt_jvm_library(name = "default", srcs = ["Default.kt"])
kt_jvm_export(name = "plural", maven_coordinates = "example:plural:1", exports = [":explicit", ":default"])
kt_jvm_export(name = "empty", maven_coordinates = "example:empty:1")
`))
	if err != nil {
		t.Fatal(err)
	}
	l := NewLanguage().(*javaLang)
	jr := l.Resolver
	for _, r := range f.Rules {
		jr.Imports(c, r, f)
	}
	jr.ensureProviders(c)
	for name, want := range map[string]struct {
		direct bool
		seed   provider.ModuleNameSeed
	}{
		"published":     {false, provider.ModuleNameSeed{Name: "artifact", Provenance: "maven-artifact"}},
		"published-lib": {true, provider.ModuleNameSeed{Name: "artifact", Provenance: "maven-artifact"}},
		"explicit":      {true, provider.ModuleNameSeed{Name: "kept-seed", Provenance: "explicit"}},
		"default":       {true, provider.ModuleNameSeed{Name: "default", Provenance: "label-default"}},
		"plural":        {},
		"empty":         {},
	} {
		p, found := jr.components.Provider(label.New("", "", name))
		if !found {
			t.Errorf("missing provider %s", name)
			continue
		}
		if p.DirectKotlinCompilation() != want.direct || p.ModuleNameSeed() != want.seed {
			t.Errorf("%s: direct=%t seed=%#v, want %#v", name, p.DirectKotlinCompilation(), p.ModuleNameSeed(), want)
		}
	}
	if members := jr.components.Members(label.New("", "", "plural")); len(members) != 2 {
		t.Errorf("plural wrapper members = %v, want two compilers", members)
	}
	if _, found := jr.components.Provider(label.New("", "", "empty-lib")); found {
		t.Error("invented compiler for empty wrapper")
	}
	// A snapshot must not retain mutable BUILD attributes.
	f.Rules[1].SetAttr("module_name", "changed")
	jr.ensureProviders(c)
	p, _ := jr.components.Provider(label.New("", "", "explicit"))
	if p.ModuleNameSeed().Name != "kept-seed" {
		t.Error("snapshot changed with BUILD rule")
	}
}

func TestMappedSemanticKindDoesNotEstablishACompilerContract(t *testing.T) {
	c := config.New()
	pc := javaconfig.New(".")
	c.Exts[languageName] = javaconfig.Configs{"module": pc}
	c.KindMap = map[string]config.MappedKind{
		"kt_jvm_export": {FromKind: "kt_jvm_export", KindName: "custom_export"},
	}
	f, err := rule.LoadData("module/BUILD.bazel", "module", []byte(`
load("//:producer.bzl", "custom_export")
custom_export(name = "wrapper", srcs = ["Source.kt"], module_name = "producer-seed")
`))
	if err != nil {
		t.Fatal(err)
	}
	r := f.Rules[0]
	r.SetPrivateAttr(providerFactsKey, generatedProviderFacts{kind: "kt_jvm_export", sourceSet: productionSourceSet})
	l := NewLanguage().(*javaLang)
	jr := l.Resolver
	jr.Imports(c, r, f)
	jr.ensureProviders(c)
	p, found := jr.components.Provider(label.New("", "module", "wrapper"))
	if !found || p.Kind() != "kt_jvm_export" || p.DirectKotlinCompilation() || p.ModuleNameSeed().Name != "producer-seed" {
		t.Fatalf("mapped provider lost semantic facts: %#v", p)
	}
	if members := jr.components.Members(p.Label()); len(members) != 0 {
		t.Fatalf("invented compiler members: %v", members)
	}
}

func TestProviderSnapshotUsesFinalSourcesWithoutChangingDeclarationOwnership(t *testing.T) {
	c := config.New()
	pc := javaconfig.New(".")
	c.Exts[languageName] = javaconfig.Configs{"module": pc}
	outer := types.NewClassName(types.NewPackageName("example"), "Kept")
	nested, _ := types.ParseClassName("example.Kept.Nested")
	api := types.NewClassName(types.NewPackageName("external"), "Api")
	facts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
		Directory: "module", SourceSet: productionSourceSet, Files: []string{"module/Kept.kt"},
		PackageName: outer.PackageName(), DeclaredClasses: []types.ClassName{outer, *nested}, ExportedClasses: []types.ClassName{api},
	})
	if err != nil {
		t.Fatal(err)
	}
	l := NewLanguage().(*javaLang)
	l.sourceFacts["module"] = facts
	jr := l.Resolver
	f := rule.EmptyFile("module/BUILD.bazel", "module")
	r := rule.NewRule("java_library", "kept")
	r.SetAttr("srcs", []string{"Kept.kt"})
	r.SetPrivateAttr(classesKey, []types.ClassName{types.NewClassName(outer.PackageName(), "Stale")})
	jr.Imports(c, r, f)
	jr.ensureProviders(c)
	registry := jr.components.Registry()
	p, _ := registry.Provider(label.New("", "module", "kept"))
	if len(p.TopLevelClasses()) != 1 || len(p.NestedClasses()) != 1 || len(p.PublicAPIClasses()) != 1 {
		t.Fatalf("incomplete source facts: %#v", p)
	}
	if got := registry.ProvidersForClass(api); len(got) != 0 {
		t.Fatalf("API reference acquired declaration ownership: %v", got)
	}
	if got := registry.ProvidersForClass(types.NewClassName(outer.PackageName(), "Stale")); len(got) != 0 {
		t.Fatalf("stale declaration retained: %v", got)
	}
}

func TestTestSuiteHelperSnapshotRetainsExplicitCompilerAndSourceOwnership(t *testing.T) {
	for _, tc := range []struct {
		name            string
		explicit, suite bool
	}{
		{"explicit helper and suite", true, true},
		{"explicit helper only", true, false},
		{"synthetic helper only", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := config.New()
			pc := javaconfig.New(".")
			c.Exts[languageName] = javaconfig.Configs{"module": pc}
			c.KindMap = map[string]config.MappedKind{
				"java_test_suite": {FromKind: "java_test_suite", KindName: "custom_test_suite"},
			}
			l := NewLanguage().(*javaLang)
			jr := l.Resolver
			class := types.NewClassName(types.NewPackageName("example"), "Helper")
			nested, err := types.ParseClassName("example.Helper.Nested")
			if err != nil {
				t.Fatal(err)
			}
			helper := label.New("", "module", "module-test-lib")
			suite := label.New("", "module", "module")
			f, err := rule.LoadData("module/BUILD.bazel", "module", []byte(`
load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
load("@example//jvm:custom_test_suite.bzl", "custom_test_suite")
kt_jvm_library(name = "module-test-lib", testonly = True, srcs = ["Helper.kt"], module_name = "helper-module")
custom_test_suite(
    name = "module",
    srcs = ["InjectorTest.kt"], # keep
    associates = [":module-test-lib"], # keep
)
`))
			if err != nil {
				t.Fatal(err)
			}
			f.Rules[1].SetPrivateAttr(testSuiteHelperClassesKey, []types.ClassName{class})
			if tc.explicit {
				facts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
					Directory: "module", SourceSet: supportSourceSet, Files: []string{"module/Helper.kt"},
					PackageName: class.PackageName(), DeclaredClasses: []types.ClassName{class, *nested},
				})
				if err != nil {
					t.Fatal(err)
				}
				l.sourceFacts["module"] = facts
				jr.Imports(c, f.Rules[0], f)
			}
			if tc.suite {
				jr.Imports(c, f.Rules[1], f)
			}
			jr.ensureProviders(c)
			registry := jr.components.Registry()
			p, found := registry.Provider(helper)
			if !found || p.SourceSet() != supportSourceSet || p.DirectKotlinCompilation() != tc.explicit {
				t.Fatalf("helper lost source-set/compiler facts: %#v", p)
			}
			if tc.explicit && (p.Kind() != "kt_jvm_library" || p.ModuleNameSeed().Name != "helper-module") {
				t.Fatalf("helper lost explicit compiler kind/seed: %#v", p)
			}
			if owners := registry.ProvidersForClass(class); len(owners) != 1 || owners[0].Label() != helper {
				t.Fatalf("helper class owners = %v, want %s once", owners, helper)
			}
			if owners := registry.ProvidersForClass(*nested); (len(owners) == 1 && owners[0].Label() == helper) != tc.explicit {
				t.Fatalf("nested class owners = %v, explicit helper = %t", owners, tc.explicit)
			}
			if boundary, found := jr.components.BoundaryForMember(helper); found != tc.suite || (found && boundary != suite) {
				t.Fatalf("helper containment = %s, %t, want suite present = %t", boundary, found, tc.suite)
			}
			if friend, found := l.kotlinAssociateLabel(helper); found != tc.explicit || (found && friend != helper) {
				t.Fatalf("helper friend = %s, %t, want explicit compiler = %t", friend, found, tc.explicit)
			}
			if tc.suite {
				if associates, kept := keptKotlinAssociates(f.Rules[1]); !kept || !reflect.DeepEqual(associates, []string{":module-test-lib"}) {
					t.Fatalf("kept associates changed: %v, %t", associates, kept)
				}
			}
		})
	}
}

func TestTestSuiteHelperRegistryPreservesConflictingProviderFacts(t *testing.T) {
	class := types.NewClassName(types.NewPackageName("example"), "Helper")
	helper := provider.ProviderInput{
		Label: label.New("", "module", "module-test-lib"), Kind: "java_library",
		SourceSet: supportSourceSet, Provenance: provider.Source, TopLevelClasses: []types.ClassName{class},
	}
	for _, tc := range []struct {
		name       string
		change     func(*provider.ProviderInput)
		duplicates bool
		wantError  bool
		wantOwners int
	}{
		{"matching explicit helper", func(p *provider.ProviderInput) { p.Kind = "kt_jvm_library" }, false, false, 1},
		{"different declarations", func(p *provider.ProviderInput) {
			p.TopLevelClasses = []types.ClassName{types.NewClassName(class.PackageName(), "Unrelated")}
		}, false, true, 0},
		{"incomplete declarations", func(p *provider.ProviderInput) { p.TopLevelClasses = nil }, false, true, 0},
		{"production library", func(p *provider.ProviderInput) { p.SourceSet = productionSourceSet }, false, true, 0},
		{"export wrapper", func(p *provider.ProviderInput) { p.Kind = "kt_jvm_export" }, false, true, 0},
		{"duplicate actual providers", func(p *provider.ProviderInput) {}, true, true, 0},
		{"competing class owner", func(p *provider.ProviderInput) { p.Label.Name = "other" }, false, false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := helper
			tc.change(&input)
			existing, err := provider.NewProvider(input)
			if err != nil {
				t.Fatal(err)
			}
			synthetic, err := provider.NewProvider(helper)
			if err != nil {
				t.Fatal(err)
			}
			providers := []provider.Provider{existing}
			if tc.duplicates {
				providers = append(providers, existing)
			}
			registry, err := registryWithTestSuiteHelpers(providers, []provider.Provider{synthetic})
			if tc.wantError {
				if err == nil || !strings.Contains(err.Error(), "duplicate label //module:module-test-lib") {
					t.Fatalf("registry error = %v, want duplicate helper label", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if owners := registry.ProvidersForClass(class); len(owners) != tc.wantOwners {
				t.Fatalf("class owners = %v, want %d", owners, tc.wantOwners)
			}
		})
	}
}

func TestEffectiveKotlinModuleNamePrecedence(t *testing.T) {
	c := config.New()
	base := javaconfig.New(".")
	configured := base.NewChild()
	configured.SetKotlinModuleName("configured-mod")
	c.Exts[languageName] = javaconfig.Configs{
		"explicit":   base.NewChild(),
		"inherited":  base.NewChild(),
		"configured": configured,
		"published":  base.NewChild(),
		"plain":      base.NewChild(),
	}
	l := NewLanguage().(*javaLang)
	jr := l.Resolver

	loadAndImport := func(pkg, body string, internal bool) {
		t.Helper()
		f, err := rule.LoadData(pkg+"/BUILD.bazel", pkg, []byte(body))
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range f.Rules {
			if internal && r.Kind() == "kt_jvm_library" {
				facts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
					Directory: pkg, SourceSet: productionSourceSet,
					Files: []string{pkg + "/A.kt"}, PackageName: types.NewPackageName(pkg),
					HasInternalDeclarations: true,
				})
				if err != nil {
					t.Fatal(err)
				}
				r.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
					kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{facts},
				})
			}
			jr.Imports(c, r, f)
		}
	}

	loadAndImport("explicit", `
load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
kt_jvm_library(name = "lib", srcs = ["A.kt"], module_name = "explicit-name")
`, false)
	loadAndImport("inherited", `
load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
kt_jvm_library(name = "via_associates", srcs = ["A.kt"], associates = ["//explicit:lib"])
kt_jvm_library(name = "via_kotlin_associates", srcs = ["B.kt"], kotlin_associates = ["//explicit:lib"])
`, false)
	loadAndImport("configured", `
load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
kt_jvm_library(name = "lib", srcs = ["A.kt"])
`, false)
	loadAndImport("published", `
load("@rules_jvm_external//:defs.bzl", "java_export")
load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library", "kt_jvm_test")
# keep
java_export(name = "published", maven_coordinates = "com.example:client-core:1.0", exports = [":lib"])
kt_jvm_library(name = "lib", srcs = ["A.kt"])
kt_jvm_test(name = "lib_test", srcs = ["ATest.kt"], associates = [":lib"])
`, true)
	loadAndImport("plain", `
load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
kt_jvm_library(name = "lib", srcs = ["A.kt"])
`, false)

	jr.ensureProviders(c)

	for lbl, want := range map[label.Label]string{
		label.New("", "explicit", "lib"):                    "explicit-name",
		label.New("", "inherited", "via_associates"):        "explicit-name",
		label.New("", "inherited", "via_kotlin_associates"): "explicit-name",
		label.New("", "configured", "lib"):                  "configured-mod",
		label.New("", "published", "lib"):                   "client-core",
		label.New("", "published", "lib_test"):              "client-core",
		label.New("", "plain", "lib"):                       "plain-lib",
	} {
		got, err := jr.effectiveKotlinModuleName(lbl)
		if err != nil {
			t.Errorf("effectiveKotlinModuleName(%s) unexpected error: %v", lbl, err)
			continue
		}
		if got != want {
			t.Errorf("effectiveKotlinModuleName(%s) = %q, want %q", lbl, got, want)
		}
	}
}

func TestEffectiveKotlinModuleNameDetectsAssociateConflict(t *testing.T) {
	for _, attr := range []string{"associates", "kotlin_associates"} {
		t.Run(attr, func(t *testing.T) {
			c := config.New()
			pc := javaconfig.New(".")
			c.Exts[languageName] = javaconfig.Configs{"mod": pc}
			l := NewLanguage().(*javaLang)
			jr := l.Resolver
			f, err := rule.LoadData("mod/BUILD.bazel", "mod", []byte(`
load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
kt_jvm_library(name = "first", srcs = ["A.kt"], module_name = "alpha")
kt_jvm_library(name = "second", srcs = ["B.kt"], module_name = "beta")
kt_jvm_library(name = "consumer", srcs = ["C.kt"], `+attr+` = [":first", ":second"])
`))
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range f.Rules {
				jr.Imports(c, r, f)
			}
			jr.ensureProviders(c)
			_, err = jr.effectiveKotlinModuleName(label.New("", "mod", "consumer"))
			if err == nil || !strings.Contains(err.Error(), "conflicting module names") {
				t.Fatalf("effectiveKotlinModuleName(consumer) error = %v, want conflict error", err)
			}
		})
	}
}

func TestShouldEmitModuleNameMinimalPolicy(t *testing.T) {
	for _, tc := range []struct {
		name        string
		hasInternal bool
		hasFriend   bool
		explicit    bool
		wantEmit    bool
		wantName    string
	}{
		{"exported with internal and friend emits artifactId", true, true, false, true, "client-core"},
		{"exported without internal omits module_name", false, true, false, false, ""},
		{"exported without friend omits module_name", true, false, false, false, ""},
		{"exported with explicit module_name does not emit generated", true, true, true, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := config.New()
			pc := javaconfig.New(".")
			c.Exts[languageName] = javaconfig.Configs{"pkg": pc}
			l := NewLanguage().(*javaLang)
			jr := l.Resolver

			body := `
load("@rules_jvm_external//:defs.bzl", "java_export")
load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library", "kt_jvm_test")
# keep
java_export(name = "pkg", maven_coordinates = "com.example:client-core:1.0", exports = [":lib"])
`
			if tc.explicit {
				body += `kt_jvm_library(name = "lib", srcs = ["A.kt"], module_name = "custom-name")` + "\n"
			} else {
				body += `kt_jvm_library(name = "lib", srcs = ["A.kt"])` + "\n"
			}
			if tc.hasFriend {
				body += `kt_jvm_test(name = "lib_test", srcs = ["ATest.kt"], associates = [":lib"])` + "\n"
			}
			f, err := rule.LoadData("pkg/BUILD.bazel", "pkg", []byte(body))
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range f.Rules {
				if r.Name() == "lib" {
					facts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
						Directory: "pkg", SourceSet: productionSourceSet,
						Files: []string{"pkg/A.kt"}, PackageName: types.NewPackageName("pkg"),
						HasInternalDeclarations: tc.hasInternal,
					})
					if err != nil {
						t.Fatal(err)
					}
					r.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
						kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{facts},
					})
				}
				jr.Imports(c, r, f)
			}
			jr.ensureProviders(c)
			gotName, gotEmit := jr.shouldEmitModuleName(label.New("", "pkg", "lib"))
			if gotEmit != tc.wantEmit || gotName != tc.wantName {
				t.Errorf("shouldEmitModuleName(lib) = (%q, %t), want (%q, %t)", gotName, gotEmit, tc.wantName, tc.wantEmit)
			}
		})
	}
}

func TestSCCLeafOwnedByJavaExportSeedsArtifactID(t *testing.T) {
	c := config.New()
	pc := javaconfig.New(".")
	if err := pc.SetModuleGranularity("scc"); err != nil {
		t.Fatal(err)
	}
	c.Exts[languageName] = javaconfig.Configs{
		"service/client-core":                 pc.NewChild(),
		"service/client-core/src/main/kotlin": pc.NewChild(),
	}
	l := NewLanguage().(*javaLang)
	jr := l.Resolver

	exportFile, err := rule.LoadData("service/client-core/BUILD.bazel", "service/client-core", []byte(`
load("@rules_jvm_external//:defs.bzl", "java_export")
java_export(name = "client-core", maven_coordinates = "com.example:client-core:1.0")
`))
	if err != nil {
		t.Fatal(err)
	}
	jr.Imports(c, exportFile.Rules[0], exportFile)

	facts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
		Directory: "service/client-core/src/main/kotlin", SourceSet: productionSourceSet,
		Files: []string{"service/client-core/src/main/kotlin/Leaf.kt"}, PackageName: types.NewPackageName("com.example"),
	})
	if err != nil {
		t.Fatal(err)
	}
	l.sourceFacts["service/client-core/src/main/kotlin"] = facts
	leaf := rule.NewRule("kt_jvm_library", "leaf")
	leaf.SetAttr("srcs", []string{"Leaf.kt"})
	leaf.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
		kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{facts},
	})
	leafFile := rule.EmptyFile("service/client-core/src/main/kotlin/BUILD.bazel", "service/client-core/src/main/kotlin")
	jr.Imports(c, leaf, leafFile)

	jr.ensureProviders(c)

	leafLbl := label.New("", "service/client-core/src/main/kotlin", "leaf")
	gotName, gotEmit := jr.shouldEmitModuleName(leafLbl)
	if !gotEmit || gotName != "client-core" {
		t.Fatalf("shouldEmitModuleName(leaf) = (%q, %t), want (\"client-core\", true)", gotName, gotEmit)
	}
	eff, err := jr.effectiveKotlinModuleName(leafLbl)
	if err != nil || eff != "client-core" {
		t.Fatalf("effectiveKotlinModuleName(leaf) = (%q, %v), want (\"client-core\", nil)", eff, err)
	}
}

func TestNativeCompilerContractFollowsEffectivePostFixLoadsContract(t *testing.T) {
	tests := []struct {
		name         string
		buildFile    string
		ruleKind     string
		factsKind    string
		kind         string
		generated    bool
		kindMap      map[string]config.MappedKind
		siblingKinds map[string]string
		extraLoads   []rule.LoadInfo
		want         bool
	}{
		{
			name: "transitioned kt_jvm_export to rules_jvm_external java_export via map_kind",
			buildFile: `load("@rules_jvm_external//:kt_defs.bzl", "kt_jvm_export")
java_export(name = "client")
`,
			ruleKind:  "java_export",
			kind:      "java_export",
			generated: true,
			kindMap: map[string]config.MappedKind{
				"java_export": {FromKind: "java_export", KindName: "java_export", KindLoad: "@rules_jvm_external//:defs.bzl"},
			},
			want: true,
		},
		{
			name: "transitioned kt_jvm_export to stock java_export without map_kind",
			buildFile: `load("@rules_jvm_external//:kt_defs.bzl", "kt_jvm_export")
java_export(name = "client")
`,
			ruleKind:  "java_export",
			kind:      "java_export",
			generated: true,
			want:      true,
		},
		{
			name: "transitioned kt_jvm_export to custom same-name java_export macro",
			buildFile: `load("@rules_jvm_external//:kt_defs.bzl", "kt_jvm_export")
java_export(name = "client")
`,
			ruleKind:  "java_export",
			kind:      "java_export",
			generated: true,
			kindMap: map[string]config.MappedKind{
				"java_export": {FromKind: "java_export", KindName: "java_export", KindLoad: "//custom:export.bzl"},
			},
			want: false,
		},
		{
			name: "existing managed java_export load retargeted to custom macro via map_kind",
			buildFile: `load("@contrib_rules_jvm//java:defs.bzl", "java_export")
java_export(name = "client")
`,
			ruleKind:  "java_export",
			kind:      "java_export",
			generated: true,
			kindMap: map[string]config.MappedKind{
				"java_export": {FromKind: "java_export", KindName: "java_export", KindLoad: "//custom:export.bzl"},
			},
			want: false,
		},
		{
			name: "existing unmanaged custom load preserved by FixLoads even with native map_kind",
			buildFile: `load("//custom:export.bzl", "java_export")
java_export(name = "client")
`,
			ruleKind:  "java_export",
			kind:      "java_export",
			generated: true,
			kindMap: map[string]config.MappedKind{
				"java_export": {FromKind: "java_export", KindName: "java_export", KindLoad: "@rules_jvm_external//:defs.bzl"},
			},
			want: false,
		},
		{
			name: "unused map_kind for same bzl file does not make custom load managed",
			buildFile: `load("//custom:defs.bzl", "java_export")
java_export(name = "client")
`,
			ruleKind:  "java_export",
			kind:      "java_export",
			generated: true,
			kindMap: map[string]config.MappedKind{
				"java_library": {FromKind: "java_library", KindName: "custom_java_library", KindLoad: "//custom:defs.bzl"},
				"java_export":  {FromKind: "java_export", KindName: "java_export", KindLoad: "@rules_jvm_external//:defs.bzl"},
			},
			want: false,
		},
		{
			name: "handwritten sibling rule of mapped target kind does not make custom load managed",
			buildFile: `load("//custom:defs.bzl", "custom_java_library", "java_export")
java_export(name = "client")
custom_java_library(name = "helper")
`,
			ruleKind:  "java_export",
			kind:      "java_export",
			generated: true,
			kindMap: map[string]config.MappedKind{
				"java_library": {FromKind: "java_library", KindName: "custom_java_library", KindLoad: "//custom:defs.bzl"},
				"java_export":  {FromKind: "java_export", KindName: "java_export", KindLoad: "@rules_jvm_external//:defs.bzl"},
			},
			want: false,
		},
		{
			name: "applied map_kind in same BUILD file makes load managed for FixLoads",
			buildFile: `load("//custom:defs.bzl", "custom_java_library", "java_export")
java_export(name = "client")
custom_java_library(name = "helper")
`,
			ruleKind:  "java_export",
			kind:      "java_export",
			generated: true,
			kindMap: map[string]config.MappedKind{
				"java_library": {FromKind: "java_library", KindName: "custom_java_library", KindLoad: "//custom:defs.bzl"},
				"java_export":  {FromKind: "java_export", KindName: "java_export", KindLoad: "@rules_jvm_external//:defs.bzl"},
			},
			siblingKinds: map[string]string{"helper": "java_library"},
			want:         true,
		},
		{
			name: "existing unmanaged rules_jvm_external load preserved by FixLoads even with custom map_kind",
			buildFile: `load("@rules_jvm_external//:defs.bzl", "java_export")
java_export(name = "client")
`,
			ruleKind:  "java_export",
			kind:      "java_export",
			generated: true,
			kindMap: map[string]config.MappedKind{
				"java_export": {FromKind: "java_export", KindName: "java_export", KindLoad: "//custom:export.bzl"},
			},
			want: true,
		},
		{
			name: "transitioned java_library to stock kt_jvm_library",
			buildFile: `load("@rules_java//java:defs.bzl", "java_library")
kt_jvm_library(name = "lib", srcs = ["A.kt"])
`,
			ruleKind:  "kt_jvm_library",
			kind:      "kt_jvm_library",
			generated: true,
			want:      true,
		},
		{
			name: "transitioned java_library to rules_kotlin kt_jvm_library via map_kind",
			buildFile: `load("@rules_java//java:defs.bzl", "java_library")
kt_jvm_library(name = "lib", srcs = ["A.kt"])
`,
			ruleKind:  "kt_jvm_library",
			kind:      "kt_jvm_library",
			generated: true,
			kindMap: map[string]config.MappedKind{
				"kt_jvm_library": {FromKind: "kt_jvm_library", KindName: "kt_jvm_library", KindLoad: "@rules_kotlin//kotlin:jvm.bzl"},
			},
			want: true,
		},
		{
			name: "transitioned java_library to custom same-name kt_jvm_library macro",
			buildFile: `load("@rules_java//java:defs.bzl", "java_library")
kt_jvm_library(name = "lib", srcs = ["A.kt"])
`,
			ruleKind:  "kt_jvm_library",
			kind:      "kt_jvm_library",
			generated: true,
			kindMap: map[string]config.MappedKind{
				"kt_jvm_library": {FromKind: "kt_jvm_library", KindName: "kt_jvm_library", KindLoad: "//custom:kt.bzl"},
			},
			want: false,
		},
		{
			name: "aliased native load preserves contract",
			buildFile: `load("@rules_jvm_external//:defs.bzl", my_export = "java_export")
my_export(name = "client")
`,
			ruleKind:  "my_export",
			kind:      "java_export",
			generated: false,
			want:      true,
		},
		{
			name:      "non-generated rule without load does not establish native contract",
			buildFile: `java_export(name = "client")`,
			ruleKind:  "java_export",
			kind:      "java_export",
			generated: false,
			want:      false,
		},
		{
			name: "renamed map_kind to native java_export establishes contract on pass 1",
			buildFile: `load("@rules_jvm_external//:kt_defs.bzl", "kt_jvm_export")
java_export(name = "client")
`,
			ruleKind:  "java_export",
			factsKind: "kt_jvm_export",
			kind:      "java_export",
			generated: true,
			kindMap: map[string]config.MappedKind{
				"kt_jvm_export": {FromKind: "kt_jvm_export", KindName: "java_export", KindLoad: "@rules_jvm_external//:defs.bzl"},
			},
			want: true,
		},
		{
			name: "renamed map_kind to custom java_export macro rejects native contract",
			buildFile: `load("@rules_jvm_external//:kt_defs.bzl", "kt_jvm_export")
java_export(name = "client")
`,
			ruleKind:  "java_export",
			factsKind: "kt_jvm_export",
			kind:      "java_export",
			generated: true,
			kindMap: map[string]config.MappedKind{
				"kt_jvm_export": {FromKind: "kt_jvm_export", KindName: "java_export", KindLoad: "//custom:export.bzl"},
			},
			want: false,
		},
		{
			name: "renamed map_kind away from java_export does not fall back to stock load",
			buildFile: `load("@rules_jvm_external//:kt_defs.bzl", "kt_jvm_export")
java_export(name = "client")
`,
			ruleKind:  "java_export",
			kind:      "java_export",
			generated: true,
			kindMap: map[string]config.MappedKind{
				"java_export": {FromKind: "java_export", KindName: "custom_export", KindLoad: "//custom:export.bzl"},
			},
			want: false,
		},
		{
			name: "sibling renamed map_kind targeting java_export overrides stock load",
			buildFile: `load("@contrib_rules_jvm//java:defs.bzl", "java_export")
java_export(name = "client")
java_export(name = "other")
`,
			ruleKind:  "java_export",
			kind:      "java_export",
			generated: true,
			kindMap: map[string]config.MappedKind{
				"other_export": {FromKind: "other_export", KindName: "java_export", KindLoad: "//custom:export.bzl"},
			},
			siblingKinds: map[string]string{"other": "other_export"},
			want:         false,
		},
		{
			name: "map_kind merged into earlier baseJavaLoads entry loses to later stock load",
			buildFile: `load("@rules_java//java:defs.bzl", "java_library")
kt_jvm_library(name = "lib", srcs = ["A.kt"])
`,
			ruleKind:  "kt_jvm_library",
			kind:      "kt_jvm_library",
			generated: true,
			kindMap: map[string]config.MappedKind{
				"kt_jvm_library": {FromKind: "kt_jvm_library", KindName: "kt_jvm_library", KindLoad: "@contrib_rules_jvm//java:defs.bzl"},
			},
			want: true,
		},
		{
			name: "later appended custom load beats subsequent merge into earlier base load",
			buildFile: `load("@contrib_rules_jvm//java:defs.bzl", "java_export")
java_export(name = "client")
java_export(name = "custom_sibling")
java_export(name = "stock_sibling")
`,
			ruleKind:  "java_export",
			kind:      "java_export",
			generated: true,
			kindMap: map[string]config.MappedKind{
				"custom_export": {FromKind: "custom_export", KindName: "java_export", KindLoad: "//custom:export.bzl"},
				"stock_export":  {FromKind: "stock_export", KindName: "java_export", KindLoad: "@contrib_rules_jvm//java:defs.bzl"},
			},
			siblingKinds: map[string]string{
				"custom_sibling": "custom_export",
				"stock_sibling":  "stock_export",
			},
			want: false,
		},
		{
			name: "re-merging into earlier appended load preserves later appended load precedence",
			buildFile: `load("@contrib_rules_jvm//java:defs.bzl", "java_export")
java_export(name = "client")
java_export(name = "first")
java_export(name = "second")
java_export(name = "third")
`,
			ruleKind:  "java_export",
			kind:      "java_export",
			generated: true,
			kindMap: map[string]config.MappedKind{
				"custom_export": {FromKind: "custom_export", KindName: "java_export", KindLoad: "//custom:export.bzl"},
				"native_export": {FromKind: "native_export", KindName: "java_export", KindLoad: "@rules_jvm_external//:defs.bzl"},
			},
			siblingKinds: map[string]string{
				"first":  "custom_export",
				"second": "native_export",
				"third":  "custom_export",
			},
			want: true,
		},
		{
			name: "unregistered native export load is preserved as unmanaged",
			buildFile: `load("@rules_jvm_external//:defs.bzl", "java_export")
java_export(name = "client")
`,
			ruleKind:  "java_export",
			kind:      "java_export",
			generated: true,
			kindMap: map[string]config.MappedKind{
				"java_export": {FromKind: "java_export", KindName: "java_export", KindLoad: "//custom:export.bzl"},
			},
			want: true,
		},
		{
			name: "registered extra managed load is rewritten by FixLoads",
			buildFile: `load("@rules_jvm_external//:defs.bzl", "java_export")
java_export(name = "client")
`,
			ruleKind:  "java_export",
			kind:      "java_export",
			generated: true,
			kindMap: map[string]config.MappedKind{
				"java_export": {FromKind: "java_export", KindName: "java_export", KindLoad: "//custom:export.bzl"},
			},
			extraLoads: []rule.LoadInfo{
				{Name: "@rules_jvm_external//:defs.bzl"},
			},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, err := rule.LoadData("module/BUILD.bazel", "module", []byte(tc.buildFile))
			if err != nil {
				t.Fatal(err)
			}
			r := f.Rules[0]
			if r.Kind() != tc.ruleKind {
				t.Fatalf("rule kind = %q, want %q", r.Kind(), tc.ruleKind)
			}
			c := config.New()
			c.KindMap = tc.kindMap
			if len(tc.extraLoads) > 0 {
				RegisterManagedLoads(c, baseJavaLoads)
				RegisterManagedLoads(c, tc.extraLoads)
			}
			factsKind := tc.factsKind
			if factsKind == "" {
				factsKind = tc.kind
			}
			facts := generatedProviderFacts{kind: factsKind, sourceSet: productionSourceSet}
			if tc.generated {
				r.SetPrivateAttr(providerFactsKey, facts)
			}
			for _, sibling := range f.Rules[1:] {
				if kind, ok := tc.siblingKinds[sibling.Name()]; ok {
					sibling.SetPrivateAttr(providerFactsKey, generatedProviderFacts{kind: kind, sourceSet: productionSourceSet})
				}
			}
			record := providerRule{rule: r, config: c, facts: facts, file: f}
			if got := nativeCompilerContract(record, tc.kind); got != tc.want {
				t.Errorf("nativeCompilerContract() = %t, want %t", got, tc.want)
			}
		})
	}

	t.Run("annotation wrapper loads participate in active LoadFixer table", func(t *testing.T) {
		l := NewLanguage().(*javaLang)
		l.Configurer.annotationToWrapper["com.example.Wrap"] = loadInfo{
			from:   "//wrappers:defs.bzl",
			symbol: "wrapped_test",
		}
		f, err := rule.LoadData("module/BUILD.bazel", "module", []byte(`load("//wrappers:defs.bzl", "kt_jvm_library")
kt_jvm_library(name = "lib", srcs = ["A.kt"])
`))
		if err != nil {
			t.Fatal(err)
		}
		r := f.Rules[0]
		facts := generatedProviderFacts{kind: "kt_jvm_library", sourceSet: productionSourceSet}
		r.SetPrivateAttr(providerFactsKey, facts)
		c := config.New()
		record := providerRule{rule: r, config: c, facts: facts, file: f}
		// Because //wrappers:defs.bzl is registered via javaLang.Loads(), FixLoads
		// treats it as a managed load file and rewrites kt_jvm_library to its stock load.
		if !l.Resolver.nativeCompilerContract(record, "kt_jvm_library") {
			t.Fatal("jr.nativeCompilerContract() = false, want true when annotation wrapper load is managed")
		}
	})
}

func TestShouldEmitModuleNameInfersSiblingTestFriendOnFirstPass(t *testing.T) {
	c := config.New()
	new(resolve.Configurer).RegisterFlags(nil, "fix", c)
	rootCfg := javaconfig.New(".")
	mainCfg := rootCfg.NewChild()
	mainCfg.SetSourcesetRoot("client/src/main")
	testCfg := rootCfg.NewChild()
	testCfg.SetSourcesetRoot("client/src/test")
	c.Exts[languageName] = javaconfig.Configs{
		"client":                        rootCfg,
		"client/src/main/kotlin/ex/api": mainCfg,
		"client/src/test/kotlin/ex/api": testCfg,
	}
	l := NewLanguage().(*javaLang)
	jr := l.Resolver

	exportFile, err := rule.LoadData("client/BUILD.bazel", "client", []byte(`load("@rules_jvm_external//:defs.bzl", "java_export")
java_export(name = "client", maven_coordinates = "com.example:client:1.0")
`))
	if err != nil {
		t.Fatal(err)
	}
	jr.Imports(c, exportFile.Rules[0], exportFile)

	pkg := types.NewPackageName("ex.api")
	mainFacts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
		Directory:               "client/src/main/kotlin/ex/api",
		SourceSet:               productionSourceSet,
		Files:                   []string{"client/src/main/kotlin/ex/api/Api.kt"},
		PackageName:             pkg,
		HasInternalDeclarations: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	mainRule := rule.NewRule("kt_jvm_library", "api")
	mainRule.SetAttr("srcs", []string{"Api.kt"})
	mainRule.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
		kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{mainFacts},
	})
	l.kotlinLibraries[label.New("", "client/src/main/kotlin/ex/api", "api").String()] = true
	jr.Imports(c, mainRule, rule.EmptyFile("client/src/main/kotlin/ex/api/BUILD.bazel", "client/src/main/kotlin/ex/api"))

	// Newly generated test rule has no associates attribute yet on pass 1.
	testRule := rule.NewRule("kt_jvm_test", "ApiTest")
	testRule.SetAttr("srcs", []string{"ApiTest.kt"})
	testRule.SetPrivateAttr(testPackagesKey, []types.PackageName{pkg})
	jr.Imports(c, testRule, rule.EmptyFile("client/src/test/kotlin/ex/api/BUILD.bazel", "client/src/test/kotlin/ex/api"))

	jr.ensureProviders(c)
	gotName, gotEmit := jr.shouldEmitModuleName(label.New("", "client/src/main/kotlin/ex/api", "api"))
	if !gotEmit || gotName != "client" {
		t.Fatalf("shouldEmitModuleName(api) = (%q, %t), want (\"client\", true)", gotName, gotEmit)
	}
}

func TestShouldEmitModuleNameInfersSplitPackageTestFriendOnFirstPass(t *testing.T) {
	c := config.New()
	new(resolve.Configurer).RegisterFlags(nil, "fix", c)
	c.KindMap = map[string]config.MappedKind{
		"java_test": {FromKind: "java_test", KindName: "kt_jvm_test", KindLoad: "@rules_kotlin//kotlin:jvm.bzl"},
	}
	rootCfg := javaconfig.New(".")
	mainCfg := rootCfg.NewChild()
	mainCfg.SetSourcesetRoot("client/src/main")
	testCfg := rootCfg.NewChild()
	testCfg.SetSourcesetRoot("client/src/test")
	c.Exts[languageName] = javaconfig.Configs{
		"client":                     rootCfg,
		"client/src/main/kotlin/a":   mainCfg,
		"client/src/main/kotlin/b":   mainCfg,
		"client/src/test/kotlin/app": testCfg,
	}
	l := NewLanguage().(*javaLang)
	jr := l.Resolver

	exportFile, err := rule.LoadData("client/BUILD.bazel", "client", []byte(`load("@rules_jvm_external//:defs.bzl", "java_export")
java_export(name = "client", maven_coordinates = "com.example:client:1.0")
`))
	if err != nil {
		t.Fatal(err)
	}
	jr.Imports(c, exportFile.Rules[0], exportFile)

	pkg := types.NewPackageName("ex.split")
	classA, err := types.ParseClassName("ex.split.Alpha")
	if err != nil {
		t.Fatal(err)
	}
	classB, err := types.ParseClassName("ex.split.Beta")
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		dir   string
		name  string
		file  string
		class types.ClassName
	}{
		{"client/src/main/kotlin/a", "a", "Alpha.kt", *classA},
		{"client/src/main/kotlin/b", "b", "Beta.kt", *classB},
	} {
		facts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
			Directory:               item.dir,
			SourceSet:               productionSourceSet,
			Files:                   []string{item.dir + "/" + item.file},
			PackageName:             pkg,
			DeclaredClasses:         []types.ClassName{item.class},
			HasInternalDeclarations: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		r := rule.NewRule("kt_jvm_library", item.name)
		r.SetAttr("srcs", []string{item.file})
		r.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
			kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{facts},
		})
		l.kotlinLibraries[label.New("", item.dir, item.name).String()] = true
		jr.Imports(c, r, rule.EmptyFile(item.dir+"/BUILD.bazel", item.dir))
	}

	testFacts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
		Directory:       "client/src/test/kotlin/app",
		SourceSet:       testSourceSet,
		Files:           []string{"client/src/test/kotlin/app/AlphaTest.kt"},
		PackageName:     pkg,
		ImportedClasses: []types.ClassName{*classA},
	})
	if err != nil {
		t.Fatal(err)
	}
	testRule := rule.NewRule("kt_jvm_test", "AlphaTest")
	testRule.SetAttr("srcs", []string{"AlphaTest.kt"})
	testRule.SetPrivateAttr(testPackagesKey, []types.PackageName{pkg})
	testRule.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
		kind: "kt_jvm_test", sourceSet: testSourceSet, sources: []compilation.SourceFacts{testFacts},
	})
	jr.Imports(c, testRule, rule.EmptyFile("client/src/test/kotlin/app/BUILD.bazel", "client/src/test/kotlin/app"))

	jr.ensureProviders(c)
	if gotName, gotEmit := jr.shouldEmitModuleName(label.New("", "client/src/main/kotlin/a", "a")); !gotEmit || gotName != "client" {
		t.Fatalf("shouldEmitModuleName(a) = (%q, %t), want (\"client\", true)", gotName, gotEmit)
	}
	if gotName, gotEmit := jr.shouldEmitModuleName(label.New("", "client/src/main/kotlin/b", "b")); gotEmit {
		t.Fatalf("shouldEmitModuleName(b) = (%q, %t), want (\"\", false)", gotName, gotEmit)
	}
}

func TestComputeKotlinModulesClearsStaleUnkeptAssociateOnFirstPass(t *testing.T) {
	c := config.New()
	new(resolve.Configurer).RegisterFlags(nil, "fix", c)
	rootCfg := javaconfig.New(".")
	mainCfg := rootCfg.NewChild()
	mainCfg.SetSourcesetRoot("client/src/main")
	testCfg := rootCfg.NewChild()
	testCfg.SetSourcesetRoot("client/src/test")
	c.Exts[languageName] = javaconfig.Configs{
		"client":                        rootCfg,
		"client/src/main/kotlin/ex/api": mainCfg,
		"client/src/test/kotlin/ex/api": testCfg,
	}
	l := NewLanguage().(*javaLang)
	jr := l.Resolver

	exportFile, err := rule.LoadData("client/BUILD.bazel", "client", []byte(`load("@rules_jvm_external//:defs.bzl", "java_export")
java_export(name = "client", maven_coordinates = "com.example:client:1.0")
`))
	if err != nil {
		t.Fatal(err)
	}
	jr.Imports(c, exportFile.Rules[0], exportFile)

	mainFacts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
		Directory:               "client/src/main/kotlin/ex/api",
		SourceSet:               productionSourceSet,
		Files:                   []string{"client/src/main/kotlin/ex/api/Api.kt"},
		PackageName:             types.NewPackageName("ex.api"),
		HasInternalDeclarations: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	mainRule := rule.NewRule("kt_jvm_library", "api")
	mainRule.SetAttr("srcs", []string{"Api.kt"})
	mainRule.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
		kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{mainFacts},
	})
	l.kotlinLibraries[label.New("", "client/src/main/kotlin/ex/api", "api").String()] = true
	jr.Imports(c, mainRule, rule.EmptyFile("client/src/main/kotlin/ex/api/BUILD.bazel", "client/src/main/kotlin/ex/api"))

	// Managed test suite moved to a different JVM package but still carries a stale unkept associate from the previous run.
	testRule := rule.NewRule("java_test_suite", "api")
	testRule.SetAttr("srcs", []string{"ApiTest.kt"})
	testRule.SetAttr("associates", []string{"//client/src/main/kotlin/ex/api:api"})
	testRule.SetPrivateAttr(providerFactsKey, generatedProviderFacts{kind: "java_test_suite", sourceSet: testSourceSet})
	testRule.SetPrivateAttr(providerImportsKey, types.ResolveInput{
		PackageNames: sorted_set.NewSortedSetFn([]types.PackageName{types.NewPackageName("ex.other")}, types.PackageNameLess),
	})
	jr.Imports(c, testRule, rule.EmptyFile("client/src/test/kotlin/ex/api/BUILD.bazel", "client/src/test/kotlin/ex/api"))

	jr.ensureProviders(c)
	if gotName, gotEmit := jr.shouldEmitModuleName(label.New("", "client/src/main/kotlin/ex/api", "api")); gotEmit {
		t.Fatalf("shouldEmitModuleName(api) = (%q, %t), want (\"\", false) when only associate is stale and unkept", gotName, gotEmit)
	}
}

func TestComputeKotlinModulesInfersModuleGranularityTestFriendOnFirstPass(t *testing.T) {
	c := config.New()
	new(resolve.Configurer).RegisterFlags(nil, "fix", c)
	rootCfg := javaconfig.New(".")
	rootCfg.SetResolveToJavaExports(false)
	if err := rootCfg.SetModuleGranularity("module"); err != nil {
		t.Fatal(err)
	}
	pkgCfg := rootCfg.NewChild()
	c.Exts[languageName] = javaconfig.Configs{
		"client":     rootCfg,
		"client/mod": pkgCfg,
	}
	l := NewLanguage().(*javaLang)
	jr := l.Resolver

	exportFile, err := rule.LoadData("client/BUILD.bazel", "client", []byte(`load("@rules_jvm_external//:defs.bzl", "java_export")
java_export(name = "client", maven_coordinates = "com.example:client:1.0")
`))
	if err != nil {
		t.Fatal(err)
	}
	jr.Imports(c, exportFile.Rules[0], exportFile)

	apiClass, err := types.ParseClassName("ex.api.Api")
	if err != nil {
		t.Fatal(err)
	}
	mainFacts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
		Directory:               "client/mod",
		SourceSet:               productionSourceSet,
		Files:                   []string{"client/mod/Api.kt"},
		PackageName:             types.NewPackageName("ex.api"),
		DeclaredClasses:         []types.ClassName{*apiClass},
		HasInternalDeclarations: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	mainRule := rule.NewRule("kt_jvm_library", "mod")
	mainRule.SetAttr("srcs", []string{"Api.kt"})
	mainRule.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
		kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{mainFacts},
	})
	l.kotlinLibraries[label.New("", "client/mod", "mod").String()] = true

	testFacts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
		Directory:       "client/mod",
		SourceSet:       testSourceSet,
		Files:           []string{"client/mod/ApiTest.kt"},
		PackageName:     types.NewPackageName("ex.other"),
		ImportedClasses: []types.ClassName{*apiClass},
	})
	if err != nil {
		t.Fatal(err)
	}
	testRule := rule.NewRule("kt_jvm_test", "ApiTest")
	testRule.SetAttr("srcs", []string{"ApiTest.kt"})
	testRule.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
		kind: "kt_jvm_test", sourceSet: testSourceSet, sources: []compilation.SourceFacts{testFacts},
	})
	testRule.SetPrivateAttr(providerImportsKey, types.ResolveInput{
		PackageNames:    sorted_set.NewSortedSetFn([]types.PackageName{types.NewPackageName("ex.other")}, types.PackageNameLess),
		ImportedClasses: sorted_set.NewSortedSetFn([]types.ClassName{*apiClass}, types.ClassNameLess),
	})

	modFile := rule.EmptyFile("client/mod/BUILD.bazel", "client/mod")
	jr.Imports(c, mainRule, modFile)
	jr.Imports(c, testRule, modFile)

	jr.ensureProviders(c)
	if gotName, gotEmit := jr.shouldEmitModuleName(label.New("", "client/mod", "mod")); !gotEmit || gotName != "client" {
		t.Fatalf("shouldEmitModuleName(mod) = (%q, %t), want (\"client\", true)", gotName, gotEmit)
	}
}

func TestComputeKotlinModulesPlansSCCChainOnFirstPass(t *testing.T) {
	c := config.New()
	new(resolve.Configurer).RegisterFlags(nil, "fix", c)
	rootCfg := javaconfig.New(".")
	sccCfg := rootCfg.NewChild()
	if err := sccCfg.SetModuleGranularity("scc"); err != nil {
		t.Fatal(err)
	}
	c.Exts[languageName] = javaconfig.Configs{
		"client":                     rootCfg,
		"client/src/main/kotlin/mod": sccCfg,
	}
	l := NewLanguage().(*javaLang)
	jr := l.Resolver

	exportFile, err := rule.LoadData("client/BUILD.bazel", "client", []byte(`load("@rules_jvm_external//:defs.bzl", "java_export")
java_export(name = "client", maven_coordinates = "com.example:client-core:1.0")
`))
	if err != nil {
		t.Fatal(err)
	}
	jr.Imports(c, exportFile.Rules[0], exportFile)

	leafFacts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
		Directory: "client/src/main/kotlin/mod", SourceSet: productionSourceSet,
		Files: []string{"client/src/main/kotlin/mod/Leaf.kt"}, PackageName: types.NewPackageName("ex.mod"),
	})
	if err != nil {
		t.Fatal(err)
	}
	midFacts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
		Directory: "client/src/main/kotlin/mod", SourceSet: productionSourceSet,
		Files: []string{"client/src/main/kotlin/mod/Mid.kt"}, PackageName: types.NewPackageName("ex.mod"),
	})
	if err != nil {
		t.Fatal(err)
	}

	leaf := rule.NewRule("kt_jvm_library", "leaf")
	leaf.SetAttr("srcs", []string{"Leaf.kt"})
	leaf.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
		kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{leafFacts},
	})
	leaf.SetPrivateAttr(providerImportsKey, types.ResolveInput{})

	mid := rule.NewRule("kt_jvm_library", "mid")
	mid.SetAttr("srcs", []string{"Mid.kt"})
	mid.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
		kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{midFacts},
		plannedDeps: []string{":leaf"},
	})
	mid.SetPrivateAttr(providerImportsKey, types.ResolveInput{})

	modPkg := "client/src/main/kotlin/mod"
	l.kotlinLibraries[label.New("", modPkg, "leaf").String()] = true
	l.kotlinLibraries[label.New("", modPkg, "mid").String()] = true
	modFile := rule.EmptyFile(modPkg+"/BUILD.bazel", modPkg)
	jr.Imports(c, leaf, modFile)
	jr.Imports(c, mid, modFile)

	jr.ensureProviders(c)
	if gotName, gotEmit := jr.shouldEmitModuleName(label.New("", modPkg, "leaf")); !gotEmit || gotName != "client-core" {
		t.Fatalf("shouldEmitModuleName(leaf) = (%q, %t), want (\"client-core\", true)", gotName, gotEmit)
	}
	if gotName, gotEmit := jr.shouldEmitModuleName(label.New("", modPkg, "mid")); gotEmit {
		t.Fatalf("shouldEmitModuleName(mid) = (%q, %t), want (\"\", false) because mid associates leaf", gotName, gotEmit)
	}
	if eff, err := jr.effectiveKotlinModuleName(label.New("", modPkg, "mid")); err != nil || eff != "client-core" {
		t.Fatalf("effectiveKotlinModuleName(mid) = (%q, %v), want (\"client-core\", nil)", eff, err)
	}
}

func TestComputeKotlinModulesConvergesSharedExportFriendsOnFirstPass(t *testing.T) {
	c := config.New()
	new(resolve.Configurer).RegisterFlags(nil, "fix", c)
	rootCfg := javaconfig.New(".")
	mainCfg := rootCfg.NewChild()
	mainCfg.SetSourcesetRoot("client/src/main")
	testCfg := rootCfg.NewChild()
	testCfg.SetSourcesetRoot("client/src/test")
	c.Exts[languageName] = javaconfig.Configs{
		"client":                     rootCfg,
		"client/src/main/kotlin/a":   mainCfg,
		"client/src/main/kotlin/b":   mainCfg,
		"client/src/test/kotlin/a":   testCfg,
		"client/src/test/kotlin/b":   testCfg,
		"client/src/test/kotlin/all": testCfg,
	}
	l := NewLanguage().(*javaLang)
	jr := l.Resolver

	exportFile, err := rule.LoadData("client/BUILD.bazel", "client", []byte(`load("@rules_jvm_external//:defs.bzl", "java_export")
java_export(name = "client", maven_coordinates = "com.example:client:1.0")
`))
	if err != nil {
		t.Fatal(err)
	}
	jr.Imports(c, exportFile.Rules[0], exportFile)

	pkgA := types.NewPackageName("ex.a")
	pkgB := types.NewPackageName("ex.b")
	for _, item := range []struct {
		dir  string
		name string
		file string
		pkg  types.PackageName
	}{
		{"client/src/main/kotlin/a", "a", "A.kt", pkgA},
		{"client/src/main/kotlin/b", "b", "B.kt", pkgB},
	} {
		facts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
			Directory: item.dir, SourceSet: productionSourceSet,
			Files: []string{item.dir + "/" + item.file}, PackageName: item.pkg,
			HasInternalDeclarations: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		r := rule.NewRule("kt_jvm_library", item.name)
		r.SetAttr("srcs", []string{item.file})
		r.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
			kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{facts},
		})
		l.kotlinLibraries[label.New("", item.dir, item.name).String()] = true
		jr.Imports(c, r, rule.EmptyFile(item.dir+"/BUILD.bazel", item.dir))
	}

	for _, item := range []struct {
		dir  string
		name string
		pkgs []types.PackageName
	}{
		{"client/src/test/kotlin/a", "ATest", []types.PackageName{pkgA}},
		{"client/src/test/kotlin/b", "BTest", []types.PackageName{pkgB}},
		{"client/src/test/kotlin/all", "ABTest", []types.PackageName{pkgA, pkgB}},
	} {
		r := rule.NewRule("kt_jvm_test", item.name)
		r.SetAttr("srcs", []string{item.name + ".kt"})
		r.SetPrivateAttr(testPackagesKey, item.pkgs)
		jr.Imports(c, r, rule.EmptyFile(item.dir+"/BUILD.bazel", item.dir))
	}

	jr.ensureProviders(c)
	for _, lbl := range []label.Label{
		label.New("", "client/src/main/kotlin/a", "a"),
		label.New("", "client/src/main/kotlin/b", "b"),
	} {
		if gotName, gotEmit := jr.shouldEmitModuleName(lbl); !gotEmit || gotName != "client" {
			t.Fatalf("shouldEmitModuleName(%s) = (%q, %t), want (\"client\", true)", lbl, gotName, gotEmit)
		}
	}
	if eff, err := jr.effectiveKotlinModuleName(label.New("", "client/src/test/kotlin/all", "ABTest")); err != nil || eff != "client" {
		t.Fatalf("effectiveKotlinModuleName(ABTest) = (%q, %v), want (\"client\", nil)", eff, err)
	}
}

func TestComputeKotlinModulesBootstrapsSharedExportFriendsWithoutSeparateSingleLibraryTests(t *testing.T) {
	c := config.New()
	new(resolve.Configurer).RegisterFlags(nil, "fix", c)
	rootCfg := javaconfig.New(".")
	mainCfg := rootCfg.NewChild()
	mainCfg.SetSourcesetRoot("client/src/main")
	testCfg := rootCfg.NewChild()
	testCfg.SetSourcesetRoot("client/src/test")
	c.Exts[languageName] = javaconfig.Configs{
		"client":                     rootCfg,
		"client/src/main/kotlin/a":   mainCfg,
		"client/src/main/kotlin/b":   mainCfg,
		"client/src/main/kotlin/c":   mainCfg,
		"client/src/test/kotlin/all": testCfg,
	}
	l := NewLanguage().(*javaLang)
	jr := l.Resolver

	exportFile, err := rule.LoadData("client/BUILD.bazel", "client", []byte(`load("@rules_jvm_external//:defs.bzl", "java_export")
java_export(name = "client", maven_coordinates = "com.example:client:1.0")
`))
	if err != nil {
		t.Fatal(err)
	}
	jr.Imports(c, exportFile.Rules[0], exportFile)

	pkgA := types.NewPackageName("ex.a")
	pkgB := types.NewPackageName("ex.b")
	pkgC := types.NewPackageName("ex.c")
	for _, item := range []struct {
		dir  string
		name string
		file string
		pkg  types.PackageName
	}{
		{"client/src/main/kotlin/a", "a", "A.kt", pkgA},
		{"client/src/main/kotlin/b", "b", "B.kt", pkgB},
		{"client/src/main/kotlin/c", "c", "C.kt", pkgC},
	} {
		facts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
			Directory: item.dir, SourceSet: productionSourceSet,
			Files: []string{item.dir + "/" + item.file}, PackageName: item.pkg,
			HasInternalDeclarations: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		r := rule.NewRule("kt_jvm_library", item.name)
		r.SetAttr("srcs", []string{item.file})
		r.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
			kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{facts},
		})
		l.kotlinLibraries[label.New("", item.dir, item.name).String()] = true
		jr.Imports(c, r, rule.EmptyFile(item.dir+"/BUILD.bazel", item.dir))
	}

	// Only ABTest covers both a and b; there are no separate ATest or BTest targets,
	// and c has no friend consumers at all.
	abTest := rule.NewRule("java_test_suite", "ABTest")
	abTest.SetAttr("srcs", []string{"ABTest.kt"})
	abTest.SetPrivateAttr(testPackagesKey, []types.PackageName{pkgA, pkgB})
	jr.Imports(c, abTest, rule.EmptyFile("client/src/test/kotlin/all/BUILD.bazel", "client/src/test/kotlin/all"))

	jr.ensureProviders(c)
	for _, lbl := range []label.Label{
		label.New("", "client/src/main/kotlin/a", "a"),
		label.New("", "client/src/main/kotlin/b", "b"),
	} {
		if gotName, gotEmit := jr.shouldEmitModuleName(lbl); !gotEmit || gotName != "client" {
			t.Fatalf("shouldEmitModuleName(%s) = (%q, %t), want (\"client\", true)", lbl, gotName, gotEmit)
		}
	}
	if gotName, gotEmit := jr.shouldEmitModuleName(label.New("", "client/src/main/kotlin/c", "c")); gotEmit {
		t.Fatalf("shouldEmitModuleName(c) = (%q, %t), want (\"\", false) for unreferenced library", gotName, gotEmit)
	}
	if eff, err := jr.effectiveKotlinModuleName(label.New("", "client/src/test/kotlin/all", "ABTest")); err != nil || eff != "client" {
		t.Fatalf("effectiveKotlinModuleName(ABTest) = (%q, %v), want (\"client\", nil)", eff, err)
	}
}

func TestComputeKotlinModulesIncludesExportsInFriendPlan(t *testing.T) {
	for _, tc := range []struct {
		name           string
		mode           string
		wantAssociated bool
	}{
		{name: "inferred export class", mode: "inferred", wantAssociated: true},
		{name: "kept export label matches Resolve without duplicating compile edges", mode: "kept_export", wantAssociated: false},
		{name: "kept dep label matches Resolve without duplicating deps and associates", mode: "kept_dep", wantAssociated: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := config.New()
			new(resolve.Configurer).RegisterFlags(nil, "fix", c)
			rootCfg := javaconfig.New(".")
			rootCfg.SetResolveToJavaExports(false)
			modCfg := rootCfg.NewChild()
			modCfg.SetKotlinModuleName("client-core")
			modPkg := "client/mod"
			c.Exts[languageName] = javaconfig.Configs{
				"client": rootCfg,
				modPkg:   modCfg,
			}
			l := NewLanguage().(*javaLang)
			jr := l.Resolver

			leafPkg := types.NewPackageName("ex.leaf")
			midPkg := types.NewPackageName("ex.mid")
			leafClass := types.NewClassName(leafPkg, "Leaf")
			leafFacts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
				Directory: modPkg, SourceSet: productionSourceSet,
				Files: []string{modPkg + "/Leaf.kt"}, PackageName: leafPkg,
				DeclaredClasses: []types.ClassName{leafClass},
			})
			if err != nil {
				t.Fatal(err)
			}
			midInput := compilation.SourceFactsInput{
				Directory: modPkg, SourceSet: productionSourceSet,
				Files: []string{modPkg + "/Mid.kt"}, PackageName: midPkg,
				DeclaredClasses: []types.ClassName{types.NewClassName(midPkg, "Mid")},
			}
			if tc.mode == "inferred" {
				midInput.ExportedClasses = []types.ClassName{leafClass}
			}
			midFacts, err := compilation.NewSourceFacts(midInput)
			if err != nil {
				t.Fatal(err)
			}

			var mid *rule.Rule
			var modFile *rule.File
			midResolveInput := types.ResolveInput{
				PackageNames:         sorted_set.NewSortedSetFn([]types.PackageName{midPkg}, types.PackageNameLess),
				ImportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
				ImportedClasses:      sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
				ExportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess),
				ExportedClassNames:   sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess),
			}
			if tc.mode == "kept_export" || tc.mode == "kept_dep" {
				attr := "exports"
				if tc.mode == "kept_dep" {
					attr = "deps"
				}
				modFile, err = rule.LoadData(modPkg+"/BUILD.bazel", modPkg, []byte(fmt.Sprintf(`load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
kt_jvm_library(
    name = "leaf",
    srcs = ["Leaf.kt"],
)
kt_jvm_library(
    name = "mid",
    srcs = ["Mid.kt"],
    %s = [
        ":leaf",  # keep
    ],
)
`, attr)))
				if err != nil {
					t.Fatal(err)
				}
				leaf := modFile.Rules[0]
				mid = modFile.Rules[1]
				leaf.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
					kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{leafFacts},
				})
				mid.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
					kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{midFacts},
				})
				mid.SetPrivateAttr(providerImportsKey, midResolveInput)
				l.kotlinLibraries[label.New("", modPkg, "leaf").String()] = true
				l.kotlinLibraries[label.New("", modPkg, "mid").String()] = true
				jr.Imports(c, leaf, modFile)
				jr.Imports(c, mid, modFile)
			} else {
				modFile = rule.EmptyFile(modPkg+"/BUILD.bazel", modPkg)
				leaf := rule.NewRule("kt_jvm_library", "leaf")
				leaf.SetAttr("srcs", []string{"Leaf.kt"})
				leaf.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
					kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{leafFacts},
				})
				mid = rule.NewRule("kt_jvm_library", "mid")
				mid.SetAttr("srcs", []string{"Mid.kt"})
				mid.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
					kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{midFacts},
				})
				midResolveInput.ExportedClassNames = sorted_set.NewSortedSetFn([]types.ClassName{leafClass}, types.ClassNameLess)
				mid.SetPrivateAttr(providerImportsKey, midResolveInput)
				l.kotlinLibraries[label.New("", modPkg, "leaf").String()] = true
				l.kotlinLibraries[label.New("", modPkg, "mid").String()] = true
				jr.Imports(c, leaf, modFile)
				jr.Imports(c, mid, modFile)
			}

			jr.ensureProviders(c)
			if tc.wantAssociated {
				if gotName, gotEmit := jr.shouldEmitModuleName(label.New("", modPkg, "leaf")); !gotEmit || gotName != "client-core" {
					t.Fatalf("shouldEmitModuleName(leaf) = (%q, %t), want (\"client-core\", true)", gotName, gotEmit)
				}
				if gotName, gotEmit := jr.shouldEmitModuleName(label.New("", modPkg, "mid")); gotEmit {
					t.Fatalf("shouldEmitModuleName(mid) = (%q, %t), want (\"\", false) because mid associates exported leaf", gotName, gotEmit)
				}
				if eff, err := jr.effectiveKotlinModuleName(label.New("", modPkg, "mid")); err != nil || eff != "client-core" {
					t.Fatalf("effectiveKotlinModuleName(mid) = (%q, %v), want (\"client-core\", nil)", eff, err)
				}
				return
			}

			// Freshly generated rule passed to Resolve does not carry old's # keep
			// deps/exports; verify populateAssociatesAttr and computeKotlinModules agree.
			genMid := rule.NewRule("kt_jvm_library", "mid")
			genMid.SetAttr("srcs", []string{"Mid.kt"})
			jr.populateAssociatesAttr(c, nil, midResolveInput, genMid, false, label.New("", modPkg, "mid"))
			if got := genMid.AttrStrings("associates"); len(got) != 0 {
				t.Fatalf("populateAssociatesAttr(mid) associates = %v, want empty", got)
			}
			if got := genMid.AttrString("module_name"); got != "client-core" {
				t.Fatalf("populateAssociatesAttr(mid) module_name = %q, want \"client-core\"", got)
			}
			if gotName, gotEmit := jr.shouldEmitModuleName(label.New("", modPkg, "mid")); !gotEmit || gotName != "client-core" {
				t.Fatalf("shouldEmitModuleName(mid) = (%q, %t), want (\"client-core\", true)", gotName, gotEmit)
			}
		})
	}
}

func TestComputeKotlinModulesDoesNotBootstrapUnmanagedLibraryIntoSharedExport(t *testing.T) {
	c := config.New()
	new(resolve.Configurer).RegisterFlags(nil, "fix", c)
	rootCfg := javaconfig.New(".")
	mainCfg := rootCfg.NewChild()
	mainCfg.SetSourcesetRoot("client/src/main")
	testCfg := rootCfg.NewChild()
	testCfg.SetSourcesetRoot("client/src/test")
	c.Exts[languageName] = javaconfig.Configs{
		"client":                     rootCfg,
		"client/src/main/kotlin/a":   mainCfg,
		"client/src/main/kotlin/b":   mainCfg,
		"client/src/test/kotlin/all": testCfg,
	}
	l := NewLanguage().(*javaLang)
	jr := l.Resolver

	exportFile, err := rule.LoadData("client/BUILD.bazel", "client", []byte(`load("@rules_jvm_external//:defs.bzl", "java_export")
java_export(name = "client", maven_coordinates = "com.example:client:1.0")
`))
	if err != nil {
		t.Fatal(err)
	}
	jr.Imports(c, exportFile.Rules[0], exportFile)

	pkgA := types.NewPackageName("ex.a")
	pkgB := types.NewPackageName("ex.b")

	// Library a has # keep and no module_name, so Gazelle cannot emit module_name = "client" on it.
	aFile, err := rule.LoadData("client/src/main/kotlin/a/BUILD.bazel", "client/src/main/kotlin/a", []byte(`load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
# keep
kt_jvm_library(name = "a", srcs = ["A.kt"])
`))
	if err != nil {
		t.Fatal(err)
	}
	aFacts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
		Directory: "client/src/main/kotlin/a", SourceSet: productionSourceSet,
		Files: []string{"client/src/main/kotlin/a/A.kt"}, PackageName: pkgA,
		HasInternalDeclarations: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	aFile.Rules[0].SetPrivateAttr(providerFactsKey, generatedProviderFacts{
		kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{aFacts},
	})
	l.kotlinLibraries[label.New("", "client/src/main/kotlin/a", "a").String()] = true
	jr.Imports(c, aFile.Rules[0], aFile)

	// Library b is managed and could emit module_name = "client".
	bFacts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
		Directory: "client/src/main/kotlin/b", SourceSet: productionSourceSet,
		Files: []string{"client/src/main/kotlin/b/B.kt"}, PackageName: pkgB,
		HasInternalDeclarations: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	bRule := rule.NewRule("kt_jvm_library", "b")
	bRule.SetAttr("srcs", []string{"B.kt"})
	bRule.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
		kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{bFacts},
	})
	l.kotlinLibraries[label.New("", "client/src/main/kotlin/b", "b").String()] = true
	jr.Imports(c, bRule, rule.EmptyFile("client/src/main/kotlin/b/BUILD.bazel", "client/src/main/kotlin/b"))

	// ABTest spans both a and b; since a cannot emit module_name = "client", a and b
	// have conflicting effective module names and must not be bootstrapped together.
	abTest := rule.NewRule("java_test_suite", "ABTest")
	abTest.SetAttr("srcs", []string{"ABTest.kt"})
	abTest.SetPrivateAttr(testPackagesKey, []types.PackageName{pkgA, pkgB})
	jr.Imports(c, abTest, rule.EmptyFile("client/src/test/kotlin/all/BUILD.bazel", "client/src/test/kotlin/all"))

	jr.ensureProviders(c)
	lblA := label.New("", "client/src/main/kotlin/a", "a")
	lblB := label.New("", "client/src/main/kotlin/b", "b")
	if gotName, gotEmit := jr.shouldEmitModuleName(lblA); gotEmit {
		t.Fatalf("shouldEmitModuleName(a) = (%q, %t), want (\"\", false) for # keep rule", gotName, gotEmit)
	}
	if effA, err := jr.effectiveKotlinModuleName(lblA); err != nil || effA != defaultKotlinModuleName(lblA) {
		t.Fatalf("effectiveKotlinModuleName(a) = (%q, %v), want %q", effA, err, defaultKotlinModuleName(lblA))
	}
	if gotName, gotEmit := jr.shouldEmitModuleName(lblB); gotEmit {
		t.Fatalf("shouldEmitModuleName(b) = (%q, %t), want (\"\", false) when ABTest conflicts with # keep a", gotName, gotEmit)
	}
}

func TestNativeCompilerContractRespectsMappedKindWhenImportsReceivesUnmappedCopy(t *testing.T) {
	c := config.New()
	c.KindMap = map[string]config.MappedKind{
		"kt_jvm_export": {
			FromKind: "kt_jvm_export",
			KindName: "custom_kt_jvm_export",
			KindLoad: "//libs/bazel/jvm:rules.bzl",
		},
	}
	f, err := rule.LoadData("module/BUILD.bazel", "module", []byte(`load("//libs/bazel/jvm:rules.bzl", "custom_kt_jvm_export")
custom_kt_jvm_export(name = "slice", srcs = ["Slice.kt"])
`))
	if err != nil {
		t.Fatal(err)
	}
	f.Rules[0].SetPrivateAttr(providerFactsKey, generatedProviderFacts{
		kind: "kt_jvm_export", sourceSet: productionSourceSet,
	})
	// Gazelle's inverseMapKindResolver passes Imports a shallow copy with the unmapped kind.
	unmappedCopy := *f.Rules[0]
	unmappedCopy.SetKind("kt_jvm_export")
	record := providerRule{
		rule:   &unmappedCopy,
		config: c,
		file:   f,
		facts:  generatedProviderFacts{kind: "kt_jvm_export", sourceSet: productionSourceSet},
	}
	if nativeCompilerContract(record, "kt_jvm_export") {
		t.Fatal("nativeCompilerContract() = true, want false for custom_kt_jvm_export even when Imports receives unmapped copy")
	}
}

func TestComputeKotlinModulesResolvesRetainedFriendInheritanceBeforePruningBootstrap(t *testing.T) {
	for _, tc := range []struct {
		name  string
		bRule string
	}{
		{
			name:  "kotlin_associates",
			bRule: `kt_jvm_library(name = "b", srcs = ["B.kt"], kotlin_associates = ["//client/src/main/kotlin/a:a"])`,
		},
		{
			name:  "kept associates",
			bRule: `kt_jvm_library(name = "b", srcs = ["B.kt"], associates = ["//client/src/main/kotlin/a:a"], # keep` + "\n)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := config.New()
			rootCfg := javaconfig.New(".")
			mainCfg := rootCfg.NewChild()
			mainCfg.SetSourcesetRoot("client/src/main")
			testCfg := rootCfg.NewChild()
			testCfg.SetSourcesetRoot("client/src/test")
			c.Exts[languageName] = javaconfig.Configs{
				"client":                     rootCfg,
				"client/src/main/kotlin/a":   mainCfg,
				"client/src/main/kotlin/b":   mainCfg,
				"client/src/main/kotlin/d":   mainCfg,
				"client/src/test/kotlin/all": testCfg,
			}
			l := NewLanguage().(*javaLang)
			jr := l.Resolver

			exportFile, err := rule.LoadData("client/BUILD.bazel", "client", []byte(`load("@rules_jvm_external//:defs.bzl", "java_export")
java_export(name = "client", maven_coordinates = "com.example:client:1.0")
`))
			if err != nil {
				t.Fatal(err)
			}
			jr.Imports(c, exportFile.Rules[0], exportFile)

			pkgA := types.NewPackageName("ex.a")
			pkgB := types.NewPackageName("ex.b")
			pkgD := types.NewPackageName("ex.d")

			makeFacts := func(dir, file string, pkg types.PackageName) compilation.SourceFacts {
				t.Helper()
				f, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
					Directory: dir, SourceSet: productionSourceSet,
					Files: []string{dir + "/" + file}, PackageName: pkg,
					HasInternalDeclarations: true,
				})
				if err != nil {
					t.Fatal(err)
				}
				return f
			}

			aRule := rule.NewRule("kt_jvm_library", "a")
			aRule.SetAttr("srcs", []string{"A.kt"})
			aRule.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
				kind: "kt_jvm_library", sourceSet: productionSourceSet,
				sources: []compilation.SourceFacts{makeFacts("client/src/main/kotlin/a", "A.kt", pkgA)},
			})
			l.kotlinLibraries[label.New("", "client/src/main/kotlin/a", "a").String()] = true
			jr.Imports(c, aRule, rule.EmptyFile("client/src/main/kotlin/a/BUILD.bazel", "client/src/main/kotlin/a"))

			bFile, err := rule.LoadData("client/src/main/kotlin/b/BUILD.bazel", "client/src/main/kotlin/b", []byte(
				`load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")`+"\n"+tc.bRule+"\n",
			))
			if err != nil {
				t.Fatal(err)
			}
			bFile.Rules[0].SetPrivateAttr(providerFactsKey, generatedProviderFacts{
				kind: "kt_jvm_library", sourceSet: productionSourceSet,
				sources: []compilation.SourceFacts{makeFacts("client/src/main/kotlin/b", "B.kt", pkgB)},
			})
			l.kotlinLibraries[label.New("", "client/src/main/kotlin/b", "b").String()] = true
			jr.Imports(c, bFile.Rules[0], bFile)

			dRule := rule.NewRule("kt_jvm_library", "d")
			dRule.SetAttr("srcs", []string{"D.kt"})
			dRule.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
				kind: "kt_jvm_library", sourceSet: productionSourceSet,
				sources: []compilation.SourceFacts{makeFacts("client/src/main/kotlin/d", "D.kt", pkgD)},
			})
			l.kotlinLibraries[label.New("", "client/src/main/kotlin/d", "d").String()] = true
			jr.Imports(c, dRule, rule.EmptyFile("client/src/main/kotlin/d/BUILD.bazel", "client/src/main/kotlin/d"))

			// BDTest references b (which inherits "client" from a) and d (whose only
			// friend consumer is BDTest). Without resolving b's retained friend
			// inheritance before pruning bootstrap names, iteration 0 would see a
			// spurious conflict between b and d and prematurely drop d's bootstrap name.
			bdTest := rule.NewRule("java_test_suite", "BDTest")
			bdTest.SetAttr("srcs", []string{"BDTest.kt"})
			bdTest.SetPrivateAttr(testPackagesKey, []types.PackageName{pkgB, pkgD})
			jr.Imports(c, bdTest, rule.EmptyFile("client/src/test/kotlin/all/BUILD.bazel", "client/src/test/kotlin/all"))

			jr.ensureProviders(c)

			for _, lbl := range []label.Label{
				label.New("", "client/src/main/kotlin/a", "a"),
				label.New("", "client/src/main/kotlin/d", "d"),
			} {
				if gotName, gotEmit := jr.shouldEmitModuleName(lbl); !gotEmit || gotName != "client" {
					t.Fatalf("shouldEmitModuleName(%s) = (%q, %t), want (\"client\", true)", lbl, gotName, gotEmit)
				}
			}
			lblB := label.New("", "client/src/main/kotlin/b", "b")
			if effB, err := jr.effectiveKotlinModuleName(lblB); err != nil || effB != "client" {
				t.Fatalf("effectiveKotlinModuleName(b) = (%q, %v), want (\"client\", nil)", effB, err)
			}
			if effT, err := jr.effectiveKotlinModuleName(label.New("", "client/src/test/kotlin/all", "BDTest")); err != nil || effT != "client" {
				t.Fatalf("effectiveKotlinModuleName(BDTest) = (%q, %v), want (\"client\", nil)", effT, err)
			}
		})
	}
}

func TestComputeKotlinModulesMatchesResolvedDependencyOrder(t *testing.T) {
	c := config.New()
	new(resolve.Configurer).RegisterFlags(nil, "fix", c)
	rootCfg := javaconfig.New(".")
	if err := rootCfg.SetModuleGranularity("scc"); err != nil {
		t.Fatal(err)
	}
	rootCfg.SetSourcesetRoot("client/src/main")
	c.Exts[languageName] = javaconfig.Configs{
		"client/src/main/kotlin/mod": rootCfg,
	}
	l := NewLanguage().(*javaLang)
	jr := l.Resolver

	pkgA := types.NewPackageName("ex.a")
	pkgC := types.NewPackageName("ex.c")
	pkgZ := types.NewPackageName("ex.z")
	clsA := types.NewClassName(pkgA, "A")
	clsZ := types.NewClassName(pkgZ, "Z")

	aFacts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
		Directory: "client/src/main/kotlin/mod", SourceSet: productionSourceSet,
		Files: []string{"client/src/main/kotlin/mod/A.kt"}, PackageName: pkgA,
		DeclaredClasses: []types.ClassName{clsA},
	})
	if err != nil {
		t.Fatal(err)
	}
	zFacts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
		Directory: "client/src/main/kotlin/mod", SourceSet: productionSourceSet,
		Files: []string{"client/src/main/kotlin/mod/Z.kt"}, PackageName: pkgZ,
		DeclaredClasses: []types.ClassName{clsZ},
	})
	if err != nil {
		t.Fatal(err)
	}
	cFacts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
		Directory: "client/src/main/kotlin/mod", SourceSet: productionSourceSet,
		Files: []string{"client/src/main/kotlin/mod/C.kt"}, PackageName: pkgC,
		ImportedClasses: []types.ClassName{clsA},
	})
	if err != nil {
		t.Fatal(err)
	}

	// c has a planned dep on :z and an inferred dep on :a. setManagedLabelAttr
	// sorts deps with sorted_set.LabelLess, placing :a before :z;
	// computeKotlinModules must use the same order so expectedModule latches
	// onto mod-a instead of mod-z, matching populateAssociatesAttr.
	modFile, err := rule.LoadData("client/src/main/kotlin/mod/BUILD.bazel", "client/src/main/kotlin/mod", []byte(`load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
kt_jvm_library(
    name = "a",
    srcs = ["A.kt"],
    module_name = "mod-a",
)
kt_jvm_library(
    name = "z",
    srcs = ["Z.kt"],
    module_name = "mod-z",
)
kt_jvm_library(
    name = "c",
    srcs = ["C.kt"],
)
`))
	if err != nil {
		t.Fatal(err)
	}
	aRule, zRule, cRule := modFile.Rules[0], modFile.Rules[1], modFile.Rules[2]
	aRule.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
		kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{aFacts},
	})
	zRule.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
		kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{zFacts},
	})
	cRule.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
		kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{cFacts},
		plannedDeps: []string{":z"},
	})
	cRule.SetPrivateAttr(providerImportsKey, types.ResolveInput{
		ImportedClasses: sorted_set.NewSortedSetFn([]types.ClassName{clsA}, types.ClassNameLess),
	})
	for _, name := range []string{"a", "z", "c"} {
		l.kotlinLibraries[label.New("", "client/src/main/kotlin/mod", name).String()] = true
	}
	jr.Imports(c, aRule, modFile)
	jr.Imports(c, zRule, modFile)
	jr.Imports(c, cRule, modFile)

	jr.ensureProviders(c)

	lblC := label.New("", "client/src/main/kotlin/mod", "c")
	if eff, err := jr.effectiveKotlinModuleName(lblC); err != nil || eff != "mod-a" {
		t.Fatalf("effectiveKotlinModuleName(c) = (%q, %v), want (\"mod-a\", nil)", eff, err)
	}

	genC := rule.NewRule("kt_jvm_library", "c")
	genC.SetAttr("srcs", []string{"C.kt"})
	genC.SetAttr("deps", []string{":a", ":z"})
	jr.populateAssociatesAttr(c, nil, types.ResolveInput{}, genC, false, lblC)
	if got, want := genC.AttrStrings("associates"), []string{":a"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("populateAssociatesAttr(c) associates = %v, want %v", got, want)
	}
}

func TestComputeKotlinModulesAppliesRetainedOwnerPreferencesDuringFriendInference(t *testing.T) {
	c := config.New()
	new(resolve.Configurer).RegisterFlags(nil, "fix", c)
	rootCfg := javaconfig.New(".")
	clientMainCfg := rootCfg.NewChild()
	clientMainCfg.SetSourcesetRoot("client/src/main")
	clientTestCfg := rootCfg.NewChild()
	clientTestCfg.SetSourcesetRoot("client/src/test")
	c.Exts[languageName] = javaconfig.Configs{
		"client":                   rootCfg,
		"client/src/main/kotlin/a": clientMainCfg,
		"client/src/main/kotlin/b": clientMainCfg,
		"client/src/test/kotlin/a": clientTestCfg,
	}
	l := NewLanguage().(*javaLang)
	jr := l.Resolver

	clientExport, err := rule.LoadData("client/BUILD.bazel", "client", []byte(`load("@rules_jvm_external//:defs.bzl", "java_export")
java_export(name = "client", maven_coordinates = "com.example:client:1.0")
`))
	if err != nil {
		t.Fatal(err)
	}
	jr.Imports(c, clientExport.Rules[0], clientExport)

	pkgShared := types.NewPackageName("ex.shared")
	clsShared := types.NewClassName(pkgShared, "Shared")

	aFacts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
		Directory: "client/src/main/kotlin/a", SourceSet: productionSourceSet,
		Files: []string{"client/src/main/kotlin/a/Shared.kt"}, PackageName: pkgShared,
		DeclaredClasses: []types.ClassName{clsShared}, HasInternalDeclarations: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	bFacts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
		Directory: "client/src/main/kotlin/b", SourceSet: productionSourceSet,
		Files: []string{"client/src/main/kotlin/b/Shared.kt"}, PackageName: pkgShared,
		DeclaredClasses: []types.ClassName{clsShared}, HasInternalDeclarations: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	tFacts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
		Directory: "client/src/test/kotlin/a", SourceSet: testSourceSet,
		Files: []string{"client/src/test/kotlin/a/TTest.kt"}, PackageName: pkgShared,
		ImportedClasses: []types.ClassName{clsShared},
	})
	if err != nil {
		t.Fatal(err)
	}

	aRule := rule.NewRule("kt_jvm_library", "a")
	aRule.SetAttr("srcs", []string{"Shared.kt"})
	aRule.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
		kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{aFacts},
	})
	l.kotlinLibraries[label.New("", "client/src/main/kotlin/a", "a").String()] = true
	jr.Imports(c, aRule, rule.EmptyFile("client/src/main/kotlin/a/BUILD.bazel", "client/src/main/kotlin/a"))

	bFile, err := rule.LoadData("client/src/main/kotlin/b/BUILD.bazel", "client/src/main/kotlin/b", []byte(`load("@rules_jvm_external//:defs.bzl", "java_export")
load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
java_export(name = "b_export", maven_coordinates = "com.example:other:1.0")
kt_jvm_library(name = "b", srcs = ["Shared.kt"])
`))
	if err != nil {
		t.Fatal(err)
	}
	bFile.Rules[1].SetPrivateAttr(providerFactsKey, generatedProviderFacts{
		kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{bFacts},
	})
	l.kotlinLibraries[label.New("", "client/src/main/kotlin/b", "b").String()] = true
	jr.Imports(c, bFile.Rules[0], bFile)
	jr.Imports(c, bFile.Rules[1], bFile)

	// Non-provider Kotlin test rule (kt_jvm_test) with an ambiguous import
	// ex.shared.Shared across two same-sourceset libraries (a under //client:client
	// and b under //client/src/main/kotlin/b:b_export), disambiguated by its
	// retained publication dependency on //client:client.
	tFile, err := rule.LoadData("client/src/test/kotlin/a/BUILD.bazel", "client/src/test/kotlin/a", []byte(`load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_test")
kt_jvm_test(
    name = "t",
    srcs = ["TTest.kt"],
    deps = ["//client:client"],
)
`))
	if err != nil {
		t.Fatal(err)
	}
	tRule := tFile.Rules[0]
	tRule.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
		kind: "kt_jvm_test", sourceSet: testSourceSet, sources: []compilation.SourceFacts{tFacts},
	})
	tRule.SetPrivateAttr(providerImportsKey, types.ResolveInput{
		ImportedClasses: sorted_set.NewSortedSetFn([]types.ClassName{clsShared}, types.ClassNameLess),
		PackageNames:    sorted_set.NewSortedSetFn([]types.PackageName{pkgShared}, types.PackageNameLess),
	})
	jr.Imports(c, tRule, tFile)

	jr.ensureProviders(c)

	lblA := label.New("", "client/src/main/kotlin/a", "a")
	if gotName, gotEmit := jr.shouldEmitModuleName(lblA); !gotEmit || gotName != "client" {
		t.Fatalf("shouldEmitModuleName(a) = (%q, %t), want (\"client\", true)", gotName, gotEmit)
	}
	lblB := label.New("", "client/src/main/kotlin/b", "b")
	if gotName, gotEmit := jr.shouldEmitModuleName(lblB); gotEmit {
		t.Fatalf("shouldEmitModuleName(b) = (%q, %t), want (\"\", false)", gotName, gotEmit)
	}
	lblT := label.New("", "client/src/test/kotlin/a", "t")
	if effT, err := jr.effectiveKotlinModuleName(lblT); err != nil || effT != "client" {
		t.Fatalf("effectiveKotlinModuleName(t) = (%q, %v), want (\"client\", nil)", effT, err)
	}
}

func TestComputeKotlinModulesConvergesBeyond32TargetChain(t *testing.T) {
	c := config.New()
	new(resolve.Configurer).RegisterFlags(nil, "fix", c)
	rootCfg := javaconfig.New(".")
	rootCfg.SetKotlinModuleName("root-mod")
	c.Exts[languageName] = javaconfig.Configs{
		"chain": rootCfg,
	}
	l := NewLanguage().(*javaLang)
	jr := l.Resolver

	// Build a 35-target chain where p00 has explicit module_name="root-mod" and
	// p01..p34 keep an empty module_name attribute so they cannot emit "root-mod"
	// directly and start with their default module names. Each p_i imports only
	// p_{i-1} and requires expectedModule="root-mod", so friend adoption can only
	// advance one hop per fixed-point iteration, requiring >32 iterations.
	const chainLen = 35
	var buildSrc strings.Builder
	for i := range chainLen {
		name := fmt.Sprintf("p%02d", i)
		if i == 0 {
			fmt.Fprintf(&buildSrc, "kt_jvm_library(\n    name = %q,\n    srcs = [%q],\n    module_name = \"root-mod\",\n)\n", name, fmt.Sprintf("P%02d.kt", i))
		} else {
			fmt.Fprintf(&buildSrc, "kt_jvm_library(\n    name = %q,\n    srcs = [%q],\n    module_name = \"\",  # keep\n)\n", name, fmt.Sprintf("P%02d.kt", i))
		}
	}
	f, err := rule.LoadData("chain/BUILD.bazel", "chain", []byte(buildSrc.String()))
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range f.Rules {
		name := fmt.Sprintf("p%02d", i)
		pkg := types.NewPackageName(fmt.Sprintf("ex.p%02d", i))
		cls := types.NewClassName(pkg, fmt.Sprintf("P%02d", i))
		var imported []types.ClassName
		if i > 0 {
			prevPkg := types.NewPackageName(fmt.Sprintf("ex.p%02d", i-1))
			imported = []types.ClassName{types.NewClassName(prevPkg, fmt.Sprintf("P%02d", i-1))}
		}
		facts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
			Directory: "chain", SourceSet: productionSourceSet,
			Files:           []string{fmt.Sprintf("chain/P%02d.kt", i)},
			PackageName:     pkg,
			DeclaredClasses: []types.ClassName{cls},
			ImportedClasses: imported,
		})
		if err != nil {
			t.Fatal(err)
		}
		r.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
			kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{facts},
		})
		r.SetPrivateAttr(providerImportsKey, types.ResolveInput{
			ImportedClasses: sorted_set.NewSortedSetFn(imported, types.ClassNameLess),
		})
		l.kotlinLibraries[label.New("", "chain", name).String()] = true
		jr.Imports(c, r, f)
	}

	jr.ensureProviders(c)

	if jr.providersFailed || l.hasHadErrors {
		t.Fatalf("ensureProviders failed on 35-target chain (providersFailed=%t, hasHadErrors=%t)", jr.providersFailed, l.hasHadErrors)
	}
	if jr.kotlinModuleIterations <= 32 {
		t.Fatalf("computeKotlinModules converged in %d iterations, want > 32", jr.kotlinModuleIterations)
	}
	last := label.New("", "chain", fmt.Sprintf("p%02d", chainLen-1))
	if eff, err := jr.effectiveKotlinModuleName(last); err != nil || eff != "root-mod" {
		t.Fatalf("effectiveKotlinModuleName(%s) = (%q, %v), want (\"root-mod\", nil)", last, eff, err)
	}
}

func TestComputeKotlinModulesReprojectsProductionDepsAfterGraphPublication(t *testing.T) {
	c := config.New()
	new(resolve.Configurer).RegisterFlags(nil, "fix", c)
	rootCfg := javaconfig.New(".")
	rootCfg.SetResolveToJavaExports(true)
	if err := rootCfg.SetModuleGranularity("scc"); err != nil {
		t.Fatal(err)
	}
	mainCfg := rootCfg.NewChild()
	mainCfg.SetSourcesetRoot("app/src/main")
	c.Exts[languageName] = javaconfig.Configs{
		"pub": rootCfg,
		"a":   mainCfg,
		"b":   mainCfg,
		"c":   mainCfg,
	}
	l := NewLanguage().(*javaLang)
	jr := l.Resolver

	pkgA := types.NewPackageName("ex.a")
	pkgB := types.NewPackageName("ex.b")
	pkgC := types.NewPackageName("ex.c")
	clsA := types.NewClassName(pkgA, "A")
	clsB := types.NewClassName(pkgB, "B")
	clsC := types.NewClassName(pkgC, "C")

	aFacts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
		Directory: "a", SourceSet: productionSourceSet,
		Files: []string{"a/A.kt"}, PackageName: pkgA, DeclaredClasses: []types.ClassName{clsA},
	})
	if err != nil {
		t.Fatal(err)
	}
	bFacts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
		Directory: "b", SourceSet: productionSourceSet,
		Files: []string{"b/B.kt"}, PackageName: pkgB, DeclaredClasses: []types.ClassName{clsB},
		ImportedClasses: []types.ClassName{clsA},
	})
	if err != nil {
		t.Fatal(err)
	}
	cFacts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
		Directory: "c", SourceSet: productionSourceSet,
		Files: []string{"c/C.kt"}, PackageName: pkgC, DeclaredClasses: []types.ClassName{clsC},
		ImportedClasses: []types.ClassName{clsA},
	})
	if err != nil {
		t.Fatal(err)
	}

	pubFile, err := rule.LoadData("pub/BUILD.bazel", "pub", []byte(`load("@rules_jvm_external//:defs.bzl", "java_export")
java_export(
    name = "pub",
    maven_coordinates = "com.example:pub:1.0",
    exports = ["//b:b"],
)
`))
	if err != nil {
		t.Fatal(err)
	}
	jr.Imports(c, pubFile.Rules[0], pubFile)

	aRule := rule.NewRule("kt_jvm_library", "a")
	aRule.SetAttr("srcs", []string{"A.kt"})
	aRule.SetAttr("module_name", "a-explicit")
	aRule.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
		kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{aFacts},
	})
	l.kotlinLibraries[label.New("", "a", "a").String()] = true
	jr.Imports(c, aRule, rule.EmptyFile("a/BUILD.bazel", "a"))

	bRule := rule.NewRule("kt_jvm_library", "b")
	bRule.SetAttr("srcs", []string{"B.kt"})
	bRule.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
		kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{bFacts},
	})
	l.kotlinLibraries[label.New("", "b", "b").String()] = true
	jr.Imports(c, bRule, rule.EmptyFile("b/BUILD.bazel", "b"))

	cRule := rule.NewRule("kt_jvm_library", "c")
	cRule.SetAttr("srcs", []string{"C.kt"})
	cRule.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
		kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{cFacts},
	})
	l.kotlinLibraries[label.New("", "c", "c").String()] = true
	jr.Imports(c, cRule, rule.EmptyFile("c/BUILD.bazel", "c"))

	jr.ensureProviders(c)

	cLbl := label.New("", "c", "c")
	aLbl := label.New("", "a", "a")
	if !reflect.DeepEqual(jr.inferredProviderDependencies[cLbl], []label.Label{aLbl}) {
		t.Fatalf("pre-publication inferredProviderDependencies[c] = %v, want [%s]", jr.inferredProviderDependencies[cLbl], aLbl)
	}
	// After graph publication, //a:a is transitively bundled into //pub:pub, so
	// //c:c projects its dependency on //a:a to //pub:pub and must not treat //a:a
	// as a same-module Kotlin friend.
	eff, err := jr.effectiveKotlinModuleName(cLbl)
	if err != nil {
		t.Fatalf("effectiveKotlinModuleName(c) error = %v", err)
	}
	if eff == "a-explicit" {
		t.Fatalf("effectiveKotlinModuleName(c) = %q, must not inherit bundled //a:a module name after re-projection", eff)
	}
}

func TestKotlinTestPlannedDepsOutrankRetainedPreferences(t *testing.T) {
	c := config.New()
	new(resolve.Configurer).RegisterFlags(nil, "fix", c)
	rootCfg := javaconfig.New(".")
	c.Exts[languageName] = javaconfig.Configs{
		"planned":  rootCfg,
		"retained": rootCfg,
		"testpkg":  rootCfg,
	}
	l := NewLanguage().(*javaLang)
	jr := l.Resolver

	pkg := types.NewPackageName("ex.dup")
	cls := types.NewClassName(pkg, "Dup")
	testPkg := types.NewPackageName("ex.test")
	testCls := types.NewClassName(testPkg, "DupTest")

	plannedLbl := label.New("", "planned", "planned")
	retainedLbl := label.New("", "retained", "retained")

	ix := resolve.NewRuleIndex(func(*rule.Rule, string) resolve.Resolver { return jr })
	for _, entry := range []struct {
		dir, name string
	}{{"planned", "planned"}, {"retained", "retained"}} {
		facts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
			Directory: entry.dir, SourceSet: productionSourceSet,
			Files: []string{entry.dir + "/Dup.kt"}, PackageName: pkg, DeclaredClasses: []types.ClassName{cls},
		})
		if err != nil {
			t.Fatal(err)
		}
		r := rule.NewRule("kt_jvm_library", entry.name)
		r.SetAttr("srcs", []string{"Dup.kt"})
		r.SetPrivateAttr(packagesKey, []types.ResolvableJavaPackage{*types.NewResolvableJavaPackage(pkg, false, false)})
		r.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
			kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{facts},
		})
		l.kotlinLibraries[label.New("", entry.dir, entry.name).String()] = true
		f := rule.EmptyFile(entry.dir+"/BUILD.bazel", entry.dir)
		r.Insert(f)
		ix.AddRule(c, r, f)
	}

	testFacts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
		Directory: "testpkg", SourceSet: testSourceSet,
		Files: []string{"testpkg/DupTest.kt"}, PackageName: testPkg,
		DeclaredClasses: []types.ClassName{testCls},
		ImportedClasses: []types.ClassName{cls},
	})
	if err != nil {
		t.Fatal(err)
	}
	testInput := types.ResolveInput{
		PackageNames:         sorted_set.NewSortedSetFn([]types.PackageName{testPkg}, types.PackageNameLess),
		ImportedPackageNames: sorted_set.NewSortedSetFn([]types.PackageName{pkg}, types.PackageNameLess),
		ImportedClasses:      sorted_set.NewSortedSetFn([]types.ClassName{cls}, types.ClassNameLess),
	}

	// Simulate PreResolve: existing kt_jvm_test retains stale //retained:retained in
	// deps, while generated providerFactsKey carries the planned compiler edge //planned:planned.
	oldTest := rule.NewRule("kt_jvm_test", "DupTest")
	oldTest.SetAttr("srcs", []string{"DupTest.kt"})
	oldTest.SetAttr("deps", []string{retainedLbl.String()})
	oldTest.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
		kind:        "kt_jvm_test",
		sourceSet:   testSourceSet,
		sources:     []compilation.SourceFacts{testFacts},
		plannedDeps: []string{plannedLbl.String()},
	})
	oldTest.SetPrivateAttr(providerImportsKey, testInput)
	testFile := rule.EmptyFile("testpkg/BUILD.bazel", "testpkg")
	oldTest.Insert(testFile)
	ix.AddRule(c, oldTest, testFile)
	ix.Finish()

	jr.ensureProviders(c)

	testLbl := label.New("", "testpkg", "DupTest")
	consumer, ok := jr.kotlinConsumers[testLbl]
	if !ok {
		t.Fatal("expected kt_jvm_test to be indexed in kotlinConsumers")
	}
	if !reflect.DeepEqual(consumer.facts.plannedDeps, []string{plannedLbl.String()}) {
		t.Fatalf("kotlinConsumers[DupTest].facts.plannedDeps = %v, want [%s]", consumer.facts.plannedDeps, plannedLbl)
	}

	genTest := rule.NewRule("kt_jvm_test", "DupTest")
	genTest.SetAttr("srcs", []string{"DupTest.kt"})
	genTest.SetAttr("deps", []string{plannedLbl.String()})
	preferences := jr.providerLabelPreferences(genTest, "deps", c.RepoName, testLbl)
	selected, err := jr.selectProviderImport(c, rootCfg, cls, ix, testLbl, true, false, preferences)
	if err != nil {
		t.Fatalf("selectProviderImport() error = %v", err)
	}
	if selected.Owner.Label != plannedLbl {
		t.Fatalf("selectProviderImport() owner = %s, want planned %s (not retained %s)", selected.Owner.Label, plannedLbl, retainedLbl)
	}
}

func TestNativeCompilerContractCachesLoadTablePerBuildFile(t *testing.T) {
	c := config.New()
	c.KindMap = map[string]config.MappedKind{
		"java_export": {
			FromKind: "java_export",
			KindName: "java_export",
			KindLoad: "@rules_jvm_external//:defs.bzl",
		},
	}
	l := NewLanguage().(*javaLang)
	jr := l.Resolver

	f, err := rule.LoadData("mod/BUILD.bazel", "mod", []byte(`load("@rules_jvm_external//:kt_defs.bzl", "kt_jvm_export")
kt_jvm_export(name = "first")
kt_jvm_export(name = "second")
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range f.Rules {
		r.SetKind("java_export")
		r.SetPrivateAttr(providerFactsKey, generatedProviderFacts{kind: "java_export"})
		rec := providerRule{
			rule:   r,
			file:   f,
			config: c,
			facts:  generatedProviderFacts{kind: "java_export"},
		}
		if !jr.nativeCompilerContract(rec, "java_export") {
			t.Fatalf("nativeCompilerContract(%s, java_export) = false, want true", r.Name())
		}
	}
	if len(jr.loadFixerTables) != 1 {
		t.Fatalf("len(jr.loadFixerTables) = %d, want 1 cached table for mod/BUILD.bazel", len(jr.loadFixerTables))
	}
}

func TestSubtreeExportEdgesWithAmbiguousImportAndPreferencesDoesNotPanic(t *testing.T) {
	c := config.New()
	new(resolve.Configurer).RegisterFlags(nil, "fix", c)
	rootCfg := javaconfig.New(".")
	rootCfg.SetResolveToJavaExports(true)
	c.Exts[languageName] = javaconfig.Configs{
		"pub":          rootCfg,
		"pub/consumer": rootCfg,
		"dup/one":      rootCfg,
		"dup/two":      rootCfg,
	}
	l := NewLanguage().(*javaLang)
	jr := l.Resolver

	pubFile, err := rule.LoadData("pub/BUILD.bazel", "pub", []byte(`load("@rules_jvm_external//:defs.bzl", "java_export")
java_export(
    name = "pub",
    maven_coordinates = "com.example:pub:1.0",
)
`))
	if err != nil {
		t.Fatal(err)
	}
	jr.Imports(c, pubFile.Rules[0], pubFile)

	dupPkg := types.NewPackageName("ex.dup")
	dupCls := types.NewClassName(dupPkg, "Dup")
	for _, dir := range []string{"dup/one", "dup/two"} {
		name := filepath.Base(dir)
		facts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
			Directory: dir, SourceSet: productionSourceSet,
			Files: []string{dir + "/Dup.kt"}, PackageName: dupPkg, DeclaredClasses: []types.ClassName{dupCls},
		})
		if err != nil {
			t.Fatal(err)
		}
		r := rule.NewRule("kt_jvm_library", name)
		r.SetAttr("srcs", []string{"Dup.kt"})
		r.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
			kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{facts},
		})
		jr.Imports(c, r, rule.EmptyFile(dir+"/BUILD.bazel", dir))
	}

	consumerPkg := types.NewPackageName("ex.consumer")
	consumerCls := types.NewClassName(consumerPkg, "Consumer")
	consumerFacts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
		Directory: "pub/consumer", SourceSet: productionSourceSet,
		Files: []string{"pub/consumer/Consumer.kt"}, PackageName: consumerPkg,
		DeclaredClasses: []types.ClassName{consumerCls},
		ImportedClasses: []types.ClassName{dupCls},
	})
	if err != nil {
		t.Fatal(err)
	}
	consumerRule := rule.NewRule("kt_jvm_library", "consumer")
	consumerRule.SetAttr("srcs", []string{"Consumer.kt"})
	consumerRule.SetAttr("deps", []string{"//dup/one:one"})
	consumerRule.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
		kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{consumerFacts},
	})
	jr.Imports(c, consumerRule, rule.EmptyFile("pub/consumer/BUILD.bazel", "pub/consumer"))

	jr.ensureProviders(c)

	if jr.providersFailed || jr.components == nil {
		t.Fatalf("ensureProviders failed (providersFailed=%t, components=%v)", jr.providersFailed, jr.components)
	}
	if owner, found := jr.components.BoundaryForMember(label.New("", "pub/consumer", "consumer")); !found || owner != label.New("", "pub", "pub") {
		t.Fatalf("BoundaryForMember(consumer) = (%s, %t), want (//pub:pub, true)", owner, found)
	}
}

func TestComputeKotlinModulesPrunesPublicationCoveredPlannedDeps(t *testing.T) {
	c := config.New()
	new(resolve.Configurer).RegisterFlags(nil, "fix", c)
	rootCfg := javaconfig.New(".")
	rootCfg.SetResolveToJavaExports(true)
	if err := rootCfg.SetModuleGranularity("scc"); err != nil {
		t.Fatal(err)
	}
	mainCfg := rootCfg.NewChild()
	mainCfg.SetSourcesetRoot("app/src/main")
	c.Exts[languageName] = javaconfig.Configs{
		"pub":        rootCfg,
		"pub/member": mainCfg,
		"consumer":   mainCfg,
	}
	l := NewLanguage().(*javaLang)
	jr := l.Resolver

	pubFile, err := rule.LoadData("pub/BUILD.bazel", "pub", []byte(`load("@rules_jvm_external//:defs.bzl", "java_export")
java_export(
    name = "pub",
    maven_coordinates = "com.example:pub:1.0",
)
`))
	if err != nil {
		t.Fatal(err)
	}
	jr.Imports(c, pubFile.Rules[0], pubFile)

	memberPkg := types.NewPackageName("ex.member")
	memberCls := types.NewClassName(memberPkg, "Member")
	memberFacts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
		Directory: "pub/member", SourceSet: productionSourceSet,
		Files: []string{"pub/member/Member.kt"}, PackageName: memberPkg, DeclaredClasses: []types.ClassName{memberCls},
	})
	if err != nil {
		t.Fatal(err)
	}
	memberRule := rule.NewRule("kt_jvm_library", "member")
	memberRule.SetAttr("srcs", []string{"Member.kt"})
	memberRule.SetAttr("module_name", "pub-mod")
	memberRule.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
		kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{memberFacts},
	})
	memberLbl := label.New("", "pub/member", "member")
	l.kotlinLibraries[memberLbl.String()] = true
	jr.Imports(c, memberRule, rule.EmptyFile("pub/member/BUILD.bazel", "pub/member"))

	consumerPkg := types.NewPackageName("ex.consumer")
	consumerCls := types.NewClassName(consumerPkg, "Consumer")
	consumerFacts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
		Directory: "consumer", SourceSet: productionSourceSet,
		Files: []string{"consumer/Consumer.kt"}, PackageName: consumerPkg,
		DeclaredClasses: []types.ClassName{consumerCls},
		ImportedClasses: []types.ClassName{memberCls},
	})
	if err != nil {
		t.Fatal(err)
	}
	consumerRule := rule.NewRule("kt_jvm_library", "consumer")
	consumerRule.SetAttr("srcs", []string{"Consumer.kt"})
	consumerRule.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
		kind:        "kt_jvm_library",
		sourceSet:   productionSourceSet,
		sources:     []compilation.SourceFacts{consumerFacts},
		plannedDeps: []string{memberLbl.String()},
	})
	consumerRule.SetPrivateAttr(providerImportsKey, types.ResolveInput{
		ImportedClasses: sorted_set.NewSortedSetFn([]types.ClassName{memberCls}, types.ClassNameLess),
	})
	consumerLbl := label.New("", "consumer", "consumer")
	l.kotlinLibraries[consumerLbl.String()] = true
	jr.Imports(c, consumerRule, rule.EmptyFile("consumer/BUILD.bazel", "consumer"))

	jr.ensureProviders(c)

	// Production consumer projects ex.member.Member to //pub:pub and prunes the
	// covered plannedDep //pub/member:member before populateAssociatesAttr, so
	// computeKotlinModules must not adopt //pub/member:member's module name.
	eff, err := jr.effectiveKotlinModuleName(consumerLbl)
	if err != nil {
		t.Fatalf("effectiveKotlinModuleName(consumer) error = %v", err)
	}
	if eff == "pub-mod" {
		t.Fatalf("effectiveKotlinModuleName(consumer) = %q, must not inherit pruned plannedDep's module name", eff)
	}
}

func TestComputeKotlinModulesPreservesGeneratedModuleNameOnOutOfScopeLibraries(t *testing.T) {
	c := config.New()
	new(resolve.Configurer).RegisterFlags(nil, "fix", c)
	rootCfg := javaconfig.New(".")
	mainCfg := rootCfg.NewChild()
	mainCfg.SetSourcesetRoot("client/src/main")
	testCfg := rootCfg.NewChild()
	testCfg.SetSourcesetRoot("client/src/test")
	c.Exts[languageName] = javaconfig.Configs{
		"client":                     rootCfg,
		"client/src/main/kotlin/a":   mainCfg,
		"client/src/main/kotlin/b":   mainCfg,
		"client/src/test/kotlin/app": testCfg,
	}
	l := NewLanguage().(*javaLang)
	jr := l.Resolver

	// Simulate a scoped Gazelle run on client/src/test: the main libraries are
	// indexed out of scope (no providerFactsKey / providerImportsKey) and already
	// carry generated module_name attributes on disk that this run will not rewrite.
	for _, sub := range []string{"a", "b"} {
		pkgDir := "client/src/main/kotlin/" + sub
		f, err := rule.LoadData(pkgDir+"/BUILD.bazel", pkgDir, []byte(fmt.Sprintf(`load("@rules_kotlin//kotlin:jvm.bzl", "kt_jvm_library")
kt_jvm_library(
    name = %q,
    srcs = [%q],
    module_name = "client",  # gazelle:generated module_name
)
`, sub, strings.ToUpper(sub)+".kt")))
		if err != nil {
			t.Fatal(err)
		}
		l.kotlinLibraries[label.New("", pkgDir, sub).String()] = true
		jr.Imports(c, f.Rules[0], f)
	}

	jr.ensureProviders(c)

	for _, sub := range []string{"a", "b"} {
		lbl := label.New("", "client/src/main/kotlin/"+sub, sub)
		eff, err := jr.effectiveKotlinModuleName(lbl)
		if err != nil {
			t.Fatalf("effectiveKotlinModuleName(%s) error = %v", lbl, err)
		}
		if eff != "client" {
			t.Fatalf("effectiveKotlinModuleName(%s) = %q, want preserved generated \"client\"", lbl, eff)
		}
	}
}

func TestComputeKotlinModulesFailsOnNonConvergence(t *testing.T) {
	c := config.New()
	rootCfg := javaconfig.New(".")
	mainCfg := rootCfg.NewChild()
	mainCfg.SetSourcesetRoot("client/src/main")
	testCfg := rootCfg.NewChild()
	testCfg.SetSourcesetRoot("client/src/test")
	c.Exts[languageName] = javaconfig.Configs{
		"client":                     rootCfg,
		"client/src/main/kotlin/a":   mainCfg,
		"client/src/main/kotlin/b":   mainCfg,
		"client/src/test/kotlin/all": testCfg,
	}
	l := NewLanguage().(*javaLang)
	jr := l.Resolver

	exportFile, err := rule.LoadData("client/BUILD.bazel", "client", []byte(`load("@rules_jvm_external//:defs.bzl", "java_export")
java_export(name = "client", maven_coordinates = "com.example:client:1.0")
`))
	if err != nil {
		t.Fatal(err)
	}
	jr.Imports(c, exportFile.Rules[0], exportFile)

	pkgA := types.NewPackageName("ex.a")
	pkgB := types.NewPackageName("ex.b")
	lblB := label.New("", "client/src/main/kotlin/b", "b")

	aFacts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
		Directory: "client/src/main/kotlin/a", SourceSet: productionSourceSet,
		Files: []string{"client/src/main/kotlin/a/A.kt"}, PackageName: pkgA,
	})
	if err != nil {
		t.Fatal(err)
	}
	bFacts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
		Directory: "client/src/main/kotlin/b", SourceSet: productionSourceSet,
		Files: []string{"client/src/main/kotlin/b/B.kt"}, PackageName: pkgB,
		HasInternalDeclarations: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Construct a 2-cycle oscillation:
	// - a has explicit module_name equal to b's default module name.
	// - b belongs to shared export "client", so it uses "client" when it has a
	//   friend consumer and falls back to defaultKotlinModuleName(b) otherwise.
	// - TTest sees both a and b: when b uses "client", TTest hits a conflict and
	//   drops both friends; when b falls back to defaultKotlinModuleName(b), TTest
	//   agrees and adds b as a friend again.
	aRule := rule.NewRule("kt_jvm_library", "a")
	aRule.SetAttr("srcs", []string{"A.kt"})
	aRule.SetAttr("module_name", defaultKotlinModuleName(lblB))
	aRule.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
		kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{aFacts},
	})
	l.kotlinLibraries[label.New("", "client/src/main/kotlin/a", "a").String()] = true
	jr.Imports(c, aRule, rule.EmptyFile("client/src/main/kotlin/a/BUILD.bazel", "client/src/main/kotlin/a"))

	bRule := rule.NewRule("kt_jvm_library", "b")
	bRule.SetAttr("srcs", []string{"B.kt"})
	bRule.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
		kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{bFacts},
	})
	l.kotlinLibraries[lblB.String()] = true
	jr.Imports(c, bRule, rule.EmptyFile("client/src/main/kotlin/b/BUILD.bazel", "client/src/main/kotlin/b"))

	tRule := rule.NewRule("java_test_suite", "TTest")
	tRule.SetAttr("srcs", []string{"TTest.kt"})
	tRule.SetPrivateAttr(testPackagesKey, []types.PackageName{pkgA, pkgB})
	jr.Imports(c, tRule, rule.EmptyFile("client/src/test/kotlin/all/BUILD.bazel", "client/src/test/kotlin/all"))

	// Add enough unrelated targets that exhausting maxIterations would take >50
	// passes; oscillation detection must abort on the first repeated state.
	configs := c.Exts[languageName].(javaconfig.Configs)
	for i := range 50 {
		pkg := fmt.Sprintf("unrelated/p%02d", i)
		configs[pkg] = rootCfg
		uFacts, err := compilation.NewSourceFacts(compilation.SourceFactsInput{
			Directory: pkg, SourceSet: productionSourceSet,
			Files: []string{pkg + "/U.kt"}, PackageName: types.NewPackageName(fmt.Sprintf("unrelated.p%02d", i)),
		})
		if err != nil {
			t.Fatal(err)
		}
		uRule := rule.NewRule("kt_jvm_library", fmt.Sprintf("u%02d", i))
		uRule.SetAttr("srcs", []string{"U.kt"})
		uRule.SetPrivateAttr(providerFactsKey, generatedProviderFacts{
			kind: "kt_jvm_library", sourceSet: productionSourceSet, sources: []compilation.SourceFacts{uFacts},
		})
		l.kotlinLibraries[label.New("", pkg, uRule.Name()).String()] = true
		jr.Imports(c, uRule, rule.EmptyFile(pkg+"/BUILD.bazel", pkg))
	}

	// Verify computeKotlinModules directly reports oscillation immediately rather
	// than running all len(allLabels)+2 iterations.
	jr.ensureProviders(c)

	if !jr.providersFailed || !l.hasHadErrors {
		t.Fatalf("expected non-convergence error (providersFailed=%t, hasHadErrors=%t)", jr.providersFailed, l.hasHadErrors)
	}
	if jr.kotlinModules != nil {
		t.Fatalf("expected unconverged kotlinModules not to be published, got %v", jr.kotlinModules)
	}
	var providerLabels []label.Label
	for lbl := range jr.providerRules {
		providerLabels = append(providerLabels, lbl)
	}
	_, cycleErr := jr.computeKotlinModules(c, providerLabels)
	if cycleErr == nil || !strings.Contains(cycleErr.Error(), "oscillated between iterations") {
		t.Fatalf("computeKotlinModules() error = %v, want oscillation error before retry bound", cycleErr)
	}
}
