package compilation

import (
	"reflect"
	"testing"
)

func TestNamedSourceSetsUseExplicitDependenciesRegardlessOfDirectoryLayout(t *testing.T) {
	for _, layout := range []struct {
		name, main, test, fixtures, integration, resources string
	}{
		{"maven", "m/src/main/java/app", "m/src/test/java/app", "m/src/testFixtures/java/app", "m/src/integrationTest/java/app", "m/src/test/resources"},
		{"separate-trees", "m/src/app", "m/test/app", "m/fixtures/app", "m/checks/app", "m/test/data"},
	} {
		t.Run(layout.name, func(t *testing.T) {
			request := PlanRequest{
				Root: "m",
				SourceSets: []SourceSetInput{
					{Name: "main"},
					{Name: "testFixtures", Dependencies: []SourceSet{"main"}},
					{Name: "test", Dependencies: []SourceSet{"testFixtures"}},
					{Name: "integrationTest", Dependencies: []SourceSet{"main", "testFixtures"}},
				},
				Facts: []SourceFacts{
					fact(t, layout.main, "main", "app", nil, []string{"app.Fixture"}, nil, nil, []string{"app.Main"}),
					fact(t, layout.fixtures, "testFixtures", "app", nil, []string{"app.Main", "app.Test"}, nil, nil, []string{"app.Fixture"}),
					fact(t, layout.test, "test", "app", nil, []string{"app.Main", "app.Fixture"}, nil, nil, []string{"app.Test"}),
					fact(t, layout.integration, "integrationTest", "app", nil, []string{"app.Main", "app.Fixture", "app.Test"}, nil, nil, []string{"app.Integration"}),
				},
				Resources: []ResourceFacts{resource(t, layout.resources, "test", layout.resources+"/data.json")},
			}
			for _, strategy := range []Strategy{PackageStrategy(), ModuleStrategy(), SCCStrategy()} {
				plan, err := strategy.Plan(request)
				if err != nil {
					t.Fatal(err)
				}
				main := sourceSet(t, plan, "main").Units()[0]
				fixtures := sourceSet(t, plan, "testFixtures").Units()[0]
				for name, want := range map[SourceSet][]string{
					"main":            nil,
					"testFixtures":    {main.ID()},
					"test":            {fixtures.ID()},
					"integrationTest": sortedUniqueStrings([]string{main.ID(), fixtures.ID()}),
				} {
					set := sourceSet(t, plan, name)
					if got := set.Units(); len(got) != 1 || got[0].SourceSet() != name {
						t.Fatalf("%s units = %v, want one unit owned by that set", name, got)
					}
					if got := set.Units()[0].Dependencies(); !reflect.DeepEqual(got, want) {
						t.Errorf("%s dependencies = %v, want %v", name, got, want)
					}
				}
				if got := sourceSet(t, plan, "test").Resources(); !reflect.DeepEqual(got, request.Resources) {
					t.Errorf("test resources = %v, want %v", got, request.Resources)
				}
				if got := len(plan.SourceSets()); got != 4 {
					t.Errorf("source set count = %d, want 4", got)
				}
			}
		})
	}
}

func TestDeclaredSourceSetDependenciesSurviveWithoutImportsOrSources(t *testing.T) {
	for _, strategy := range []Strategy{PackageStrategy(), ModuleStrategy(), SCCStrategy()} {
		plan, err := strategy.Plan(PlanRequest{
			SourceSets: []SourceSetInput{
				{Name: "test", Dependencies: []SourceSet{"data"}},
				{Name: "data"},
			},
			Resources: []ResourceFacts{resource(t, "assets", "data", "assets/test.json")},
		})
		if err != nil {
			t.Fatal(err)
		}
		if got, want := sourceSet(t, plan, "test").Dependencies(), []SourceSet{"data"}; !reflect.DeepEqual(got, want) {
			t.Errorf("declared dependencies = %v, want %v", got, want)
		}
		if len(plan.Units()) != 0 || len(plan.Edges()) != 0 {
			t.Errorf("resource-only graph produced compilation units or edges: %v", plan)
		}
		if _, ok := plan.SourceSet("absent"); ok {
			t.Error("SourceSet() found an undeclared set")
		}
	}
}

func TestNamedSourceSetsAllowOverlappingFileSubsetsInOneDirectory(t *testing.T) {
	files := map[SourceSet][]string{
		"test":         {"java/test/app/LibraryTest.java", "java/test/app/SharedHelper.java"},
		"testFixtures": {"java/test/app/Fixture.java", "java/test/app/SharedHelper.java"},
	}
	request := PlanRequest{Root: "java", SourceSets: []SourceSetInput{
		{Name: "test", Dependencies: []SourceSet{"testFixtures"}},
		{Name: "testFixtures"},
	}}
	for name, subset := range files {
		facts, err := NewSourceFacts(SourceFactsInput{Directory: "java/test/app", SourceSet: name, Files: subset})
		if err != nil {
			t.Fatal(err)
		}
		request.Facts = append(request.Facts, facts)
	}
	for _, strategy := range []Strategy{PackageStrategy(), ModuleStrategy(), SCCStrategy()} {
		plan, err := strategy.Plan(request)
		if err != nil {
			t.Fatal(err)
		}
		for name, want := range files {
			units := sourceSet(t, plan, name).Units()
			if len(units) != 1 {
				t.Fatalf("%s units = %v, want one", name, units)
			}
			if got := units[0].Files(); !reflect.DeepEqual(got, want) {
				t.Errorf("%s files = %v, want its own subset %v", name, got, want)
			}
		}
	}
}

