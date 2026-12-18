package types

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/sorted_set"
)

type PackageName struct {
	Name string
}

func NewPackageName(name string) PackageName {
	return PackageName{
		Name: name,
	}
}

func PackageNameLess(l, r PackageName) bool {
	return l.Name < r.Name
}

func PackageNamesHasPrefix(whole, prefix PackageName) bool {
	return whole.Name == prefix.Name || strings.HasPrefix(whole.Name, prefix.Name+".")
}

type ClassName struct {
	packageName PackageName
	/// bareOuterClassName is the top-most class. i.e. for `com.example.OuterClass.InnerClass.EvenMoreInnerClass`, this will be `OuterClass`.
	bareOuterClassName string
	/// innerClassNames contains all of the class-names nested inside bareOuterClassName, but excluding bareOuterClassName.
	/// i.e. for `com.example.OuterClass.InnerClass.EvenMoreInnerClass`, this will be ["InnerClass", "EvenMoreInnerClass"].
	innerClassNames         []string
	fullyQualifiedClassName string
}

func (c *ClassName) PackageName() PackageName {
	return c.packageName
}

func (c *ClassName) BareOuterClassName() string {
	return c.bareOuterClassName
}

func (c *ClassName) FullyQualifiedOuterClassName() string {
	if c.packageName.Name == "" {
		return c.bareOuterClassName
	}
	return c.fullyQualifiedClassName[:len(c.packageName.Name)+1+len(c.bareOuterClassName)]
}

func (c *ClassName) FullyQualifiedClassName() string {
	return c.fullyQualifiedClassName
}

// EnclosingClassNames returns candidate enclosing class names from longest
// prefix down to FullyQualifiedOuterClassName, excluding c itself. For
// non-nested names it returns nil. This preserves lookup for nested types in
// packages with uppercase segments (e.g. "com.Example.api.Widget.Builder"
// tries "com.Example.api.Widget" before falling back to "com.Example").
func (c *ClassName) EnclosingClassNames() []ClassName {
	full := c.fullyQualifiedClassName
	outer := c.FullyQualifiedOuterClassName()
	if full == outer {
		return nil
	}
	var enclosing []ClassName
	for prefix := full; ; {
		lastDot := strings.LastIndexByte(prefix, '.')
		if lastDot < 0 {
			break
		}
		prefix = prefix[:lastDot]
		if len(prefix) < len(outer) {
			break
		}
		if len(prefix) == len(outer) {
			enclosing = append(enclosing, NewClassName(c.packageName, c.bareOuterClassName))
			break
		}
		if strings.HasSuffix(prefix, ".") {
			continue
		}
		pkgDot := strings.LastIndexByte(prefix, '.')
		if pkgDot < 0 {
			enclosing = append(enclosing, NewClassName(PackageName{}, prefix))
		} else {
			enclosing = append(enclosing, NewClassName(NewPackageName(prefix[:pkgDot]), prefix[pkgDot+1:]))
		}
	}
	return enclosing
}

// CandidatePackageNames returns c.PackageName() first, followed by any longer
// dot-separated prefixes of c.FullyQualifiedClassName() from longest to
// shortest. This allows resolution to match packages containing uppercase
// segments (e.g. "com.Example.api" for "com.Example.api.Widget") without
// changing the primary PackageName() for lowercase nested types.
func (c *ClassName) CandidatePackageNames() []PackageName {
	candidates := []PackageName{c.packageName}
	full := c.fullyQualifiedClassName
	outer := c.FullyQualifiedOuterClassName()
	if full == outer {
		return candidates
	}
	for prefix := full; ; {
		lastDot := strings.LastIndexByte(prefix, '.')
		if lastDot <= len(c.packageName.Name) {
			break
		}
		prefix = prefix[:lastDot]
		if prefix == "" || strings.HasSuffix(prefix, ".") {
			continue
		}
		candidates = append(candidates, NewPackageName(prefix))
	}
	return candidates
}

func NewClassName(packageName PackageName, bareOuterClassName string) ClassName {
	fullyQualified := bareOuterClassName
	if packageName.Name != "" {
		fullyQualified = packageName.Name + "." + bareOuterClassName
	}
	return ClassName{
		packageName:             packageName,
		bareOuterClassName:      bareOuterClassName,
		fullyQualifiedClassName: fullyQualified,
	}
}

func ParseClassName(fullyQualified string) (*ClassName, error) {
	parts := strings.Split(fullyQualified, ".")
	if len(parts) == 0 {
		return nil, fmt.Errorf("failed to parse class name: empty")
	}

	indexOfOuterClassName := findOuterClassIndex(parts)
	return buildClassName(parts, indexOfOuterClassName, fullyQualified), nil
}

// ParseClassNameInPackage parses fullyQualified when knownPackage is the
// authoritative declaring package. When fullyQualified falls under knownPackage,
// its first component after knownPackage is the outer class even if knownPackage
// contains uppercase segments (e.g. "com.Example.tests.FooTest").
func ParseClassNameInPackage(fullyQualified string, knownPackage PackageName) (*ClassName, error) {
	if knownPackage.Name == "" || !strings.HasPrefix(fullyQualified, knownPackage.Name+".") {
		return ParseClassName(fullyQualified)
	}
	rest := fullyQualified[len(knownPackage.Name)+1:]
	if rest == "" {
		return ParseClassName(fullyQualified)
	}
	restParts := strings.Split(rest, ".")
	var innerClassNames []string
	if len(restParts) > 1 {
		innerClassNames = restParts[1:]
	}
	return &ClassName{
		packageName:             knownPackage,
		bareOuterClassName:      restParts[0],
		innerClassNames:         innerClassNames,
		fullyQualifiedClassName: fullyQualified,
	}, nil
}

