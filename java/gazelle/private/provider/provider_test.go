package provider

import (
	"reflect"
	"strings"
	"testing"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/compilation"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/bazelbuild/bazel-gazelle/label"
)

func TestRegistryRetainsEveryExactOwnerInLabelOrder(t *testing.T) {
	shared := types.NewPackageName("example")
	outer := types.NewClassName(shared, "Outer")
	nested := parseClass(t, "example.Outer.Inner")
	api := parseClass(t, "external.Api")
	for count, name := range []string{"zero", "one", "multiple"} {
		t.Run(name+" owners", func(t *testing.T) {
			var records []Provider
			for _, name := range []string{"z", "a"}[:count] {
				input := providerInput(name)
				input.Packages = []types.PackageName{shared, shared}
				input.TopLevelClasses = []types.ClassName{outer, outer}
				input.NestedClasses = []types.ClassName{nested, nested}
				input.PublicAPIClasses = []types.ClassName{api}
				records = append(records, newProvider(t, input))
			}
			registry := newRegistry(t, records...)
			var want []string
			if count == 1 {
				want = []string{"//lib:z"}
			} else if count == 2 {
				want = []string{"//lib:a", "//lib:z"}
			}
			assertLabels(t, registry.Providers(), want...)
			assertLabels(t, registry.ProvidersForPackage(shared), want...)
			assertLabels(t, registry.ProvidersForClass(outer), want...)
			assertLabels(t, registry.ProvidersForClass(nested), want...)
			assertLabels(t, registry.ProvidersForClass(api))
			assertLabels(t, registry.ProvidersForClass(parseClass(t, "example.Outer.Missing")))
			assertLabels(t, registry.ProvidersForPackage(types.NewPackageName("example.child")))
			if _, found := registry.Provider(label.New("", "missing", "lib")); found {
				t.Fatal("Provider found an absent label")
			}
		})
	}
}

func TestRegistryIndexesEachOwnerOnceAcrossClassCollections(t *testing.T) {
	top := types.NewClassName(types.NewPackageName("example.Outer"), "Inner")
	nested := parseClass(t, "example.Outer.Inner")
	input := providerInput("z")
	input.TopLevelClasses = []types.ClassName{top}
	input.NestedClasses = []types.ClassName{nested}
	record := newProvider(t, input)
	registry := newRegistry(t, record)
	assertLabels(t, registry.ProvidersForClass(top), "//lib:z")
	assertLabels(t, registry.ProvidersForClass(nested), "//lib:z")

	other := providerInput("a")
	other.NestedClasses = []types.ClassName{nested}
	registry = newRegistry(t, record, newProvider(t, other))
	assertLabels(t, registry.ProvidersForClass(top), "//lib:a", "//lib:z")
	assertLabels(t, registry.ProvidersForClass(nested), "//lib:a", "//lib:z")
}

func TestRegistryRetainsNamedSourceSetsAndIndependentKotlinFacts(t *testing.T) {
	compiler := providerInput("compiler")
	compiler.Kind = "kt_jvm_library"
	compiler.SourceSet = "testFixtures"
	compiler.DirectKotlinCompilation = true
	compiler.HasInternalDeclarations = true
	compiler.KotlinIdentity = "fixture-module"
	compiler.ComponentID = "fixtures"
	compiler.TopLevelClasses = []types.ClassName{parseClass(t, "example.Fixture")}
	wrapper := providerInput("wrapper")
	wrapper.Kind = "kt_jvm_library"
	wrapper.SourceSet = "integrationTest"
	wrapper.Provenance = Generated
	wrapper.ComponentID = "integration"
	// An unregistered embed can refer to a provider outside this snapshot.
	wrapper.Embeds = []label.Label{compiler.Label, label.New("dependency", "", "lib"), compiler.Label}
	registry := newRegistry(t, newProvider(t, wrapper), newProvider(t, compiler))
	got, _ := registry.Provider(compiler.Label)
	if got.Kind() != compiler.Kind || got.SourceSet() != "testFixtures" || !got.DirectKotlinCompilation() || !got.HasInternalDeclarations() || got.KotlinIdentity() != "fixture-module" || got.ComponentID() != "fixtures" {
		t.Fatalf("compiler facts changed: %+v", got)
	}
	got, _ = registry.Provider(wrapper.Label)
	if got.Kind() != wrapper.Kind || got.SourceSet() != "integrationTest" || got.DirectKotlinCompilation() || got.HasInternalDeclarations() || got.Provenance() != Generated || got.ComponentID() != "integration" {
		t.Fatalf("wrapper facts changed: %+v", got)
	}
	wantEmbeds := []label.Label{compiler.Label, label.New("dependency", "", "lib")}
	if !reflect.DeepEqual(got.Embeds(), wantEmbeds) {
		t.Fatalf("Embeds = %v, want %v", got.Embeds(), wantEmbeds)
	}
	assertLabels(t, registry.ProvidersForClass(compiler.TopLevelClasses[0]), "//lib:compiler")
}

