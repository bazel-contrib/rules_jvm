// Package candidates selects JVM owners from evidence supplied by resolvers.
package candidates

import (
	"fmt"
	"sort"
	"strings"

	"github.com/bazelbuild/bazel-gazelle/label"
	"github.com/bazelbuild/bazel-gazelle/resolve"
)

// Evidence orders full class ownership ahead of enclosing-class and package fallbacks.
type Evidence uint8

const (
	Exact Evidence = iota
	EnclosingClass
	Package
)

// Candidate retains Gazelle's ownership facts alongside the strength of the match.
type Candidate struct {
	Match    resolve.FindResult
	Evidence Evidence
}

// Selection retains the owner even when its dependency would be a self import.
type Selection struct {
	Owner      resolve.FindResult
	Dependency label.Label
}

// AmbiguityError retains the distinct owners in label order.
type AmbiguityError struct {
	Symbol string
	Owners []resolve.FindResult
}

func (e *AmbiguityError) Error() string {
	owners := make([]string, len(e.Owners))
	for i, owner := range e.Owners {
		owners[i] = owner.Label.String()
	}
	return fmt.Sprintf("multiple JVM owners for %s: %s", e.Symbol, strings.Join(owners, ", "))
}

// Select compares all supplied owners without giving any resolver precedence.
// Callers must distinguish full class matches from fallbacks before selection.
// Only the strongest available evidence participates in an ambiguity.
func Select(symbol string, candidates []Candidate, repoName string, from label.Label) (Selection, error) {
	strongest := Package
	for _, candidate := range candidates {
		if candidate.Match.Label != label.NoLabel && candidate.Evidence < strongest {
			strongest = candidate.Evidence
		}
	}

	embedsByOwner := make(map[label.Label]map[label.Label]struct{})
	for _, candidate := range candidates {
		if candidate.Match.Label == label.NoLabel || candidate.Evidence != strongest {
			continue
		}
		owner := canonicalLabel(candidate.Match.Label, repoName, from)
		if _, found := embedsByOwner[owner]; !found {
			embedsByOwner[owner] = make(map[label.Label]struct{})
		}
	}

	// Embedding is an owner fact, independent of the strength of a symbol match.
	for _, candidate := range candidates {
		embeds, retained := embedsByOwner[canonicalLabel(candidate.Match.Label, repoName, from)]
		if !retained {
			continue
		}
		for _, embed := range candidate.Match.Embeds {
			if embed != label.NoLabel {
				embeds[canonicalLabel(embed, repoName, from)] = struct{}{}
			}
		}
	}

	owners := make([]resolve.FindResult, 0, len(embedsByOwner))
	for owner, embeds := range embedsByOwner {
		owners = append(owners, resolve.FindResult{Label: owner, Embeds: sortedLabels(embeds)})
	}
	sort.Slice(owners, func(i, j int) bool { return owners[i].Label.String() < owners[j].Label.String() })
	if len(owners) == 0 {
		return Selection{}, nil
	}
	if len(owners) > 1 {
		return Selection{}, &AmbiguityError{Symbol: symbol, Owners: owners}
	}

	selected := Selection{Owner: owners[0], Dependency: owners[0].Label}
	if selected.Owner.IsSelfImport(canonicalLabel(from, repoName, from)) {
		selected.Dependency = label.NoLabel
	}
	return selected, nil
}

func canonicalLabel(l label.Label, repoName string, from label.Label) label.Label {
	l = l.Abs(from.Repo, from.Pkg)
	if l.Repo == repoName || l.Repo == from.Repo {
		l.Repo = ""
		l.Canonical = false
	}
	return l
}

func sortedLabels(labels map[label.Label]struct{}) []label.Label {
	var result []label.Label
	for l := range labels {
		result = append(result, l)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].String() < result[j].String() })
	return result
}
