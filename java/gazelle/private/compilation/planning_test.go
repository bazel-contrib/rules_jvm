package compilation

import (
	"reflect"
	"strings"
	"testing"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
)

func TestStrategiesKeepProductionAndTestResourcesWithTheirSourceSets(t *testing.T) {
	facts := []SourceFacts{
		fact(t, "m/src/main/java/example", Production, "example", nil, nil, nil, nil, []string{"example.Library"}),
		fact(t, "m/src/test/java/example", Test, "example", nil, []string{"example.Library"}, nil, nil, []string{"example.LibraryTest"}),
	}
	resources := []ResourceFacts{
		resource(t, "m/src/main/resources", Production, "m/src/main/resources/application.conf"),
		resource(t, "m/src/test/resources", Test, "m/src/test/resources/application.conf"),
	}
	for _, tc := range []struct {
		name     string
		strategy Strategy
	}{
		{name: "package", strategy: PackageStrategy()},
		{name: "module", strategy: ModuleStrategy()},
		{name: "scc", strategy: SCCStrategy()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := tc.strategy.Plan(PlanRequest{SourceSets: conventionalSourceSets(), Root: "m", Facts: facts, Resources: resources})
			if err != nil {
				t.Fatal(err)
			}
			for index, set := range []SourceSetPlan{sourceSet(t, plan, Production), sourceSet(t, plan, Test)} {
				want := resources[index]
				if got := set.Resources(); !reflect.DeepEqual(got, []ResourceFacts{want}) {
					t.Errorf("%s resources = %v, want only %v", set.Name(), got, want)
				}
				if got := len(set.Units()); got != 1 {
					t.Fatalf("%s unit count = %d, want 1", set.Name(), got)
				}
				wantFiles := facts[index].Files()
				if got := set.Units()[0].Files(); !reflect.DeepEqual(got, wantFiles) {
					t.Errorf("%s unit files = %v, want %v", set.Name(), got, wantFiles)
				}
			}
			if got := len(plan.Units()); got != 2 {
				t.Errorf("unit count = %d, want only the production and test units", got)
			}
			if got, want := sourceSet(t, plan, Test).Units()[0].Dependencies(), []string{sourceSet(t, plan, Production).Units()[0].ID()}; !reflect.DeepEqual(got, want) {
				t.Errorf("test dependencies = %v, want %v", got, want)
			}
		})
	}
}

func TestStrategiesRetainResourcesWithoutCompilableSources(t *testing.T) {
	resources := []ResourceFacts{
		resource(t, "m/assets/shared", Production, "m/assets/shared/default.conf"),
		resource(t, "m/assets/shared", Test, "m/assets/shared/default.conf"),
		resource(t, "m/fixtures/data", Support, "m/fixtures/data/sample.json"),
	}
	for _, strategy := range []Strategy{PackageStrategy(), ModuleStrategy(), SCCStrategy()} {
		plan, err := strategy.Plan(PlanRequest{SourceSets: conventionalSourceSets(), Root: "m", Resources: resources})
		if err != nil {
			t.Fatal(err)
		}
		for index, set := range []SourceSetPlan{sourceSet(t, plan, Production), sourceSet(t, plan, Test), sourceSet(t, plan, Support)} {
			if got, want := set.Resources(), []ResourceFacts{resources[index]}; !reflect.DeepEqual(got, want) {
				t.Errorf("%s resources = %v, want %v", set.Name(), got, want)
			}
			if got := set.Facts(); len(got) != 0 {
				t.Errorf("%s source facts = %v, want none", set.Name(), got)
			}
		}
		if got := plan.Units(); len(got) != 0 {
			t.Errorf("units = %v, want none", got)
		}
		if got := plan.Edges(); len(got) != 0 {
			t.Errorf("edges = %v, want none", got)
		}
	}
}

func TestResourcePlansAreImmutableAndDeterministic(t *testing.T) {
	resources := []ResourceFacts{
		resource(t, "m/assets/z", Production, "m/assets/z/data.json"),
		resource(t, "m/assets/a", Production, "m/assets/a/data.json"),
		resource(t, "m/assets/tests", Test, "m/assets/tests/data.json"),
		resource(t, "module/assets", Production, "module/assets/excluded.json"),
	}
	for _, strategy := range []Strategy{PackageStrategy(), ModuleStrategy(), SCCStrategy()} {
		plan, err := strategy.Plan(PlanRequest{SourceSets: conventionalSourceSets(), Root: "m", Facts: sourceSetFacts(t), Resources: resources})
		if err != nil {
			t.Fatal(err)
		}
		wantResources := []ResourceFacts{resources[1], resources[0]}
		if got := sourceSet(t, plan, Production).Resources(); !reflect.DeepEqual(got, wantResources) {
			t.Errorf("production resources = %v, want %v", got, wantResources)
		}
		for offset := range resources {
			reordered := append(clone(resources[offset:]), resources[:offset]...)
			got, err := strategy.Plan(PlanRequest{SourceSets: conventionalSourceSets(), Root: "./m/", Facts: sourceSetFacts(t), Resources: reordered})
			if err != nil {
				t.Fatal(err)
			}
			reordered[0] = ResourceFacts{}
			sourceSet(t, got, Production).Resources()[0].Files()[0] = "changed"
			sourceSet(t, got, Production).Resources()[0] = ResourceFacts{}
			if !reflect.DeepEqual(got, plan) {
				t.Errorf("offset %d: plan = %v, want %v", offset, got, plan)
			}
		}
	}
}

func TestStrategiesRejectInvalidAndDuplicateResourceFacts(t *testing.T) {
	for _, strategy := range []Strategy{PackageStrategy(), ModuleStrategy(), SCCStrategy()} {
		if _, err := strategy.Plan(PlanRequest{SourceSets: conventionalSourceSets(), Resources: []ResourceFacts{{}}}); err == nil {
			t.Error("Plan() accepted zero resource facts")
		}
		resources := []ResourceFacts{
			resource(t, "m/assets", Test, "m/assets/first.json"),
			resource(t, "./m/assets/", Test, "m/assets/second.json"),
		}
		_, err := strategy.Plan(PlanRequest{SourceSets: conventionalSourceSets(), Root: "m", Resources: resources})
		if err == nil || !strings.Contains(err.Error(), "duplicate test resources for directory \"m/assets\"") {
			t.Errorf("Plan() error = %v, want duplicate resource snapshot error", err)
		}
	}
}