func TestRegistryRetainsWrapperIdentityWithoutInferringCompilation(t *testing.T) {
	first := providerInput("first")
	first.Kind = "kt_jvm_library"
	first.DirectKotlinCompilation = true
	first.KotlinIdentity = "compiled_module"
	second := first
	second.Label = label.New("", "lib", "second")
	for _, test := range []struct {
		name   string
		embeds []label.Label
	}{
		{"opaque wrapper", nil},
		{"single compilation", []label.Label{first.Label}},
		{"compilation outside snapshot", []label.Label{label.New("dependency", "lib", "external")}},
		{"multiple compilations", []label.Label{first.Label, second.Label}},
	} {
		t.Run(test.name, func(t *testing.T) {
			wrapper := providerInput("wrapper")
			wrapper.Kind = "kt_jvm_export"
			wrapper.Provenance = Generated
			wrapper.KotlinIdentity = "published_module"
			wrapper.Embeds = test.embeds
			registry := newRegistry(t, newProvider(t, wrapper), newProvider(t, first), newProvider(t, second))
			got, _ := registry.Provider(wrapper.Label)
			if got.DirectKotlinCompilation() || got.KotlinIdentity() != wrapper.KotlinIdentity {
				t.Fatalf("wrapper compilation/identity = %t/%q, want false/%q", got.DirectKotlinCompilation(), got.KotlinIdentity(), wrapper.KotlinIdentity)
			}
			if !reflect.DeepEqual(got.Embeds(), test.embeds) {
				t.Fatalf("wrapper embeds = %v, want %v", got.Embeds(), test.embeds)
			}
			compiled, _ := registry.Provider(first.Label)
			if !compiled.DirectKotlinCompilation() || compiled.KotlinIdentity() != first.KotlinIdentity {
				t.Fatal("registry reconciled distinct wrapper and compilation facts")
			}
		})
	}
}

