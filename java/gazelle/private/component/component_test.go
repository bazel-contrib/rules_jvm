package component

import (
	"reflect"
	"strings"
	"testing"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/provider"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/bazelbuild/bazel-gazelle/label"
)

func TestContainmentKeepsPluralMixedCompilersWithoutInferringKotlinFacts(t *testing.T) {
	wrapper := provider.ProviderInput{
		Label: lbl("//wire:merge"), Kind: "kt_jvm_library", SourceSet: "production",
		Provenance: provider.Generated, ComponentID: "wire-component", KotlinIdentity: "supplied-wrapper-identity",
	}
	java := provider.ProviderInput{
		Label: lbl("//wire:java"), Kind: "java_library", SourceSet: "production", Provenance: provider.Generated,
	}
	kotlin := provider.ProviderInput{
		Label: lbl("//wire:validation"), Kind: "kt_jvm_library", SourceSet: "production", Provenance: provider.Generated,
		DirectKotlinCompilation: true, KotlinIdentity: "supplied-compiler-identity",
	}
	registry := registry(t, wrapper, java, kotlin)
	edges := []Edge{
		{From: lbl("//wire:public"), To: java.Label, Kind: Containment},
		{From: lbl("//wire:public"), To: kotlin.Label, Kind: Containment},
		{From: lbl("//wire:public"), To: wrapper.Label, Kind: Export},
		{From: wrapper.Label, To: java.Label, Kind: Export},
		{From: wrapper.Label, To: kotlin.Label, Kind: Export},
	}
	graph := build(t, BuildRequest{Registry: registry, Edges: edges})
	assertLabels(t, graph.Members(lbl("//wire:public")), "//wire:java", "//wire:validation")
	assertLabels(t, graph.Members(wrapper.Label))
	assertLabels(t, graph.EmbedClosure(wrapper.Label))
	for _, original := range registry.Providers() {
		got, found := graph.Provider(original.Label())
		if !found || !reflect.DeepEqual(got, original) {
			t.Fatalf("provider %s = %+v, %t, want unchanged facts %+v", original.Label(), got, found, original)
		}
	}
	if _, found := graph.BoundaryForMember(wrapper.Label); found {
		t.Fatal("export reachability assigned containment to the wrapper")
	}
}

func TestSharedWrapperReExportsDoNotCreateCompetingContainment(t *testing.T) {
	graph := build(t, BuildRequest{Edges: []Edge{
		{From: lbl("//one:public"), To: lbl("//shared:wrapper"), Kind: ReExport},
		{From: lbl("//two:public"), To: lbl("//shared:wrapper"), Kind: ReExport},
		{From: lbl("//shared:wrapper"), To: lbl("//shared:first"), Kind: Export},
		{From: lbl("//shared:wrapper"), To: lbl("//shared:second"), Kind: Export},
	}})
	for _, name := range []string{"//one:public", "//two:public", "//shared:wrapper"} {
		assertLabels(t, graph.Members(lbl(name)))
		assertLabels(t, graph.EmbedClosure(lbl(name)))
	}
	for _, name := range []string{"//shared:wrapper", "//shared:first", "//shared:second"} {
		if _, found := graph.BoundaryForMember(lbl(name)); found {
			t.Fatalf("re-export reachability assigned ownership to %s", name)
		}
	}
	if got := graph.EdgesFrom(lbl("//shared:wrapper")); len(got) != 2 {
		t.Fatalf("wrapper edges = %v, want both compiler exports", got)
	}
}

func TestOnlyExplicitContainmentAssignsBoundaryOwnership(t *testing.T) {
	for _, kind := range []EdgeKind{Containment, Export, ReExport, Dependency, PublicAPI, Runtime, Associate, Embed} {
		graph := build(t, BuildRequest{Edges: []Edge{{From: lbl("//api:public"), To: lbl("//impl:lib"), Kind: kind}}})
		owner, found := graph.BoundaryForMember(lbl("//impl:lib"))
		if found != (kind == Containment) || (found && owner != lbl("//api:public")) {
			t.Errorf("kind %d: owner = %s, %t", kind, owner, found)
		}
		if got := graph.Edges(); len(got) != 1 || got[0].Kind != kind {
			t.Errorf("kind %d: edges = %v, want original edge kind", kind, got)
		}
	}
}

func TestExplicitContainmentStopsAtNestedComponents(t *testing.T) {
	graph := build(t, BuildRequest{Edges: []Edge{
		{From: lbl("//outer:public"), To: lbl("//outer:lib"), Kind: Containment},
		{From: lbl("//outer:lib"), To: lbl("//inner:public"), Kind: PublicAPI},
		{From: lbl("//inner:public"), To: lbl("//inner:lib"), Kind: Containment},
	}})
	assertLabels(t, graph.Members(lbl("//outer:public")), "//outer:lib")
	owner, found := graph.BoundaryForMember(lbl("//inner:lib"))
	if !found || owner != lbl("//inner:public") {
		t.Fatalf("inner owner = %s, %t, want //inner:public", owner, found)
	}
}

