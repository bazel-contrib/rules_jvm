// Package component records labelled JVM relationships without applying
// dependency selection, visibility or Kotlin friendship policy.
package component

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/provider"
	"github.com/bazelbuild/bazel-gazelle/label"
)

type EdgeKind uint8

const (
	Containment EdgeKind = iota + 1
	Export
	ReExport
	Dependency
	PublicAPI
	Runtime
	Associate
	Embed
)

// Edge records a directed relationship. Containment runs from boundary to
// member; other edges run from the referring target to the referenced target.
// Edge kinds are independent: none implies another.
type Edge struct {
	From label.Label
	To   label.Label
	Kind EdgeKind
}

type BuildRequest struct {
	RepoName string
	Registry provider.Registry
	Edges    []Edge
}

// Index is an immutable relationship snapshot. Its zero value is empty.
// Providers retain their original facts; graph labels use local spelling for
// the current repository and preserve other repository identities.
type Index struct {
	repoName  string
	registry  provider.Registry
	providers map[label.Label]label.Label
	edges     []Edge
	from      map[label.Label][]Edge
	owners    map[label.Label]label.Label
}

// Build copies explicit edges and the registry's direct embed facts. It does
// not infer containment, compiler targets or identity from other relationships.
func Build(request BuildRequest) (Index, error) {
	index := Index{
		repoName:  request.RepoName,
		registry:  request.Registry,
		providers: make(map[label.Label]label.Label),
		from:      make(map[label.Label][]Edge),
		owners:    make(map[label.Label]label.Label),
	}
	edges := slices.Clone(request.Edges)
	for _, p := range request.Registry.Providers() {
		key := normaliseLabel(p.Label(), request.RepoName)
		if previous, found := index.providers[key]; found {
			return Index{}, fmt.Errorf("component: duplicate provider %s (%s and %s)", key, previous, p.Label())
		}
		index.providers[key] = p.Label()
		for _, embedded := range p.Embeds() {
			edges = append(edges, Edge{From: p.Label(), To: embedded, Kind: Embed})
		}
	}
	var err error
	index.edges, err = canonicalEdges(edges, request.RepoName)
	if err != nil {
		return Index{}, err
	}
	for _, edge := range index.edges {
		index.from[edge.From] = append(index.from[edge.From], edge)
		if edge.Kind != Containment {
			continue
		}
		if previous, found := index.owners[edge.To]; found && previous != edge.From {
			return Index{}, fmt.Errorf("component: member %s has conflicting containment: %s and %s", edge.To, previous, edge.From)
		}
		index.owners[edge.To] = edge.From
	}
	return index, nil
}

// Registry remains the exact declaration authority. Graph relationships do
// not advertise referenced or embedded declarations under another owner.
func (i Index) Registry() provider.Registry { return i.registry }

func (i Index) Provider(l label.Label) (provider.Provider, bool) {
	original, found := i.providers[normaliseLabel(l, i.repoName)]
	if !found {
		return provider.Provider{}, false
	}
	return i.registry.Provider(original)
}

func (i Index) Edges() []Edge { return slices.Clone(i.edges) }

func (i Index) EdgesFrom(l label.Label) []Edge {
	return slices.Clone(i.from[normaliseLabel(l, i.repoName)])
}

// Members returns direct explicit containment only, in label order.
func (i Index) Members(boundary label.Label) []label.Label {
	var members []label.Label
	for _, edge := range i.from[normaliseLabel(boundary, i.repoName)] {
		if edge.Kind == Containment {
			members = append(members, edge.To)
		}
	}
	return members
}

func (i Index) BoundaryForMember(member label.Label) (label.Label, bool) {
	owner, found := i.owners[normaliseLabel(member, i.repoName)]
	return owner, found
}

// EmbedClosure follows explicit embeds only, including targets outside the
// registry. The starting label is excluded, even when reached through a cycle.
func (i Index) EmbedClosure(l label.Label) []label.Label {
	root := normaliseLabel(l, i.repoName)
	seen := map[label.Label]bool{root: true}
	pending := []label.Label{root}
	var result []label.Label
	for len(pending) != 0 {
		current := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		for _, edge := range i.from[current] {
			if edge.Kind != Embed || seen[edge.To] {
				continue
			}
			seen[edge.To] = true
			result = append(result, edge.To)
			pending = append(pending, edge.To)
		}
	}
	slices.SortFunc(result, compareLabels)
	return result
}

func normaliseLabel(l label.Label, repoName string) label.Label {
	if l.Repo == "" || l.Repo == repoName {
		l.Repo = ""
		l.Canonical = false
	}
	return l
}

func absoluteLabel(l label.Label) bool {
	if l.Relative || l.Name == "" {
		return false
	}
	parsed, err := label.Parse(l.String())
	return err == nil && parsed == l
}

func canonicalEdges(input []Edge, repoName string) ([]Edge, error) {
	edges := slices.Clone(input)
	for n, edge := range edges {
		if !absoluteLabel(edge.From) || !absoluteLabel(edge.To) {
			return nil, fmt.Errorf("component: edge %s -> %s requires absolute labels with target names", edge.From, edge.To)
		}
		if edge.Kind < Containment || edge.Kind > Embed {
			return nil, fmt.Errorf("component: edge %s -> %s has invalid kind %d", edge.From, edge.To, edge.Kind)
		}
		edges[n].From = normaliseLabel(edge.From, repoName)
		edges[n].To = normaliseLabel(edge.To, repoName)
	}
	slices.SortFunc(edges, func(a, b Edge) int {
		if result := compareLabels(a.From, b.From); result != 0 {
			return result
		}
		if result := cmp.Compare(a.Kind, b.Kind); result != 0 {
			return result
		}
		return compareLabels(a.To, b.To)
	})
	return slices.Compact(edges), nil
}

func compareLabels(a, b label.Label) int { return cmp.Compare(a.String(), b.String()) }