func TestProviderAndRegistryDoNotExposeMutableState(t *testing.T) {
	input := providerInput("lib")
	input.Packages = []types.PackageName{types.NewPackageName("example")}
	input.TopLevelClasses = []types.ClassName{parseClass(t, "example.Outer")}
	input.NestedClasses = []types.ClassName{parseClass(t, "example.Outer.Inner")}
	input.PublicAPIClasses = []types.ClassName{parseClass(t, "api.External")}
	input.Embeds = []label.Label{label.New("", "", "embedded")}
	provider := newProvider(t, input)
	mutate := func(packages []types.PackageName, top, nested, api []types.ClassName, embeds []label.Label) {
		packages[0].Name = "mutated"
		top[0] = parseClass(t, "mutated.Top")
		nested[0] = parseClass(t, "mutated.Top.Inner")
		api[0] = parseClass(t, "mutated.Api")
		embeds[0].Name = "mutated"
	}
	mutate(input.Packages, input.TopLevelClasses, input.NestedClasses, input.PublicAPIClasses, input.Embeds)
	records := []Provider{provider}
	registry := newRegistry(t, records...)
	records[0] = Provider{}
	for _, lookup := range []func() Provider{
		func() Provider { return provider },
		func() Provider { return registry.Providers()[0] },
		func() Provider { p, _ := registry.Provider(input.Label); return p },
		func() Provider { return registry.ProvidersForPackage(types.NewPackageName("example"))[0] },
		func() Provider { return registry.ProvidersForClass(parseClass(t, "example.Outer.Inner"))[0] },
	} {
		got := lookup()
		before := []any{got.Packages(), got.TopLevelClasses(), got.NestedClasses(), got.PublicAPIClasses(), got.Embeds()}
		mutate(got.Packages(), got.TopLevelClasses(), got.NestedClasses(), got.PublicAPIClasses(), got.Embeds())
		after := []any{got.Packages(), got.TopLevelClasses(), got.NestedClasses(), got.PublicAPIClasses(), got.Embeds()}
		if !reflect.DeepEqual(before, after) {
			t.Fatal("mutating accessor results changed provider facts")
		}
		if got.Packages()[0].Name != "example" || got.Embeds()[0].Name != "embedded" {
			t.Fatal("mutating constructor input changed provider facts")
		}
		if got.TopLevelClasses()[0].FullyQualifiedClassName() != "example.Outer" || got.NestedClasses()[0].FullyQualifiedClassName() != "example.Outer.Inner" || got.PublicAPIClasses()[0].FullyQualifiedClassName() != "api.External" {
			t.Fatal("mutating constructor input changed class facts")
		}
	}
	for _, lookup := range []func() []Provider{
		registry.Providers,
		func() []Provider { return registry.ProvidersForClass(parseClass(t, "example.Outer.Inner")) },
		func() []Provider { return registry.ProvidersForPackage(types.NewPackageName("example")) },
	} {
		results := lookup()
		results[0] = Provider{}
		assertLabels(t, lookup(), "//lib")
	}
}

func TestProviderCanonicalisesCollections(t *testing.T) {
	input := providerInput("lib")
	input.Packages = []types.PackageName{{Name: "z"}, {Name: "a"}, {Name: "z"}}
	input.TopLevelClasses = []types.ClassName{parseClass(t, "z.Z"), parseClass(t, "a.A"), parseClass(t, "z.Z")}
	input.NestedClasses = []types.ClassName{parseClass(t, "z.Z.Inner"), parseClass(t, "a.A.Inner"), parseClass(t, "z.Z.Inner")}
	input.PublicAPIClasses = []types.ClassName{parseClass(t, "api.Z"), parseClass(t, "api.A"), parseClass(t, "api.Z")}
	got := newProvider(t, input)
	for name, values := range map[string][]types.ClassName{"top": got.TopLevelClasses(), "nested": got.NestedClasses(), "API": got.PublicAPIClasses()} {
		if len(values) != 2 || values[0].FullyQualifiedClassName() >= values[1].FullyQualifiedClassName() {
			t.Errorf("%s classes were not sorted and deduplicated: %v", name, values)
		}
	}
	if want := []types.PackageName{{Name: "a"}, {Name: "z"}}; !reflect.DeepEqual(got.Packages(), want) {
		t.Errorf("Packages = %v, want %v", got.Packages(), want)
	}
}

func TestProviderRetainsEscapedKotlinSymbolNames(t *testing.T) {
	for _, pkg := range []string{"example", "example.spaced package"} {
		t.Run(pkg, func(t *testing.T) {
			input := providerInput("lib")
			input.Kind = "kt_jvm_library"
			input.Packages = []types.PackageName{types.NewPackageName(pkg)}
			input.TopLevelClasses = []types.ClassName{parseClass(t, pkg+".Spaced Name")}
			input.NestedClasses = []types.ClassName{parseClass(t, pkg+".Outer.Nested Name")}
			input.PublicAPIClasses = []types.ClassName{parseClass(t, "external.API Name")}
			got := newProvider(t, input)
			if !reflect.DeepEqual(got.TopLevelClasses(), input.TopLevelClasses) || !reflect.DeepEqual(got.NestedClasses(), input.NestedClasses) || !reflect.DeepEqual(got.PublicAPIClasses(), input.PublicAPIClasses) {
				t.Fatal("provider changed escaped class names")
			}
			registry := newRegistry(t, got)
			assertLabels(t, registry.ProvidersForPackage(input.Packages[0]), "//lib")
			assertLabels(t, registry.ProvidersForClass(input.TopLevelClasses[0]), "//lib")
			assertLabels(t, registry.ProvidersForClass(input.NestedClasses[0]), "//lib")
			assertLabels(t, registry.ProvidersForClass(input.PublicAPIClasses[0]))
		})
	}
}