func TestEmbedClosureFollowsOnlyExplicitEmbedsAndTerminatesOnCycles(t *testing.T) {
	root := lbl("//wrapper:root")
	graph := build(t, BuildRequest{RepoName: "workspace", Registry: registry(t, provider.ProviderInput{
		Label: lbl("@workspace//wrapper:root"), Kind: "kt_jvm_export", SourceSet: "production", Provenance: provider.Generated,
		Embeds: []label.Label{lbl("@@workspace//compiler:one"), lbl("@external//:compiler")},
	}), Edges: []Edge{
		{From: lbl("//compiler:one"), To: lbl("@workspace//compiler:two"), Kind: Embed},
		{From: lbl("//compiler:two"), To: lbl("@@workspace//wrapper:root"), Kind: Embed},
		{From: lbl("//compiler:two"), To: lbl("//unrelated:lib"), Kind: Dependency},
		{From: root, To: lbl("//unrelated:lib"), Kind: Export},
	}})
	for _, start := range []label.Label{root, lbl("@workspace//wrapper:root"), lbl("@@workspace//wrapper:root")} {
		assertLabels(t, graph.EmbedClosure(start), "//compiler:one", "//compiler:two", "@external//:compiler")
	}
	if _, found := graph.Provider(root); !found {
		t.Fatal("current-repository provider lookup was not normalised")
	}
	assertLabels(t, graph.EmbedClosure(lbl("//missing:lib")))
}

func TestPublicAPIEdgesAndEmbedsDoNotAdvertiseDeclarations(t *testing.T) {
	api := types.NewClassName(types.NewPackageName("external"), "Api")
	declared := types.NewClassName(types.NewPackageName("impl"), "Declared")
	input := provider.ProviderInput{
		Label: lbl("//impl:lib"), Kind: "java_library", SourceSet: "support", Provenance: provider.Source,
		TopLevelClasses: []types.ClassName{declared}, PublicAPIClasses: []types.ClassName{api},
	}
	graph := build(t, BuildRequest{Registry: registry(t, input), Edges: []Edge{
		{From: lbl("//wrapper:public"), To: input.Label, Kind: Embed},
		{From: input.Label, To: lbl("//external:public"), Kind: PublicAPI},
	}})
	if got := graph.Registry().ProvidersForClass(api); len(got) != 0 {
		t.Fatalf("public API was indexed as a declaration: %v", got)
	}
	got := graph.Registry().ProvidersForClass(declared)
	if len(got) != 1 || got[0].Label() != input.Label {
		t.Fatalf("declaration owners = %v, want only %s", got, input.Label)
	}
}

func TestGraphIsImmutableAndCanonicalAcrossEdgeOrder(t *testing.T) {
	edges := []Edge{
		{From: lbl("@workspace//api:public"), To: lbl("//impl:z"), Kind: Containment},
		{From: lbl("//api:public"), To: lbl("@@workspace//impl:a"), Kind: Containment},
		{From: lbl("//api:public"), To: lbl("//impl:z"), Kind: Containment},
		{From: lbl("//api:public"), To: lbl("//impl:z"), Kind: Embed},
	}
	graph := build(t, BuildRequest{RepoName: "workspace", Edges: edges})
	for left, right := 0, len(edges)-1; left < right; left, right = left+1, right-1 {
		edges[left], edges[right] = edges[right], edges[left]
	}
	want := build(t, BuildRequest{RepoName: "workspace", Edges: edges})
	if !reflect.DeepEqual(graph, want) {
		t.Fatal("edge order changed the graph")
	}
	edges[0] = Edge{}
	graph.Edges()[0] = Edge{}
	graph.EdgesFrom(lbl("//api:public"))[0] = Edge{}
	graph.Members(lbl("//api:public"))[0] = label.NoLabel
	graph.EmbedClosure(lbl("//api:public"))[0] = label.NoLabel
	if !reflect.DeepEqual(graph, want) {
		t.Fatal("input or accessor mutation changed the graph")
	}
	assertLabels(t, graph.Members(lbl("@@workspace//api:public")), "//impl:a", "//impl:z")
	if len(graph.Edges()) != 3 {
		t.Fatalf("edges = %v, want three distinct typed edges", graph.Edges())
	}
}

func TestGraphRejectsInvalidEdgesAndConflictingExplicitContainment(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edges []Edge
		want  string
	}{
		{"missing target", []Edge{{From: lbl("//api:public"), Kind: Dependency}}, "absolute"},
		{"relative source", []Edge{{From: lbl(":public"), To: lbl("//impl:lib"), Kind: Export}}, "absolute"},
		{"invalid kind", []Edge{{From: lbl("//api:public"), To: lbl("//impl:lib")}}, "kind"},
		{"conflicting containment", []Edge{
			{From: lbl("//two:public"), To: lbl("//impl:lib"), Kind: Containment},
			{From: lbl("//one:public"), To: lbl("//impl:lib"), Kind: Containment},
		}, "//impl:lib"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Build(BuildRequest{Edges: tc.edges})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Build() error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestGraphRejectsProviderAliasesThatWouldLoseFacts(t *testing.T) {
	input := provider.ProviderInput{Label: lbl("//impl:lib"), Kind: "java_library", SourceSet: "production", Provenance: provider.Source}
	alias := input
	alias.Label = lbl("@workspace//impl:lib")
	_, err := Build(BuildRequest{RepoName: "workspace", Registry: registry(t, input, alias)})
	if err == nil || !strings.Contains(err.Error(), "//impl:lib") {
		t.Fatalf("Build() error = %v, want duplicate canonical provider diagnostic", err)
	}
}

func build(t *testing.T, request BuildRequest) Index {
	t.Helper()
	graph, err := Build(request)
	if err != nil {
		t.Fatal(err)
	}
	return graph
}

func registry(t *testing.T, inputs ...provider.ProviderInput) provider.Registry {
	t.Helper()
	var records []provider.Provider
	for _, input := range inputs {
		record, err := provider.NewProvider(input)
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, record)
	}
	result, err := provider.NewRegistry(records)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func lbl(value string) label.Label {
	parsed, err := label.Parse(value)
	if err != nil {
		panic(err)
	}
	return parsed
}

func assertLabels(t *testing.T, got []label.Label, want ...string) {
	t.Helper()
	var names []string
	for _, value := range got {
		names = append(names, value.String())
	}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("labels = %v, want %v", names, want)
	}
}