func resource(t *testing.T, dir string, sourceSet SourceSet, files ...string) ResourceFacts {
	t.Helper()
	facts, err := NewResourceFacts(ResourceFactsInput{Directory: dir, SourceSet: sourceSet, Files: files})
	if err != nil {
		t.Fatal(err)
	}
	return facts
}

func TestStrategiesRejectDuplicateSnapshotsForTheSameDirectoryAndSourceSet(t *testing.T) {
	facts := []SourceFacts{
		fact(t, "m/a", Production, "a", nil, nil, nil, nil, []string{"a.First"}),
		fact(t, "./m/a", Production, "a", nil, nil, nil, nil, []string{"a.Second"}),
	}
	for _, strategy := range []Strategy{PackageStrategy(), ModuleStrategy(), SCCStrategy()} {
		_, err := strategy.Plan(PlanRequest{SourceSets: conventionalSourceSets(), Root: "m", Facts: facts})
		if err == nil || !strings.Contains(err.Error(), "duplicate production facts for directory \"m/a\"") {
			t.Errorf("Plan() error = %v, want duplicate snapshot error", err)
		}
	}
}

func TestStrategiesProduceDeterministicPlansRegardlessOfInputOrder(t *testing.T) {
	facts := append(sourceSetFacts(t),
		fact(t, "m/nested/a", Production, "nested.a", nil, []string{"m.a.Production"}, nil, nil, []string{"nested.a.Consumer"}),
	)
	for _, strategy := range []Strategy{PackageStrategy(), ModuleStrategy(), SCCStrategy()} {
		want, err := strategy.Plan(PlanRequest{SourceSets: conventionalSourceSets(), Root: "m", Facts: facts})
		if err != nil {
			t.Fatal(err)
		}
		for offset := range facts {
			reordered := append(clone(facts[offset:]), facts[:offset]...)
			got, err := strategy.Plan(PlanRequest{SourceSets: conventionalSourceSets(), Root: "./m/", Facts: reordered})
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("offset %d: Plan() = %v, want %v", offset, got, want)
			}
		}
	}
}

func TestStrategiesRejectInvalidSourceFacts(t *testing.T) {
	if _, err := NewSourceFacts(SourceFactsInput{}); err == nil {
		t.Error("NewSourceFacts() accepted an invalid source set")
	}
	for _, strategy := range []Strategy{PackageStrategy(), ModuleStrategy(), SCCStrategy()} {
		if _, err := strategy.Plan(PlanRequest{SourceSets: conventionalSourceSets(), Facts: []SourceFacts{{}}}); err == nil {
			t.Error("Plan() accepted zero source facts")
		}
	}
}

func TestDirectoryStrategiesDisambiguateFlattenedPathsForProductionAndTests(t *testing.T) {
	for _, set := range []SourceSet{Production, Test} {
		var facts []SourceFacts
		for _, dir := range []string{"m/a_b/c", "m/a/b_c", "m/e/c", "m/f/b_c"} {
			facts = append(facts, fact(t, dir, set, "", nil, nil, nil, nil, nil))
		}
		for _, strategy := range []Strategy{PackageStrategy(), SCCStrategy()} {
			request := PlanRequest{SourceSets: conventionalSourceSets(), Root: "m", Facts: facts}
			plan, err := strategy.Plan(request)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(plan.Units()); got != 4 {
				t.Errorf("unit count = %d, want four independent directories", got)
			}
			request.Facts = []SourceFacts{facts[3], facts[2], facts[1], facts[0]}
			reordered, err := strategy.Plan(request)
			if err != nil || !reflect.DeepEqual(reordered, plan) {
				t.Errorf("reordered plan = %v, %v, want %v", reordered, err, plan)
			}
		}
	}
}

func TestStrategiesExcludeDirectoriesOutsideTheRoot(t *testing.T) {
	facts := []SourceFacts{
		fact(t, "m/a", Production, "a", nil, nil, nil, nil, []string{"a.Included"}),
		fact(t, "module/b", Production, "b", nil, nil, nil, nil, []string{"b.Excluded"}),
	}
	for _, strategy := range []Strategy{PackageStrategy(), ModuleStrategy(), SCCStrategy()} {
		plan, err := strategy.Plan(PlanRequest{SourceSets: conventionalSourceSets(), Root: "m", Facts: facts})
		if err != nil {
			t.Fatal(err)
		}
		if got, want := factDirectories(sourceSet(t, plan, Production).Facts()), []string{"m/a"}; !reflect.DeepEqual(got, want) {
			t.Errorf("facts = %v, want %v", got, want)
		}
	}
}

func TestPackageStrategyPrefersExactClassOwnersInSplitPackages(t *testing.T) {
	facts := []SourceFacts{
		fact(t, "m/one", Production, "shared", nil, nil, nil, nil, []string{"shared.One"}),
		fact(t, "m/two", Production, "shared", nil, nil, nil, nil, []string{"shared.Two"}),
		fact(t, "m/consumer", Production, "consumer", nil, []string{"shared.One"}, nil, nil, []string{"consumer.Consumer"}),
		fact(t, "m/wildcard", Production, "wildcard", []string{"shared"}, nil, nil, nil, []string{"wildcard.Consumer"}),
	}
	plan, err := PackageStrategy().Plan(PlanRequest{SourceSets: conventionalSourceSets(), Root: "m", Facts: facts})
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string][]string{
		"production:consumer": {"production:one"},
		"production:wildcard": {"production:one", "production:two"},
	} {
		if got := unitByID(t, plan, id).Dependencies(); !reflect.DeepEqual(got, want) {
			t.Errorf("%s dependencies = %v, want %v", id, got, want)
		}
	}
}