func TestRegistryTreatsAsterisksAsLiteralSymbols(t *testing.T) {
	input := providerInput("lib")
	input.Kind = "kt_jvm_library"
	input.Packages = []types.PackageName{types.NewPackageName("example.star*package"), types.NewPackageName("example.*")}
	input.TopLevelClasses = []types.ClassName{parseClass(t, "example.Star*Name"), parseClass(t, "example.*")}
	input.NestedClasses = []types.ClassName{parseClass(t, "example.Outer.Nested*Name")}
	input.PublicAPIClasses = []types.ClassName{parseClass(t, "external.API*Name")}
	got := newProvider(t, input)
	registry := newRegistry(t, got)
	for _, pkg := range input.Packages {
		assertLabels(t, registry.ProvidersForPackage(pkg), "//lib")
	}
	for _, class := range append(input.TopLevelClasses, input.NestedClasses...) {
		assertLabels(t, registry.ProvidersForClass(class), "//lib")
	}
	assertLabels(t, registry.ProvidersForClass(parseClass(t, "example.StarOtherName")))
	assertLabels(t, registry.ProvidersForClass(parseClass(t, "example.Other")))
	assertLabels(t, registry.ProvidersForPackage(types.NewPackageName("example.starOtherpackage")))
	assertLabels(t, registry.ProvidersForPackage(types.NewPackageName("example.child")))
	if !reflect.DeepEqual(got.PublicAPIClasses(), input.PublicAPIClasses) {
		t.Fatal("provider changed literal asterisks in API references")
	}
	assertLabels(t, registry.ProvidersForClass(input.PublicAPIClasses[0]))
}

func TestProviderRetainsCallerSuppliedDeclarationShape(t *testing.T) {
	for _, test := range []struct {
		name, top, nested string
	}{
		{"uppercase package", "example.Tools.Widget", "example.Tools.Widget.Inner"},
		{"lowercase outer class", "example.widget", "example.widget.inner"},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := providerInput("lib")
			input.TopLevelClasses = []types.ClassName{parseClass(t, test.top)}
			input.NestedClasses = []types.ClassName{parseClass(t, test.nested)}
			got := newProvider(t, input)
			if !reflect.DeepEqual(got.TopLevelClasses(), input.TopLevelClasses) || !reflect.DeepEqual(got.NestedClasses(), input.NestedClasses) {
				t.Fatal("provider changed caller-supplied declaration shape")
			}
			registry := newRegistry(t, got)
			assertLabels(t, registry.ProvidersForClass(input.TopLevelClasses[0]), "//lib")
			assertLabels(t, registry.ProvidersForClass(input.NestedClasses[0]), "//lib")
		})
	}
}

func TestRegistryRejectsDuplicateLabelsAndUninitialisedRecords(t *testing.T) {
	p := newProvider(t, providerInput("lib"))
	for _, records := range [][]Provider{{p, p}, {Provider{}}} {
		if _, err := NewRegistry(records); err == nil {
			t.Fatalf("NewRegistry accepted invalid records: %v", records)
		}
	}
	var empty Registry
	assertLabels(t, empty.Providers())
	assertLabels(t, empty.ProvidersForClass(parseClass(t, "example.Unknown")))
	assertLabels(t, empty.ProvidersForPackage(types.NewPackageName("example")))
	if _, found := empty.Provider(p.Label()); found {
		t.Fatal("zero registry found a provider")
	}
}

