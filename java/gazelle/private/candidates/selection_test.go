package candidates

import (
	"errors"
	"reflect"
	"testing"

	"github.com/bazelbuild/bazel-gazelle/label"
	"github.com/bazelbuild/bazel-gazelle/resolve"
)

func TestExactOwnersFromDifferentResolversRemainAmbiguous(t *testing.T) {
	local := candidate("//src:owner", Exact)
	cross := candidate("//generated:owner", Exact)
	maven := candidate("@maven//:owner", Exact)
	for _, tc := range []struct {
		name   string
		owners []Candidate
	}{
		{"local and CrossResolver", []Candidate{local, cross}},
		{"local and Maven", []Candidate{local, maven}},
		{"CrossResolver and Maven", []Candidate{cross, maven}},
		{"all resolvers", []Candidate{local, cross, maven}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selected, err := Select("example.Library", tc.owners, "workspace", label.New("", "app", "lib"))
			var ambiguity *AmbiguityError
			if !errors.As(err, &ambiguity) || len(ambiguity.Owners) != len(tc.owners) {
				t.Fatalf("error = %v, want every distinct owner", err)
			}
			if !reflect.DeepEqual(selected, Selection{}) {
				t.Errorf("ambiguous selection = %+v, want no selected owner", selected)
			}
		})
	}
}

func TestDuplicateOwnersMergeCanonicalGazelleFactsWithoutMutatingInputs(t *testing.T) {
	from := label.New("workspace", "src", "consumer")
	owners := []Candidate{
		{Match: resolve.FindResult{Label: mustLabel(":owner"), Embeds: []label.Label{mustLabel(":z"), mustLabel("@workspace//src:a")}}},
		{Match: resolve.FindResult{Label: mustLabel("//src:owner"), Embeds: []label.Label{mustLabel("//src:z")}}},
		{Match: resolve.FindResult{Label: mustLabel("@@workspace//src:owner"), Embeds: []label.Label{mustLabel("//src:b")}}},
	}
	want := Selection{
		Owner:      resolve.FindResult{Label: mustLabel("//src:owner"), Embeds: []label.Label{mustLabel("//src:a"), mustLabel("//src:b"), mustLabel("//src:z")}},
		Dependency: mustLabel("//src:owner"),
	}
	for _, order := range permutations(owners) {
		selected, err := Select("example.Library", order, "workspace", from)
		if err != nil || !reflect.DeepEqual(selected, want) {
			t.Fatalf("selection = %+v, %v, want %+v", selected, err, want)
		}
		selected.Owner.Embeds[0] = label.NoLabel
	}
	if got := owners[0].Match.Embeds[0]; got != mustLabel(":z") {
		t.Errorf("input embed changed to %s", got)
	}
}

func TestSelfOwnerDoesNotHideCompetingExactOwner(t *testing.T) {
	from := label.New("workspace", "src", "owner")
	for _, other := range []string{"//src:other", "@maven//:owner"} {
		_, err := Select("example.Library", []Candidate{candidate(":owner", Exact), candidate(other, Exact)}, "workspace", from)
		var ambiguity *AmbiguityError
		if !errors.As(err, &ambiguity) || len(ambiguity.Owners) != 2 {
			t.Errorf("self and %s: error = %v, want ambiguity", other, err)
		}
	}
}

func TestUniqueSelfOwnerSuppressesDependencyAfterSelection(t *testing.T) {
	for _, tc := range []struct {
		name  string
		owner resolve.FindResult
	}{
		{"direct self", resolve.FindResult{Label: mustLabel("@workspace//src:consumer")}},
		{"embedded self", resolve.FindResult{Label: mustLabel("//src:wrapper"), Embeds: []label.Label{mustLabel("@workspace//src:consumer")}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selected, err := Select("example.Library", []Candidate{{Match: tc.owner}}, "workspace", label.New("", "src", "consumer"))
			if err != nil || selected.Owner.Label == label.NoLabel || selected.Dependency != label.NoLabel {
				t.Fatalf("selection = %+v, %v, want retained self owner and no dependency", selected, err)
			}
		})
	}
}

func TestWeakerEvidencePreservesSelectedOwnersEmbeds(t *testing.T) {
	from := label.New("workspace", "src", "consumer")
	want := Selection{Owner: resolve.FindResult{
		Label:  mustLabel("//src:wrapper"),
		Embeds: []label.Label{mustLabel("//src:consumer")},
	}}
	for _, evidence := range []Evidence{EnclosingClass, Package} {
		owners := []Candidate{
			candidate("//src:wrapper", Exact),
			{Match: resolve.FindResult{Label: mustLabel("@workspace//src:wrapper"), Embeds: []label.Label{from}}, Evidence: evidence},
			{Match: resolve.FindResult{Label: mustLabel("//src:other"), Embeds: []label.Label{mustLabel("//src:unrelated")}}, Evidence: Package},
		}
		for _, order := range permutations(owners) {
			selected, err := Select("example.Library", order, "workspace", from)
			if err != nil || !reflect.DeepEqual(selected, want) {
				t.Fatalf("evidence %v: selection = %+v, %v, want %+v", evidence, selected, err, want)
			}
		}
	}
}