func TestPackageStrategyPrefersExactFunctionOwnersInSplitPackages(t *testing.T) {
	facts := []SourceFacts{
		fact(t, "m/functions", Production, "shared", nil, nil, nil, nil, []string{"shared.function"}),
		fact(t, "m/unrelated", Production, "shared", nil, []string{"consumer.Consumer"}, nil, nil, []string{"shared.Unrelated"}),
		fact(t, "m/consumer", Production, "consumer", []string{"shared"}, []string{"shared.function"}, nil, nil, []string{"consumer.Consumer"}),
	}
	plan, err := PackageStrategy().Plan(PlanRequest{SourceSets: conventionalSourceSets(), Root: "m", Facts: facts})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := unitByID(t, plan, "production:consumer").Dependencies(), []string{"production:functions"}; !reflect.DeepEqual(got, want) {
		t.Errorf("consumer dependencies = %v, want %v", got, want)
	}

	facts[2] = fact(t, "m/consumer", Production, "consumer", []string{"shared"}, []string{"shared.function", "shared.unknown"}, nil, nil, []string{"consumer.Consumer"})
	plan, err = PackageStrategy().Plan(PlanRequest{SourceSets: conventionalSourceSets(), Root: "m", Facts: facts})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := unitByID(t, plan, "production:consumer").Dependencies(), []string{"production:functions", "production:unrelated"}; !reflect.DeepEqual(got, want) {
		t.Errorf("unknown symbol dependencies = %v, want package fallback %v", got, want)
	}
}

func TestSourceFactsRejectWildcardImports(t *testing.T) {
	for _, imported := range []string{"shared.*", "shared.Outer.*"} {
		_, err := NewSourceFacts(SourceFactsInput{
			Directory: "m/consumer", SourceSet: Production,
			WildcardImports: []string{imported}, ImportedClasses: classes(t, "shared.function"),
		})
		if err == nil || !strings.Contains(err.Error(), imported) || !strings.Contains(err.Error(), "m/consumer") {
			t.Errorf("NewSourceFacts() error = %v, want wildcard import and source directory", err)
		}
	}
}

func TestPackageStrategyResolvesNestedImportsThroughOuterDeclarations(t *testing.T) {
	facts := []SourceFacts{
		fact(t, "m/outer", Production, "shared", nil, nil, nil, nil, []string{"shared.Outer"}),
		fact(t, "m/unrelated", Production, "shared", nil, []string{"consumer.Consumer"}, nil, nil, []string{"shared.Unrelated"}),
		fact(t, "m/consumer", Production, "consumer", nil, []string{"shared.Outer.Inner.Nested"}, nil, nil, []string{"consumer.Consumer"}),
	}
	plan, err := PackageStrategy().Plan(PlanRequest{SourceSets: conventionalSourceSets(), Root: "m", Facts: facts})
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string][]string{
		"production:consumer":  {"production:outer"},
		"production:unrelated": {"production:consumer"},
	} {
		if got := unitByID(t, plan, id).Dependencies(); !reflect.DeepEqual(got, want) {
			t.Errorf("%s dependencies = %v, want %v", id, got, want)
		}
	}
}

func TestSCCStrategyResolvesOwnersBeforeGroupingSplitPackages(t *testing.T) {
	for _, tc := range []struct {
		name, declaration, imported string
		packages                    []string
	}{
		{"named function", "shared.function", "shared.function", []string{"shared"}},
		{"nested class", "shared.Outer", "shared.Outer.Inner.Nested", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			facts := []SourceFacts{
				fact(t, "m/owner", Production, "shared", nil, nil, nil, nil, []string{tc.declaration}),
				fact(t, "m/unrelated", Production, "shared", nil, []string{"consumer.Consumer"}, nil, nil, []string{"shared.Unrelated"}),
				fact(t, "m/consumer", Production, "consumer", tc.packages, []string{tc.imported}, nil, nil, []string{"consumer.Consumer"}),
			}
			plan, err := SCCStrategy().Plan(PlanRequest{SourceSets: conventionalSourceSets(), Root: "m", Facts: facts})
			if err != nil {
				t.Fatal(err)
			}
			if got, want := unitDirectories(plan.Units()), map[string][]string{
				"production:owner":     {"m/owner"},
				"production:consumer":  {"m/consumer"},
				"production:unrelated": {"m/unrelated"},
			}; !reflect.DeepEqual(got, want) {
				t.Fatalf("unit directories = %v, want %v", got, want)
			}
			if got, want := unitByID(t, plan, "production:consumer").Dependencies(), []string{"production:owner"}; !reflect.DeepEqual(got, want) {
				t.Errorf("consumer dependencies = %v, want %v", got, want)
			}
		})
	}
}

func TestSCCStrategyResolvesDirectlyVisibleOwnersBeforeGrouping(t *testing.T) {
	for _, imported := range []string{"shared.Library", "shared.Library.Inner.Nested"} {
		t.Run(imported, func(t *testing.T) {
			plan, err := SCCStrategy().Plan(PlanRequest{Root: "m", SourceSets: []SourceSetInput{
				{Name: "main"}, {Name: "test", Dependencies: []SourceSet{"main"}},
			}, Facts: []SourceFacts{
				fact(t, "m/owner", "main", "shared", nil, nil, nil, nil, []string{"shared.Library"}),
				fact(t, "m/unrelated", "test", "shared", nil, []string{"consumer.Consumer"}, nil, nil, []string{"shared.Unrelated"}),
				fact(t, "m/consumer", "test", "consumer", nil, []string{imported}, nil, nil, []string{"consumer.Consumer"}),
			}})
			if err != nil {
				t.Fatal(err)
			}
			if got, want := unitDirectories(plan.Units()), map[string][]string{
				"main:owner": {"m/owner"}, "test:consumer": {"m/consumer"}, "test:unrelated": {"m/unrelated"},
			}; !reflect.DeepEqual(got, want) {
				t.Fatalf("unit directories = %v, want %v", got, want)
			}
			if got, want := unitByID(t, plan, "test:consumer").Dependencies(), []string{"main:owner"}; !reflect.DeepEqual(got, want) {
				t.Errorf("consumer dependencies = %v, want %v", got, want)
			}
		})
	}
}

