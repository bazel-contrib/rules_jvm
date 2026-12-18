package compilation

import (
	"testing"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
)

func TestDefaultImportSamePackageCandidateEdgesRequireExactDeclaration(t *testing.T) {
	t.Parallel()

	pResult := types.NewClassName(types.NewPackageName("p"), "Result")
	pOther := types.NewClassName(types.NewPackageName("p"), "Other")

	consumer := mustNewFacts(t, SourceFactsInput{
		Directory:                       "m/b",
		SourceSet:                       Production,
		Files:                           []string{"m/b/Echo.kt"},
		PackageName:                     types.NewPackageName("p"),
		DefaultImportSamePackageClasses: []types.ClassName{pResult},
	})

	t.Run("exact declaration creates edge", func(t *testing.T) {
		t.Parallel()
		declarer := mustNewFacts(t, SourceFactsInput{
			Directory:       "m/a",
			SourceSet:       Production,
			Files:           []string{"m/a/Result.kt"},
			PackageName:     types.NewPackageName("p"),
			DeclaredClasses: []types.ClassName{pResult},
		})
		edges := mustPlanPackageEdges(t, declarer, consumer)
		if len(edges) != 1 {
			t.Fatalf("edges with exact declaration = %v, want 1 edge", edges)
		}
		if edges[0].From() != "production:b" || edges[0].To() != "production:a" {
			t.Fatalf("edge = %v, want production:b -> production:a", edges[0])
		}
	})

	t.Run("missing declaration does not fall back to package", func(t *testing.T) {
		t.Parallel()
		nonDeclarer := mustNewFacts(t, SourceFactsInput{
			Directory:       "m/a",
			SourceSet:       Production,
			Files:           []string{"m/a/Other.kt"},
			PackageName:     types.NewPackageName("p"),
			DeclaredClasses: []types.ClassName{pOther},
		})
		edges := mustPlanPackageEdges(t, nonDeclarer, consumer)
		if len(edges) != 0 {
			t.Fatalf("edges without exact declaration = %v, want none", edges)
		}
	})
}

func mustNewFacts(t *testing.T, input SourceFactsInput) SourceFacts {
	t.Helper()
	facts, err := NewSourceFacts(input)
	if err != nil {
		t.Fatal(err)
	}
	return facts
}

func mustPlanPackageEdges(t *testing.T, facts ...SourceFacts) []DependencyEdge {
	t.Helper()
	plan, err := PackageStrategy().Plan(PlanRequest{
		Root:       "m",
		SourceSets: []SourceSetInput{{Name: Production}},
		Facts:      facts,
	})
	if err != nil {
		t.Fatal(err)
	}
	return plan.Edges()
}
