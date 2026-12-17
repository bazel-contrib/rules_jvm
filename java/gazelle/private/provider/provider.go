// Package provider records immutable JVM ownership facts for later resolution.
package provider

import (
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/compilation"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/bazelbuild/bazel-gazelle/label"
)

// Provenance distinguishes source declarations from generated declarations.
type Provenance uint8

const (
	Source Provenance = iota + 1
	Generated
)

// ComponentID is caller-supplied membership, not a computed component closure.
// An empty identity means membership has not been assigned.
type ComponentID string

// KotlinIdentity records a supplied logical module identity for a compilation
// or wrapper. It does not establish that the target invokes the Kotlin compiler.
// Later layers validate identity conflicts and the underlying compilation.
type KotlinIdentity string

// ModuleNameSeed records the compiler's own input, before associates inherit an
// effective identity. An empty seed means the producer has not supplied one.
type ModuleNameSeed struct {
	Name       string
	Provenance string
}

// ProviderInput contains facts about one rule. Packages and class declarations
// describe exact ownership; PublicAPIClasses describes referenced types and
// does not establish ownership. Collections are treated as sets.
// The class collections supply declaration shape; ClassName may infer it
// incorrectly from capitalisation.
type ProviderInput struct {
	Label     label.Label
	SourceSet compilation.SourceSet
	// Kind is the semantic rule kind before map_kind or alias_kind rewriting.
	Kind             string
	Provenance       Provenance
	Packages         []types.PackageName
	TopLevelClasses  []types.ClassName
	NestedClasses    []types.ClassName
	PublicAPIClasses []types.ClassName
	// Embeds records direct edges without copying the embedded target's symbols.
	// Targets may be outside the registry snapshot; closure belongs to later layers.
	Embeds      []label.Label
	ComponentID ComponentID
	// DirectKotlinCompilation is a fact supplied by the producer. A wrapper may
	// have a Kotlin kind and identity without invoking the Kotlin compiler itself.
	DirectKotlinCompilation bool
	HasInternalDeclarations bool
	KotlinIdentity          KotlinIdentity
	ModuleNameSeed          ModuleNameSeed
}

// Provider is an immutable snapshot. Its zero value is not a valid record.
type Provider struct{ input ProviderInput }

// NewProvider validates and copies input. SourceSet follows compilation's named
// source-set contract and does not infer test ownership from paths or rule kinds.
func NewProvider(input ProviderInput) (Provider, error) {
	if !absoluteLabel(input.Label) {
		return Provider{}, fmt.Errorf("provider: label %q must be absolute with a target name", input.Label)
	}
	if input.SourceSet == "" || strings.TrimSpace(string(input.SourceSet)) != string(input.SourceSet) || strings.Contains(string(input.SourceSet), ":") {
		return Provider{}, fmt.Errorf("provider %s: invalid source set %q", input.Label, input.SourceSet)
	}
	if input.Kind == "" || !exactSymbol(input.Kind) || strings.Contains(input.Kind, "*") || strings.IndexFunc(input.Kind, unicode.IsSpace) >= 0 {
		return Provider{}, fmt.Errorf("provider %s: invalid semantic kind %q", input.Label, input.Kind)
	}
	if input.Provenance != Source && input.Provenance != Generated {
		return Provider{}, fmt.Errorf("provider %s: invalid provenance %d", input.Label, input.Provenance)
	}
	for _, pkg := range input.Packages {
		// The empty package name denotes the JVM default package.
		if !exactSymbol(pkg.Name) {
			return Provider{}, fmt.Errorf("provider %s: invalid package %q", input.Label, pkg.Name)
		}
	}
	if err := validateClasses(input.TopLevelClasses, "top-level"); err != nil {
		return Provider{}, fmt.Errorf("provider %s: %w", input.Label, err)
	}
	if err := validateClasses(input.NestedClasses, "nested"); err != nil {
		return Provider{}, fmt.Errorf("provider %s: %w", input.Label, err)
	}
	if err := validateClasses(input.PublicAPIClasses, "API"); err != nil {
		return Provider{}, fmt.Errorf("provider %s: %w", input.Label, err)
	}
	for _, embed := range input.Embeds {
		if !absoluteLabel(embed) {
			return Provider{}, fmt.Errorf("provider %s: embedded label %q must be absolute with a target name", input.Label, embed)
		}
		if embed.String() == input.Label.String() {
			return Provider{}, fmt.Errorf("provider %s: cannot embed itself", input.Label)
		}
	}
	input.Packages = canonicalSet(input.Packages, packageKey)
	input.TopLevelClasses = canonicalSet(input.TopLevelClasses, classKey)
	input.NestedClasses = canonicalSet(input.NestedClasses, classKey)
	input.PublicAPIClasses = canonicalSet(input.PublicAPIClasses, classKey)
	input.Embeds = canonicalSet(input.Embeds, labelKey)
	return Provider{input: input}, nil
}

func (p Provider) Label() label.Label                  { return p.input.Label }
func (p Provider) SourceSet() compilation.SourceSet    { return p.input.SourceSet }
func (p Provider) Kind() string                        { return p.input.Kind }
func (p Provider) Provenance() Provenance              { return p.input.Provenance }
func (p Provider) Packages() []types.PackageName       { return slices.Clone(p.input.Packages) }
func (p Provider) TopLevelClasses() []types.ClassName  { return slices.Clone(p.input.TopLevelClasses) }
func (p Provider) NestedClasses() []types.ClassName    { return slices.Clone(p.input.NestedClasses) }
func (p Provider) PublicAPIClasses() []types.ClassName { return slices.Clone(p.input.PublicAPIClasses) }
func (p Provider) Embeds() []label.Label               { return slices.Clone(p.input.Embeds) }
func (p Provider) ComponentID() ComponentID            { return p.input.ComponentID }
func (p Provider) DirectKotlinCompilation() bool       { return p.input.DirectKotlinCompilation }
func (p Provider) HasInternalDeclarations() bool       { return p.input.HasInternalDeclarations }
func (p Provider) KotlinIdentity() KotlinIdentity      { return p.input.KotlinIdentity }
func (p Provider) ModuleNameSeed() ModuleNameSeed      { return p.input.ModuleNameSeed }

func validateClasses(classes []types.ClassName, collection string) error {
	for _, class := range classes {
		name := class.FullyQualifiedClassName()
		if class.BareOuterClassName() == "" || !exactSymbol(name) {
			return fmt.Errorf("invalid %s class %q", collection, name)
		}
	}
	return nil
}

func absoluteLabel(l label.Label) bool {
	if l.Relative || l.Name == "" {
		return false
	}
	parsed, err := label.Parse(l.String())
	return err == nil && parsed == l
}

func exactSymbol(name string) bool {
	return !strings.ContainsAny(name, "/:\r\n")
}

func canonicalSet[T any](values []T, key func(T) string) []T {
	result := slices.Clone(values)
	slices.SortFunc(result, func(a, b T) int { return strings.Compare(key(a), key(b)) })
	return slices.CompactFunc(result, func(a, b T) bool { return key(a) == key(b) })
}

func packageKey(p types.PackageName) string { return p.Name }
func classKey(c types.ClassName) string     { return c.FullyQualifiedClassName() }
func labelKey(l label.Label) string         { return l.String() }