func TestStrategiesResolveKotlinFacadeMetadataInSplitPackages(t *testing.T) {
	owner, err := NewSourceFacts(SourceFactsInput{
		Directory: "m/owner", SourceSet: "main", PackageName: types.NewPackageName("shared"),
		DeclaredClasses:  classes(t, "shared.constant"),
		PerClassMetadata: map[string]PerClassMetadataInput{"shared.ConstantKt": {}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, strategy := range []Strategy{PackageStrategy(), SCCStrategy()} {
		plan, err := strategy.Plan(PlanRequest{Root: "m", SourceSets: []SourceSetInput{{Name: "main"}}, Facts: []SourceFacts{
			owner,
			fact(t, "m/unrelated", "main", "shared", nil, []string{"consumer.Consumer"}, nil, nil, []string{"shared.Unrelated"}),
			fact(t, "m/consumer", "main", "consumer", nil, []string{"shared.ConstantKt"}, nil, nil, []string{"consumer.Consumer"}),
		}})
		if err != nil {
			t.Fatal(err)
		}
		if got, want := unitByID(t, plan, "main:consumer").Dependencies(), []string{"main:owner"}; !reflect.DeepEqual(got, want) {
			t.Errorf("consumer dependencies = %v, want facade owner %v", got, want)
		}
		if got := len(plan.Units()); got != 3 {
			t.Errorf("unit count = %d, want 3", got)
		}
	}
}

func TestStrategiesFilterInvisibleOwnersBeforeOuterAndPackageFallback(t *testing.T) {
	for _, tc := range []struct{ name, imported, declared string }{
		{"package", "shared.Unknown", "shared.Library"},
		{"outer", "shared.Library.Inner", "shared.Library"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, strategy := range []Strategy{PackageStrategy(), SCCStrategy()} {
				plan, err := strategy.Plan(PlanRequest{Root: "m", SourceSets: []SourceSetInput{
					{Name: "main"}, {Name: "testFixtures", Dependencies: []SourceSet{"main"}}, {Name: "integrationTest"},
				}, Facts: []SourceFacts{
					fact(t, "m/owner", "main", "shared", nil, nil, nil, nil, []string{tc.declared}),
					fact(t, "m/invisible", "integrationTest", "shared", nil, nil, nil, nil, []string{tc.imported}),
					fact(t, "m/consumer", "testFixtures", "consumer", nil, []string{tc.imported}, nil, nil, []string{"consumer.Consumer"}),
				}})
				if err != nil {
					t.Fatal(err)
				}
				if got, want := unitByID(t, plan, "testFixtures:consumer").Dependencies(), []string{"main:owner"}; !reflect.DeepEqual(got, want) {
					t.Errorf("consumer dependencies = %v, want visible fallback %v", got, want)
				}
			}
		})
	}
}

func TestSCCStrategyKeepsTransitiveOwnersInvisibleAndSameSetExactOwnersPreferred(t *testing.T) {
	for _, sameSet := range []bool{false, true} {
		request := PlanRequest{Root: "m", SourceSets: []SourceSetInput{
			{Name: "main"}, {Name: "fixtures", Dependencies: []SourceSet{"main"}}, {Name: "test", Dependencies: []SourceSet{"fixtures"}},
		}, Facts: []SourceFacts{
			fact(t, "m/main", "main", "shared", nil, nil, nil, nil, []string{"shared.Library"}),
			fact(t, "m/unrelated", "test", "shared", nil, []string{"consumer.Consumer"}, nil, nil, []string{"shared.Unrelated"}),
			fact(t, "m/consumer", "test", "consumer", nil, []string{"shared.Library"}, nil, nil, []string{"consumer.Consumer"}),
		}}
		if sameSet {
			request.Facts = append(request.Facts, fact(t, "m/local", "test", "shared", nil, nil, nil, nil, []string{"shared.Library"}))
			request.Facts = append(request.Facts, fact(t, "m/fixtures", "fixtures", "shared", nil, nil, nil, nil, []string{"shared.Fixture"}))
		}
		plan, err := SCCStrategy().Plan(request)
		if err != nil {
			t.Fatal(err)
		}
		if sameSet {
			if got, want := unitByID(t, plan, "test:consumer").Dependencies(), []string{"test:local"}; !reflect.DeepEqual(got, want) {
				t.Errorf("same-set dependencies = %v, want %v", got, want)
			}
		} else {
			if got := len(sourceSet(t, plan, "test").Units()); got != 1 {
				t.Errorf("test units = %d, want local fallback cycle collapsed", got)
			}
			if got := sourceSet(t, plan, "test").Units()[0].Dependencies(); len(got) != 0 {
				t.Errorf("transitive dependencies = %v, want none", got)
			}
		}
	}
}

func TestSCCStrategyCouplesNestedReferencesToInternalOuterClasses(t *testing.T) {
	plan, err := SCCStrategy().Plan(PlanRequest{Root: "m", SourceSets: []SourceSetInput{{Name: "main"}}, Facts: []SourceFacts{
		fact(t, "m/outer", "main", "shared", nil, nil, nil, []string{"shared.Outer"}, []string{"shared.Outer"}),
		fact(t, "m/consumer", "main", "consumer", nil, []string{"shared.Outer.Inner.Nested"}, nil, nil, []string{"consumer.Consumer"}),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if got := len(plan.Units()); got != 1 {
		t.Fatalf("unit count = %d, want internal outer and consumer compiled together", got)
	}
}

func TestSCCStrategyRespectsOverloadAmbiguityAcrossInternalAccessBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name            string
		owner, importer string
		ambiguous       bool
		wantUnits       int
	}{
		{"distinct boundaries with overloaded symbol", "//m/nested", "//m", true, 2},
		{"same boundary with overloaded symbol", "//m", "//m", true, 1},
		{"unambiguous internal symbol across boundaries", "//m/nested", "//m", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ambiguous []types.ClassName
			if tc.ambiguous {
				ambiguous = classes(t, "nested.initialize")
			}
			owner, err := NewSourceFacts(SourceFactsInput{
				Directory:                "m/nested",
				SourceSet:                Production,
				Files:                    []string{"m/nested/Initialize.kt"},
				PackageName:              types.NewPackageName("nested"),
				InternalClasses:          classes(t, "nested.initialize"),
				DeclaredClasses:          classes(t, "nested.initialize"),
				AmbiguousInternalClasses: ambiguous,
				InternalAccessBoundary:   tc.owner,
			})
			if err != nil {
				t.Fatal(err)
			}
			importer, err := NewSourceFacts(SourceFactsInput{
				Directory:              "m/app",
				SourceSet:              Production,
				Files:                  []string{"m/app/App.kt"},
				PackageName:            types.NewPackageName("app"),
				ImportedClasses:        classes(t, "nested.initialize"),
				DeclaredClasses:        classes(t, "app.App"),
				InternalAccessBoundary: tc.importer,
			})
			if err != nil {
				t.Fatal(err)
			}
			plan, err := SCCStrategy().Plan(PlanRequest{
				Root:       "m",
				SourceSets: conventionalSourceSets(),
				Facts:      []SourceFacts{importer, owner},
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := len(sourceSet(t, plan, Production).Units()); got != tc.wantUnits {
				t.Fatalf("unit count = %d, want %d: %v", got, tc.wantUnits, unitDirectories(sourceSet(t, plan, Production).Units()))
			}
		})
	}
}

func TestSCCStrategyCollapsesTestCyclesSeparatelyFromProduction(t *testing.T) {
	facts := []SourceFacts{
		fact(t, "m/a", Production, "a", nil, nil, nil, nil, []string{"a.Library"}),
		fact(t, "m/a", Test, "a", []string{"b"}, []string{"a.Library"}, nil, nil, []string{"a.ATest"}),
		fact(t, "m/b", Test, "b", []string{"a"}, nil, nil, nil, []string{"b.BTest"}),
	}
	plan, err := SCCStrategy().Plan(PlanRequest{SourceSets: conventionalSourceSets(), Root: "m", Facts: facts})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := unitDirectories(sourceSet(t, plan, Test).Units()), map[string][]string{"test:a": {"m/a", "m/b"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("test units = %v, want %v", got, want)
	}
	if got, want := unitByID(t, plan, "test:a").Dependencies(), []string{"production:a"}; !reflect.DeepEqual(got, want) {
		t.Errorf("test dependencies = %v, want %v", got, want)
	}
	if got := unitByID(t, plan, "production:a").Dependencies(); len(got) != 0 {
		t.Errorf("production dependencies = %v, want none", got)
	}
}

func TestSourceSetDependenciesRespectDeclaredVisibility(t *testing.T) {
	facts := []SourceFacts{
		fact(t, "m/main", Production, "main", nil, []string{"support.Helper"}, nil, nil, []string{"main.Library"}),
		fact(t, "m/support", Support, "support", nil, []string{"main.Library", "test.LibraryTest"}, nil, nil, []string{"support.Helper"}),
		fact(t, "m/test", Test, "test", nil, []string{"support.Helper"}, nil, nil, []string{"test.LibraryTest"}),
	}
	for _, strategy := range []Strategy{PackageStrategy(), ModuleStrategy(), SCCStrategy()} {
		plan, err := strategy.Plan(PlanRequest{SourceSets: conventionalSourceSets(), Root: "m", Facts: facts})
		if err != nil {
			t.Fatal(err)
		}
		if got := sourceSet(t, plan, Production).Units()[0].Dependencies(); len(got) != 0 {
			t.Errorf("production dependencies = %v, want none", got)
		}
		if got, want := sourceSet(t, plan, Support).Units()[0].Dependencies(), []string{sourceSet(t, plan, Production).Units()[0].ID()}; !reflect.DeepEqual(got, want) {
			t.Errorf("support dependencies = %v, want %v", got, want)
		}
		if got, want := sourceSet(t, plan, Test).Units()[0].Dependencies(), []string{sourceSet(t, plan, Support).Units()[0].ID()}; !reflect.DeepEqual(got, want) {
			t.Errorf("test dependencies = %v, want %v", got, want)
		}
	}
}

func classes(t *testing.T, names ...string) []types.ClassName {
	t.Helper()
	result := make([]types.ClassName, 0, len(names))
	for _, name := range names {
		className, err := types.ParseClassName(name)
		if err != nil {
			t.Fatalf("ParseClassName(%q): %v", name, err)
		}
		result = append(result, *className)
	}
	return result
}

func fact(t *testing.T, dir string, sourceSet SourceSet, pkg string, importedPackages, imported, exported, internal, declared []string) SourceFacts {
	t.Helper()
	facts, err := NewSourceFacts(SourceFactsInput{
		Directory:        dir,
		SourceSet:        sourceSet,
		Files:            []string{dir + "/Source.kt"},
		PackageName:      types.NewPackageName(pkg),
		ImportedPackages: packageNames(importedPackages...),
		ImportedClasses:  classes(t, imported...),
		ExportedClasses:  classes(t, exported...),
		InternalClasses:  classes(t, internal...),
		DeclaredClasses:  classes(t, declared...),
	})
	if err != nil {
		t.Fatalf("NewSourceFacts: %v", err)
	}
	return facts
}

func TestCompilationUnitOrsHasInternalDeclarationsAcrossFacts(t *testing.T) {
	withoutInternal, err := NewSourceFacts(SourceFactsInput{
		Directory:       "m/a",
		SourceSet:       Production,
		Files:           []string{"m/a/A.kt"},
		PackageName:     types.NewPackageName("a"),
		DeclaredClasses: classes(t, "a.A"),
	})
	if err != nil {
		t.Fatal(err)
	}
	withInternal, err := NewSourceFacts(SourceFactsInput{
		Directory:               "m/b",
		SourceSet:               Production,
		Files:                   []string{"m/b/B.kt"},
		PackageName:             types.NewPackageName("b"),
		DeclaredClasses:         classes(t, "b.B"),
		HasInternalDeclarations: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	planWithInternal, err := ModuleStrategy().Plan(PlanRequest{
		Root:       "m",
		SourceSets: conventionalSourceSets(),
		Facts:      []SourceFacts{withoutInternal, withInternal},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !sourceSet(t, planWithInternal, Production).Units()[0].HasInternalDeclarations() {
		t.Error("HasInternalDeclarations() = false, want true when any merged fact has internal declarations")
	}

	planWithoutInternal, err := ModuleStrategy().Plan(PlanRequest{
		Root:       "m",
		SourceSets: conventionalSourceSets(),
		Facts:      []SourceFacts{withoutInternal},
	})
	if err != nil {
		t.Fatal(err)
	}
	if sourceSet(t, planWithoutInternal, Production).Units()[0].HasInternalDeclarations() {
		t.Error("HasInternalDeclarations() = true, want false when no merged fact has internal declarations")
	}
}

func packageNames(names ...string) []types.PackageName {
	result := make([]types.PackageName, 0, len(names))
	for _, name := range names {
		result = append(result, types.NewPackageName(name))
	}
	return result
}

func classNames(classes []types.ClassName) []string {
	result := make([]string, 0, len(classes))
	for _, className := range classes {
		result = append(result, className.FullyQualifiedClassName())
	}
	return result
}

func unitByID(t *testing.T, plan CompilationPlan, id string) CompilationUnit {
	t.Helper()
	for _, unit := range plan.Units() {
		if unit.ID() == id {
			return unit
		}
	}
	t.Fatalf("unit %q not found in %v", id, plan.Units())
	return CompilationUnit{}
}

func TestSourceFactsPreserveExactClassesAndInputsAreImmutable(t *testing.T) {
	files := []string{"m/a/A.kt"}
	imported := classes(t, "other.Imported.Inner")
	exported := classes(t, "api.Exported")
	internal := classes(t, "m.a.Internal")
	declared := classes(t, "m.a.Declared")
	input := SourceFactsInput{
		Directory:        "m/a",
		SourceSet:        Production,
		Files:            files,
		PackageName:      types.NewPackageName("m.a"),
		ImportedPackages: packageNames("wildcard.package"),
		ImportedClasses:  imported,
		ExportedClasses:  exported,
		InternalClasses:  internal,
		DeclaredClasses:  declared,

		AmbiguousInternalClasses: internal,
		InternalAccessBoundary:   "//m:export",
	}

	facts, err := NewSourceFacts(input)
	if err != nil {
		t.Fatal(err)
	}
	files[0] = "changed"
	imported[0] = classes(t, "changed.Imported")[0]
	exported[0] = classes(t, "changed.Exported")[0]
	internal[0] = classes(t, "changed.Internal")[0]
	declared[0] = classes(t, "changed.Declared")[0]

	gotFiles := facts.Files()
	gotFiles[0] = "also-changed"
	gotImported := facts.ImportedClasses()
	gotImported[0] = classes(t, "also.changed.Imported")[0]
	gotAmbiguous := facts.AmbiguousInternalClasses()
	gotAmbiguous[0] = classes(t, "also.changed.Internal")[0]

	if got, want := facts.Files(), []string{"m/a/A.kt"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Files() = %v, want %v", got, want)
	}
	assertExactClasses(t, "imported", facts.ImportedClasses(), "other.Imported.Inner")
	assertExactClasses(t, "exported", facts.ExportedClasses(), "api.Exported")
	assertExactClasses(t, "internal", facts.InternalClasses(), "m.a.Internal")
	assertExactClasses(t, "ambiguous internal", facts.AmbiguousInternalClasses(), "m.a.Internal")
	if got := facts.InternalAccessBoundary(); got != "//m:export" {
		t.Errorf("InternalAccessBoundary() = %q, want //m:export", got)
	}
	assertExactClasses(t, "declared", facts.DeclaredClasses(), "m.a.Declared")
}

func TestSourceFactsSortAndDeduplicateCollectionsWithoutChangingInputs(t *testing.T) {
	input := SourceFactsInput{
		Directory:        "./m/a/",
		SourceSet:        Production,
		Files:            []string{"m/a/Z.kt", "m/a/A.kt", "m/a/Z.kt"},
		ImportedPackages: packageNames("z", "a", "z"),
		ImportedClasses:  classes(t, "z.Last", "a.First.Inner", "z.Last"),
	}
	facts, err := NewSourceFacts(input)
	if err != nil {
		t.Fatal(err)
	}
	if got := facts.Directory(); got != "m/a" {
		t.Errorf("Directory() = %q, want m/a", got)
	}
	if got, want := facts.Files(), []string{"m/a/A.kt", "m/a/Z.kt"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Files() = %v, want %v", got, want)
	}
	if got, want := facts.ImportedPackages(), packageNames("a", "z"); !reflect.DeepEqual(got, want) {
		t.Errorf("ImportedPackages() = %v, want %v", got, want)
	}
	assertExactClasses(t, "imports", facts.ImportedClasses(), "a.First.Inner", "z.Last")
	assertExactClasses(t, "input imports", input.ImportedClasses, "z.Last", "a.First.Inner", "z.Last")
	if got, want := input.Files, []string{"m/a/Z.kt", "m/a/A.kt", "m/a/Z.kt"}; !reflect.DeepEqual(got, want) {
		t.Errorf("input Files = %v, want %v", got, want)
	}
}

func TestSourceFactsPreserveMainsAndPerClassMetadataImmutably(t *testing.T) {
	mains := classes(t, "m.a.Main")
	classAnnotations := classes(t, "org.junit.Test")
	methodAnnotations := map[string][]types.ClassName{
		"runs": classes(t, "org.junit.Ignore"),
	}
	fieldAnnotations := map[string][]types.ClassName{
		"fixture": classes(t, "javax.inject.Inject"),
	}
	metadata := map[string]PerClassMetadataInput{
		"m.a.Main": {
			AnnotationClassNames:       classAnnotations,
			MethodAnnotationClassNames: methodAnnotations,
			FieldAnnotationClassNames:  fieldAnnotations,
		},
	}
	facts, err := NewSourceFacts(SourceFactsInput{
		Directory:        "m/a",
		SourceSet:        Production,
		PackageName:      types.NewPackageName("m.a"),
		MainClasses:      mains,
		PerClassMetadata: metadata,
	})
	if err != nil {
		t.Fatal(err)
	}

	mains[0] = classes(t, "changed.Main")[0]
	classAnnotations[0] = classes(t, "changed.Annotation")[0]
	methodAnnotations["runs"][0] = classes(t, "changed.MethodAnnotation")[0]
	fieldAnnotations["fixture"][0] = classes(t, "changed.FieldAnnotation")[0]
	delete(metadata, "m.a.Main")

	returned := facts.PerClassMetadata()
	delete(returned, "m.a.Main")
	returned = facts.PerClassMetadata()
	returnedMetadata := returned["m.a.Main"]
	returnedAnnotations := returnedMetadata.AnnotationClassNames()
	returnedAnnotations[0] = classes(t, "also.changed.Annotation")[0]
	returnedMethods := returnedMetadata.MethodAnnotationClassNames()
	returnedMethods["runs"][0] = classes(t, "also.changed.MethodAnnotation")[0]
	returnedFields := returnedMetadata.FieldAnnotationClassNames()
	returnedFields["fixture"][0] = classes(t, "also.changed.FieldAnnotation")[0]

	assertExactClasses(t, "mains", facts.MainClasses(), "m.a.Main")
	gotMetadata := facts.PerClassMetadata()["m.a.Main"]
	assertExactClasses(t, "class annotations", gotMetadata.AnnotationClassNames(), "org.junit.Test")
	assertExactClasses(t, "method annotations", gotMetadata.MethodAnnotationClassNames()["runs"], "org.junit.Ignore")
	assertExactClasses(t, "field annotations", gotMetadata.FieldAnnotationClassNames()["fixture"], "javax.inject.Inject")
}

func TestModuleStrategyPreservesMainsAndPerClassMetadataWhenPackagesMerge(t *testing.T) {
	first, err := NewSourceFacts(SourceFactsInput{
		Directory:   "m/a",
		SourceSet:   Production,
		PackageName: types.NewPackageName("m.a"),
		MainClasses: classes(t, "m.a.Main"),
		PerClassMetadata: map[string]PerClassMetadataInput{
			"m.a.Main": {
				AnnotationClassNames: classes(t, "one.Annotation"),
				MethodAnnotationClassNames: map[string][]types.ClassName{
					"run": classes(t, "one.MethodAnnotation"),
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewSourceFacts(SourceFactsInput{
		Directory:   "m/b",
		SourceSet:   Production,
		PackageName: types.NewPackageName("m.b"),
		MainClasses: classes(t, "m.b.Main"),
		PerClassMetadata: map[string]PerClassMetadataInput{
			"m.b.Main": {
				FieldAnnotationClassNames: map[string][]types.ClassName{
					"fixture": classes(t, "two.FieldAnnotation"),
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	plan, err := ModuleStrategy().Plan(PlanRequest{SourceSets: conventionalSourceSets(), Root: "m", Facts: []SourceFacts{first, second}})
	if err != nil {
		t.Fatal(err)
	}
	unit := unitByID(t, plan, "production:m")
	returnedMetadata := unit.PerClassMetadata()["m.a.Main"]
	returnedMetadata.AnnotationClassNames()[0] = classes(t, "changed.Annotation")[0]
	returnedMetadata.MethodAnnotationClassNames()["run"][0] = classes(t, "changed.MethodAnnotation")[0]
	assertExactClasses(t, "mains", unit.MainClasses(), "m.a.Main", "m.b.Main")
	metadata := unit.PerClassMetadata()
	assertExactClasses(t, "first annotations", metadata["m.a.Main"].AnnotationClassNames(), "one.Annotation")
	assertExactClasses(t, "first method annotations", metadata["m.a.Main"].MethodAnnotationClassNames()["run"], "one.MethodAnnotation")
	assertExactClasses(t, "second field annotations", metadata["m.b.Main"].FieldAnnotationClassNames()["fixture"], "two.FieldAnnotation")
}

func TestModuleStrategyPreservesExactClassesWhenPackagesMerge(t *testing.T) {
	facts := []SourceFacts{
		fact(t, "m/a", Production, "m.a", nil, []string{"one.Imported"}, []string{"one.Exported"}, []string{"m.a.Internal"}, []string{"m.a.Declared"}),
		fact(t, "m/b", Production, "m.b", nil, []string{"two.Imported"}, []string{"two.Exported"}, []string{"m.b.Internal"}, []string{"m.b.Declared"}),
	}

	plan, err := ModuleStrategy().Plan(PlanRequest{SourceSets: conventionalSourceSets(), Root: "m", Facts: facts})
	if err != nil {
		t.Fatal(err)
	}
	unit := unitByID(t, plan, "production:m")
	assertExactClasses(t, "imported", unit.ImportedClasses(), "one.Imported", "two.Imported")
	assertExactClasses(t, "exported", unit.ExportedClasses(), "one.Exported", "two.Exported")
	assertExactClasses(t, "internal", unit.InternalClasses(), "m.a.Internal", "m.b.Internal")
	assertExactClasses(t, "declared", unit.DeclaredClasses(), "m.a.Declared", "m.b.Declared")
}

func TestPackageStrategyBuildsOneUnitPerDirectoryAndDependencyEdges(t *testing.T) {
	facts := []SourceFacts{
		fact(t, "m/a", Production, "m.a", []string{"m.b"}, nil, nil, nil, []string{"m.a.Production"}),
		fact(t, "m/b", Production, "m.b", nil, nil, nil, nil, []string{"m.b.Dependency"}),
		fact(t, "m/a", Test, "m.a", nil, []string{"m.a.Production"}, nil, nil, []string{"m.a.ProductionTest"}),
	}

	plan, err := PackageStrategy().Plan(PlanRequest{SourceSets: conventionalSourceSets(), Root: "m", Facts: facts})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := unitByID(t, plan, "production:a").Dependencies(), []string{"production:b"}; !reflect.DeepEqual(got, want) {
		t.Errorf("production dependencies = %v, want %v", got, want)
	}
	if got, want := unitByID(t, plan, "test:a").Dependencies(), []string{"production:a"}; !reflect.DeepEqual(got, want) {
		t.Errorf("test dependencies = %v, want %v", got, want)
	}
	var edges [][2]string
	for _, edge := range plan.Edges() {
		edges = append(edges, [2]string{edge.From(), edge.To()})
	}
	if want := [][2]string{{"production:a", "production:b"}, {"test:a", "production:a"}}; !reflect.DeepEqual(edges, want) {
		t.Errorf("edges = %v, want %v", edges, want)
	}
}

func TestModuleStrategyBuildsOneUnitPerSourceSet(t *testing.T) {
	plan, err := ModuleStrategy().Plan(PlanRequest{SourceSets: conventionalSourceSets(), Root: "m", Facts: sourceSetFacts(t)})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		set  SourceSetPlan
		id   string
	}{
		{name: "production", set: sourceSet(t, plan, Production), id: "production:m"},
		{name: "test", set: sourceSet(t, plan, Test), id: "test:m"},
		{name: "support", set: sourceSet(t, plan, Support), id: "support:m"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			units := tc.set.Units()
			if len(units) != 1 || units[0].ID() != tc.id {
				t.Fatalf("units = %v, want only %q", units, tc.id)
			}
		})
	}

	if got, want := unitByID(t, plan, "test:m").Dependencies(), []string{"production:m"}; !reflect.DeepEqual(got, want) {
		t.Errorf("test dependencies = %v, want %v", got, want)
	}
	if got, want := unitByID(t, plan, "support:m").Dependencies(), []string{"production:m"}; !reflect.DeepEqual(got, want) {
		t.Errorf("support dependencies = %v, want %v", got, want)
	}
}

func TestStrategiesKeepSourceSetsSeparate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		strategy Strategy
	}{
		{name: "package", strategy: PackageStrategy()},
		{name: "module", strategy: ModuleStrategy()},
		{name: "scc", strategy: SCCStrategy()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := tc.strategy.Plan(PlanRequest{SourceSets: conventionalSourceSets(), Root: "m", Facts: sourceSetFacts(t)})
			if err != nil {
				t.Fatal(err)
			}
			for _, set := range []SourceSetPlan{sourceSet(t, plan, Test), sourceSet(t, plan, Support)} {
				units := set.Units()
				if len(units) != 1 {
					t.Fatalf("%s units = %v, want one", set.Name(), units)
				}
				if got := units[0].SourceSet(); got != set.Name() {
					t.Errorf("unit source set = %s, want %s", got, set.Name())
				}
				if got := len(units[0].Facts()); got != 1 {
					t.Errorf("%s fact count = %d, want 1", set.Name(), got)
				}
			}
		})
	}
}

func TestSCCStrategyCollapsesCyclesAndInternalCoupling(t *testing.T) {
	facts := []SourceFacts{
		fact(t, "m/a", Production, "a", []string{"b"}, nil, nil, []string{"a.Secret"}, []string{"a.A", "a.Secret"}),
		fact(t, "m/b", Production, "b", []string{"a"}, nil, nil, nil, []string{"b.B"}),
		fact(t, "m/c", Production, "c", []string{"b"}, nil, nil, nil, []string{"c.C"}),
		fact(t, "m/d", Production, "d", nil, []string{"a.Secret"}, nil, nil, []string{"d.D"}),
	}

	plan, err := SCCStrategy().Plan(PlanRequest{SourceSets: conventionalSourceSets(), Root: "m", Facts: facts})
	if err != nil {
		t.Fatal(err)
	}
	production := sourceSet(t, plan, Production).Units()
	if got, want := len(production), 2; got != want {
		t.Fatalf("production units = %v, want %d", production, want)
	}
	if got, want := unitDirectories(production), map[string][]string{
		"production:a": {"m/a", "m/b", "m/d"},
		"production:c": {"m/c"},
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("unit directories = %v, want %v", got, want)
	}
	if got, want := unitByID(t, plan, "production:c").Dependencies(), []string{"production:a"}; !reflect.DeepEqual(got, want) {
		t.Errorf("c dependencies = %v, want %v", got, want)
	}
}

func TestPlanAndAccessorsDoNotExposeMutableSlices(t *testing.T) {
	facts := sourceSetFacts(t)
	plan, err := ModuleStrategy().Plan(PlanRequest{SourceSets: conventionalSourceSets(), Root: "m", Facts: facts})
	if err != nil {
		t.Fatal(err)
	}
	facts[0] = fact(t, "changed", Production, "changed", nil, nil, nil, nil, []string{"changed.Changed"})

	units := plan.Units()
	units[0] = CompilationUnit{}
	unitFacts := sourceSet(t, plan, Production).Units()[0].Facts()
	unitFacts[0] = SourceFacts{}
	setFacts := sourceSet(t, plan, Production).Facts()
	setFacts[0] = SourceFacts{}
	setUnits := sourceSet(t, plan, Production).Units()
	setUnits[0] = CompilationUnit{}
	edges := plan.Edges()
	edges[0] = DependencyEdge{}
	unit := unitByID(t, plan, "test:m")
	unit.Dependencies()[0] = "changed"
	unit.Files()[0] = "changed"
	unit.Packages()[0] = types.NewPackageName("changed")
	unit.ImportedClasses()[0] = classes(t, "changed.Import")[0]
	unit.DeclaredClasses()[0] = classes(t, "changed.Declared")[0]
	unchanged, err := ModuleStrategy().Plan(PlanRequest{SourceSets: conventionalSourceSets(), Root: "m", Facts: sourceSetFacts(t)})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(plan, unchanged) {
		t.Errorf("plan changed after accessor mutations: %v, want %v", plan, unchanged)
	}

	if got, want := factDirectories(sourceSet(t, plan, Production).Facts()), []string{"m/a", "m/b"}; !reflect.DeepEqual(got, want) {
		t.Errorf("production facts = %v, want %v", got, want)
	}
	if got := sourceSet(t, plan, Production).Units()[0].Facts()[0].Directory(); got != "m/a" {
		t.Errorf("first unit fact directory = %q, want m/a", got)
	}
}

func sourceSetFacts(t *testing.T) []SourceFacts {
	t.Helper()
	return []SourceFacts{
		fact(t, "m/a", Production, "m.a", nil, nil, nil, nil, []string{"m.a.Production"}),
		fact(t, "m/b", Production, "m.b", nil, nil, nil, nil, []string{"m.b.Dependency"}),
		fact(t, "m/a", Test, "m.a", nil, []string{"m.a.Production"}, nil, nil, []string{"m.a.ProductionTest"}),
		fact(t, "m/a", Support, "m.a", nil, []string{"m.a.Production"}, nil, nil, []string{"m.a.Support"}),
	}
}

func assertExactClasses(t *testing.T, field string, got []types.ClassName, want ...string) {
	t.Helper()
	if gotNames := classNames(got); !reflect.DeepEqual(gotNames, want) {
		t.Errorf("%s classes = %v, want %v", field, gotNames, want)
	}
}

func unitDirectories(units []CompilationUnit) map[string][]string {
	result := make(map[string][]string, len(units))
	for _, unit := range units {
		result[unit.ID()] = factDirectories(unit.Facts())
	}
	return result
}

func factDirectories(facts []SourceFacts) []string {
	result := make([]string, 0, len(facts))
	for _, facts := range facts {
		result = append(result, facts.Directory())
	}
	return result
}

// These names and relationships are test inputs, not planner defaults.
const (
	Production SourceSet = "production"
	Test       SourceSet = "test"
	Support    SourceSet = "support"
)

func conventionalSourceSets() []SourceSetInput {
	return []SourceSetInput{
		{Name: Production},
		{Name: Test, Dependencies: []SourceSet{Production, Support}},
		{Name: Support, Dependencies: []SourceSet{Production}},
	}
}