func TestFullClassOwnershipOutranksEnclosingClassAndPackageFallbacks(t *testing.T) {
	for _, exact := range []string{"//local:nested", "//generated:nested", "@maven//:nested"} {
		owners := []Candidate{candidate("@maven//:outer", EnclosingClass), candidate("//src:package", Package), candidate(exact, Exact)}
		for _, order := range permutations(owners) {
			selected, err := Select("example.Outer.Inner", order, "workspace", label.New("", "app", "consumer"))
			if err != nil || selected.Dependency != mustLabel(exact) {
				t.Errorf("selection = %+v, %v, want exact owner %s", selected, err, exact)
			}
		}
	}
}

func TestAmbiguousExactOwnersDoNotFallBackToAWeakerOwner(t *testing.T) {
	owners := []Candidate{candidate("//src:a", Exact), candidate("//src:b", Exact), candidate("@maven//:package", Package)}
	_, err := Select("example.Library", owners, "workspace", label.New("", "app", "consumer"))
	var ambiguity *AmbiguityError
	if !errors.As(err, &ambiguity) || len(ambiguity.Owners) != 2 {
		t.Fatalf("error = %v, want only the two exact owners", err)
	}
}

func TestFallbackOwnersAreSelectedOnlyWithoutStrongerEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		owners []Candidate
		want   string
	}{
		{"enclosing before package", []Candidate{candidate("//src:package", Package), candidate("@maven//:outer", EnclosingClass)}, "@maven//:outer"},
		{"package only", []Candidate{candidate("//src:package", Package)}, "//src:package"},
		{"missing exact owner", []Candidate{{Match: resolve.FindResult{Label: label.NoLabel}}, candidate("//src:package", Package)}, "//src:package"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selected, err := Select("example.Outer.Inner", tc.owners, "workspace", label.New("", "app", "consumer"))
			if err != nil || selected.Dependency != mustLabel(tc.want) {
				t.Fatalf("selection = %+v, %v, want fallback owner %s", selected, err, tc.want)
			}
		})
	}
}

func TestExternalRepositoryIdentitiesRemainDistinct(t *testing.T) {
	owners := []Candidate{candidate("//src:owner", Exact), candidate("@other//src:owner", Exact), candidate("@@other//src:owner", Exact)}
	_, err := Select("example.Library", owners, "workspace", label.New("workspace", "app", "consumer"))
	var ambiguity *AmbiguityError
	if !errors.As(err, &ambiguity) || len(ambiguity.Owners) != 3 {
		t.Fatalf("error = %v, want distinct local, apparent and canonical external owners", err)
	}
}

func TestAmbiguityDiagnosticsAndFactsAreStableAcrossInputOrder(t *testing.T) {
	owners := []Candidate{
		candidate("@maven//:owner", Exact),
		candidate("//src:owner", Exact),
		{Match: resolve.FindResult{Label: mustLabel("@workspace//src:owner"), Embeds: []label.Label{mustLabel("//src:embed")}}, Evidence: Package},
	}
	want := &AmbiguityError{Symbol: "example.Library", Owners: []resolve.FindResult{
		{Label: mustLabel("//src:owner"), Embeds: []label.Label{mustLabel("//src:embed")}},
		{Label: mustLabel("@maven//:owner")},
	}}
	for _, order := range permutations(owners) {
		_, err := Select("example.Library", order, "workspace", label.New("", "app", "consumer"))
		if !reflect.DeepEqual(err, want) {
			t.Fatalf("error = %#v, want %#v", err, want)
		}
		if got, expected := err.Error(), "multiple JVM owners for example.Library: //src:owner, @maven//:owner"; got != expected {
			t.Errorf("diagnostic = %q, want %q", got, expected)
		}
	}
}

func TestMissingOwnersReturnNoSelection(t *testing.T) {
	for _, owners := range [][]Candidate{nil, {{Match: resolve.FindResult{Label: label.NoLabel}}}} {
		selected, err := Select("example.Library", owners, "workspace", label.New("", "app", "consumer"))
		if err != nil || !reflect.DeepEqual(selected, Selection{}) {
			t.Errorf("selection = %+v, %v, want no selection", selected, err)
		}
	}
}

func candidate(raw string, evidence Evidence) Candidate {
	return Candidate{Match: resolve.FindResult{Label: mustLabel(raw)}, Evidence: evidence}
}

func mustLabel(raw string) label.Label {
	l, err := label.Parse(raw)
	if err != nil {
		panic(err)
	}
	return l
}

func permutations(owners []Candidate) [][]Candidate {
	if len(owners) == 0 {
		return [][]Candidate{nil}
	}
	var result [][]Candidate
	for i, owner := range owners {
		rest := append([]Candidate{}, owners[:i]...)
		rest = append(rest, owners[i+1:]...)
		for _, tail := range permutations(rest) {
			result = append(result, append([]Candidate{owner}, tail...))
		}
	}
	return result
}
