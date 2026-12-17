package provider

import (
	"fmt"
	"slices"
	"strings"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/bazelbuild/bazel-gazelle/label"
)

// Registry is an immutable ownership snapshot. Its zero value is empty.
// Lookups retain each distinct owner once, in label order, for later
// ambiguity diagnosis.
// The registry does not apply source-set visibility, embed closure, identity
// reconciliation or fallback.
type Registry struct {
	providers []Provider
	byLabel   map[string]Provider
	byClass   map[string][]Provider
	byPackage map[string][]Provider
}

// NewRegistry accepts one validated record per label. Duplicate labels are
// rejected even when identical, so producer overlap cannot silently lose facts.
func NewRegistry(providers []Provider) (Registry, error) {
	r := Registry{
		providers: slices.Clone(providers),
		byLabel:   make(map[string]Provider, len(providers)),
		byClass:   make(map[string][]Provider),
		byPackage: make(map[string][]Provider),
	}
	slices.SortFunc(r.providers, func(a, b Provider) int { return strings.Compare(a.Label().String(), b.Label().String()) })
	for _, p := range r.providers {
		if p.Label().Name == "" {
			return Registry{}, fmt.Errorf("provider registry: uninitialised record")
		}
		key := p.Label().String()
		if _, exists := r.byLabel[key]; exists {
			return Registry{}, fmt.Errorf("provider registry: duplicate label %s", key)
		}
		r.byLabel[key] = p
		for _, pkg := range p.input.Packages {
			r.byPackage[pkg.Name] = append(r.byPackage[pkg.Name], p)
		}
		seenClasses := make(map[string]bool)
		for _, classes := range [][]types.ClassName{p.input.TopLevelClasses, p.input.NestedClasses} {
			for _, class := range classes {
				key := class.FullyQualifiedClassName()
				if seenClasses[key] {
					continue
				}
				seenClasses[key] = true
				r.byClass[key] = append(r.byClass[key], p)
			}
		}
	}
	return r, nil
}

func (r Registry) Providers() []Provider { return slices.Clone(r.providers) }

func (r Registry) Provider(l label.Label) (Provider, bool) {
	p, found := r.byLabel[l.String()]
	return p, found
}

// ProvidersForClass performs an exact lookup, including nested classes.
// Outer-class and package fallback are the caller's responsibility.
func (r Registry) ProvidersForClass(c types.ClassName) []Provider {
	return slices.Clone(r.byClass[c.FullyQualifiedClassName()])
}

func (r Registry) ProvidersForPackage(p types.PackageName) []Provider {
	return slices.Clone(r.byPackage[p.Name])
}