// ParseClassNameWithPackagePrefix parses fullyQualified while preserving
// packagePrefix as a known package boundary. Unlike ParseClassNameInPackage,
// fullyQualified may belong to a subpackage of packagePrefix, so components
// after packagePrefix are still scanned for the outer class.
func ParseClassNameWithPackagePrefix(fullyQualified string, packagePrefix PackageName) (*ClassName, error) {
	if packagePrefix.Name == "" || !strings.HasPrefix(fullyQualified, packagePrefix.Name+".") {
		return ParseClassName(fullyQualified)
	}
	rest := fullyQualified[len(packagePrefix.Name)+1:]
	if rest == "" {
		return ParseClassName(fullyQualified)
	}
	restParts := strings.Split(rest, ".")
	indexOfOuterClassName := findOuterClassIndex(restParts)
	packageName := packagePrefix
	if indexOfOuterClassName > 0 {
		packageName = NewPackageName(packagePrefix.Name + "." + strings.Join(restParts[:indexOfOuterClassName], "."))
	}
	var innerClassNames []string
	if indexOfOuterClassName < len(restParts)-1 {
		innerClassNames = restParts[indexOfOuterClassName+1:]
	}
	return &ClassName{
		packageName:             packageName,
		bareOuterClassName:      restParts[indexOfOuterClassName],
		innerClassNames:         innerClassNames,
		fullyQualifiedClassName: fullyQualified,
	}, nil
}

func findOuterClassIndex(parts []string) int {
	indexOfOuterClassName := len(parts) - 1
	for i := 0; i < len(parts); i++ {
		runes := []rune(parts[i])
		if len(runes) == 0 {
			// Anonymous inner classes may end with an empty component.
			continue
		} else if unicode.IsUpper(runes[0]) {
			indexOfOuterClassName = i
			break
		}
	}
	return indexOfOuterClassName
}

func buildClassName(parts []string, indexOfOuterClassName int, fullyQualified string) *ClassName {
	packageName := NewPackageName(strings.Join(parts[:indexOfOuterClassName], "."))

	var innerClassNames []string
	if indexOfOuterClassName < (len(parts) - 1) {
		innerClassNames = parts[indexOfOuterClassName+1:]
	}

	return &ClassName{
		packageName:             packageName,
		bareOuterClassName:      parts[indexOfOuterClassName],
		innerClassNames:         innerClassNames,
		fullyQualifiedClassName: fullyQualified,
	}
}

func ClassNameLess(l, r ClassName) bool {
	return l.FullyQualifiedClassName() < r.FullyQualifiedClassName()
}

type ResolveInput struct {
	PackageNames                            *sorted_set.SortedSet[PackageName]
	ImportedPackageNames                    *sorted_set.SortedSet[PackageName]
	ImportedClasses                         *sorted_set.SortedSet[ClassName]
	ExportedPackageNames                    *sorted_set.SortedSet[PackageName]
	ExportedClassNames                      *sorted_set.SortedSet[ClassName]
	DefaultImportSamePackageClasses         *sorted_set.SortedSet[ClassName]
	DefaultImportSamePackageExportedClasses *sorted_set.SortedSet[ClassName]
	AnnotationProcessors                    *sorted_set.SortedSet[ClassName]
}

type ResolvableJavaPackage struct {
	packageName PackageName
	isTestOnly  bool
	isTestSuite bool
}

func NewResolvableJavaPackage(packageName PackageName, isTestOnly, isTestSuite bool) *ResolvableJavaPackage {
	return &ResolvableJavaPackage{
		packageName: packageName,
		isTestOnly:  isTestOnly,
		isTestSuite: isTestSuite,
	}
}

func (r *ResolvableJavaPackage) PackageName() PackageName {
	return r.packageName
}

func (r *ResolvableJavaPackage) String() string {
	s := r.packageName.Name
	if r.isTestOnly {
		s += "!testonly"
	}
	if r.isTestSuite {
		s += "!testsuite"
	}
	return s
}

func ParseResolvableJavaPackage(s string) (*ResolvableJavaPackage, error) {
	parts := strings.Split(s, "!")
	if len(parts) > 2 {
		return nil, fmt.Errorf("want 1 or 2 parts separated by !, got: %q", s)
	}
	packageName := NewPackageName(parts[0])
	isTestOnly := false
	isTestSuite := false
	for _, part := range parts[1:] {
		if part == "testonly" {
			isTestOnly = true
		} else if part == "testsuite" {
			isTestSuite = true
		} else {
			return nil, fmt.Errorf("saw unrecognized tag %s", part)
		}
	}
	return &ResolvableJavaPackage{
		packageName: packageName,
		isTestOnly:  isTestOnly,
		isTestSuite: isTestSuite,
	}, nil
}