func TestProviderRejectsInvalidFacts(t *testing.T) {
	for _, test := range []struct {
		name    string
		change  func(*ProviderInput)
		message string
	}{
		{"missing label", func(p *ProviderInput) { p.Label = label.NoLabel }, "absolute"},
		{"relative label", func(p *ProviderInput) { p.Label = label.Label{Name: "lib", Relative: true} }, "absolute"},
		{"empty target", func(p *ProviderInput) { p.Label = label.New("", "lib", "") }, "absolute"},
		{"malformed label", func(p *ProviderInput) { p.Label = label.New("", "bad:package", "lib") }, "absolute"},
		{"malformed repository", func(p *ProviderInput) { p.Label = label.New("bad repo", "lib", "lib") }, "absolute"},
		{"missing source set", func(p *ProviderInput) { p.SourceSet = "" }, "source set"},
		{"padded source set", func(p *ProviderInput) { p.SourceSet = " main" }, "source set"},
		{"source set separator", func(p *ProviderInput) { p.SourceSet = "test:fixtures" }, "source set"},
		{"missing semantic kind", func(p *ProviderInput) { p.Kind = "" }, "kind"},
		{"padded semantic kind", func(p *ProviderInput) { p.Kind = "java_library " }, "kind"},
		{"asterisk in semantic kind", func(p *ProviderInput) { p.Kind = "java_*" }, "kind"},
		{"unknown provenance", func(p *ProviderInput) { p.Provenance = 99 }, "provenance"},
		{"zero class", func(p *ProviderInput) { p.TopLevelClasses = []types.ClassName{{}} }, "class"},
		{"line break in class", func(p *ProviderInput) { p.TopLevelClasses = []types.ClassName{parseClass(t, "example.Spaced\nName")} }, "class"},
		{"slash in class", func(p *ProviderInput) {
			p.PublicAPIClasses = []types.ClassName{types.NewClassName(types.NewPackageName("example"), "Bad/Name")}
		}, "class"},
		{"slash in package", func(p *ProviderInput) { p.Packages = []types.PackageName{{Name: "example/bad"}} }, "package"},
		{"relative embed", func(p *ProviderInput) { p.Embeds = []label.Label{{Name: "embedded", Relative: true}} }, "embedded"},
		{"empty embed", func(p *ProviderInput) { p.Embeds = []label.Label{label.NoLabel} }, "embedded"},
		{"self embed", func(p *ProviderInput) { p.Embeds = []label.Label{p.Label} }, "itself"},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := providerInput("lib")
			test.change(&input)
			if _, err := NewProvider(input); err == nil || !strings.Contains(err.Error(), test.message) {
				t.Fatalf("NewProvider error = %v, want %q", err, test.message)
			}
		})
	}
}

func TestProviderAcceptsDefaultPackageAndCallerChosenSourceSet(t *testing.T) {
	input := providerInput("lib")
	input.SourceSet = compilation.SourceSet("custom resources")
	input.Packages = []types.PackageName{{}}
	input.TopLevelClasses = []types.ClassName{types.NewClassName(types.PackageName{}, "Default")}
	input.DirectKotlinCompilation = true
	got := newProvider(t, input)
	if got.SourceSet() != input.SourceSet || got.Packages()[0].Name != "" || !got.DirectKotlinCompilation() {
		t.Fatal("valid default package or caller-chosen identity changed")
	}
}

func providerInput(name string) ProviderInput {
	return ProviderInput{Label: label.New("", "lib", name), SourceSet: "main", Kind: "java_library", Provenance: Source}
}

func newProvider(t *testing.T, input ProviderInput) Provider {
	t.Helper()
	p, err := NewProvider(input)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func newRegistry(t *testing.T, providers ...Provider) Registry {
	t.Helper()
	r, err := NewRegistry(providers)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func parseClass(t *testing.T, name string) types.ClassName {
	t.Helper()
	c, err := types.ParseClassName(name)
	if err != nil {
		t.Fatal(err)
	}
	return *c
}

func assertLabels(t *testing.T, providers []Provider, want ...string) {
	t.Helper()
	var got []string
	for _, p := range providers {
		got = append(got, p.Label().String())
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("provider labels = %v, want %v", got, want)
	}
}