func TestSCCStrategyKeepsCyclesInDifferentNamedSetsSeparate(t *testing.T) {
	request := PlanRequest{Root: "m", SourceSets: []SourceSetInput{
		{Name: "main"},
		{Name: "testFixtures", Dependencies: []SourceSet{"main"}},
		{Name: "test", Dependencies: []SourceSet{"testFixtures"}},
	}, Facts: []SourceFacts{fact(t, "m/main", "main", "main", nil, nil, nil, nil, []string{"main.Main"})}}
	for _, name := range []SourceSet{"testFixtures", "test"} {
		request.Facts = append(request.Facts,
			fact(t, "m/a", name, "a", []string{"b"}, nil, nil, nil, []string{"a.A"}),
			fact(t, "m/b", name, "b", []string{"a"}, nil, nil, nil, []string{"b.B"}),
		)
	}
	plan, err := SCCStrategy().Plan(request)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []SourceSet{"testFixtures", "test"} {
		units := sourceSet(t, plan, name).Units()
		if len(units) != 1 || units[0].SourceSet() != name {
			t.Fatalf("%s units = %v, want one unit owned by that set", name, units)
		}
		if got, want := factDirectories(units[0].Facts()), []string{"m/a", "m/b"}; !reflect.DeepEqual(got, want) {
			t.Errorf("%s directories = %v, want %v", name, got, want)
		}
	}
	if got := len(plan.Units()); got != 3 {
		t.Errorf("unit count = %d, want 3", got)
	}
}

func TestSourceSetGraphsAreImmutableAndDeterministic(t *testing.T) {
	sets := []SourceSetInput{
		{Name: "test", Dependencies: []SourceSet{"testFixtures", "main", "main"}},
		{Name: "testFixtures", Dependencies: []SourceSet{"main"}},
		{Name: "main"},
	}
	request := PlanRequest{SourceSets: sets}
	plan, err := ModuleStrategy().Plan(request)
	if err != nil {
		t.Fatal(err)
	}
	if got := sets[0].Dependencies; !reflect.DeepEqual(got, []SourceSet{"testFixtures", "main", "main"}) {
		t.Errorf("input dependencies changed: %v", got)
	}
	want, err := ModuleStrategy().Plan(PlanRequest{SourceSets: []SourceSetInput{
		{Name: "main"},
		{Name: "testFixtures", Dependencies: []SourceSet{"main"}},
		{Name: "test", Dependencies: []SourceSet{"main", "testFixtures"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	sets[0].Dependencies[0] = "changed"
	sets[1] = SourceSetInput{}
	plan.SourceSets()[0] = SourceSetPlan{}
	sourceSet(t, plan, "test").Dependencies()[0] = "changed"
	plan.SourceSets()[1].Dependencies()[0] = "also-changed"
	if !reflect.DeepEqual(plan, want) {
		t.Errorf("plan = %v, want immutable canonical graph %v", plan, want)
	}
}

func TestStrategiesRejectInvalidSourceSetGraphsAndUndeclaredOwners(t *testing.T) {
	for _, tc := range []struct {
		name    string
		request PlanRequest
	}{
		{"empty-name", PlanRequest{SourceSets: []SourceSetInput{{}}}},
		{"ambiguous-name", PlanRequest{SourceSets: []SourceSetInput{{Name: "main:other"}}}},
		{"duplicate-name", PlanRequest{SourceSets: []SourceSetInput{{Name: "test"}, {Name: "test"}}}},
		{"unknown-dependency", PlanRequest{SourceSets: []SourceSetInput{{Name: "test", Dependencies: []SourceSet{"absent"}}}}},
		{"self-dependency", PlanRequest{SourceSets: []SourceSetInput{{Name: "test", Dependencies: []SourceSet{"test"}}}}},
		{"cycle", PlanRequest{SourceSets: []SourceSetInput{
			{Name: "a", Dependencies: []SourceSet{"b"}},
			{Name: "b", Dependencies: []SourceSet{"c"}},
			{Name: "c", Dependencies: []SourceSet{"a"}},
		}}},
		{"undeclared-source-owner", PlanRequest{Facts: []SourceFacts{fact(t, "src", "main", "app", nil, nil, nil, nil, nil)}}},
		{"undeclared-resource-owner", PlanRequest{Resources: []ResourceFacts{resource(t, "assets", "main", "assets/data.json")}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, strategy := range []Strategy{PackageStrategy(), ModuleStrategy(), SCCStrategy()} {
				if _, err := strategy.Plan(tc.request); err == nil {
					t.Error("Plan() accepted an invalid source set graph")
				}
			}
		})
	}
}

func sourceSet(t *testing.T, plan CompilationPlan, name SourceSet) SourceSetPlan {
	t.Helper()
	set, ok := plan.SourceSet(name)
	if !ok {
		t.Fatalf("source set %q not found", name)
	}
	return set
}
