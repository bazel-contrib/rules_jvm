package types

import (
	"reflect"
	"testing"
)

var classNameResult string

func TestFullyQualifiedNamesDoNotAllocate(t *testing.T) {
	for _, name := range []string{"com.example.Outer.Inner", "Outer.Inner", "com.example.Outer.", "Outer"} {
		t.Run(name, func(t *testing.T) {
			parsed, err := ParseClassName(name)
			if err != nil {
				t.Fatal(err)
			}
			constructed := NewClassName(parsed.PackageName(), parsed.BareOuterClassName())
			for _, class := range []*ClassName{parsed, &constructed} {
				for _, getName := range []func() string{class.FullyQualifiedClassName, class.FullyQualifiedOuterClassName} {
					if allocations := testing.AllocsPerRun(100, func() { classNameResult = getName() }); allocations != 0 {
						t.Errorf("name lookup allocated %g times", allocations)
					}
				}
			}
			if got, want := parsed.FullyQualifiedOuterClassName(), constructed.FullyQualifiedClassName(); got != want {
				t.Errorf("outer name: got %q, want %q", got, want)
			}
		})
	}
}

func TestParseClassName(t *testing.T) {
	for name, tc := range map[string]struct {
		from    string
		want    *ClassName
		wantErr bool
	}{
		"simple": {
			from: "com.example.Simple",
			want: &ClassName{
				packageName:        NewPackageName("com.example"),
				bareOuterClassName: "Simple",
			},
		},
		"no package": {
			from: "Simple",
			want: &ClassName{
				packageName:        NewPackageName(""),
				bareOuterClassName: "Simple",
			},
		},
		"inner": {
			from: "com.example.Simple.Inner",
			want: &ClassName{
				packageName:        NewPackageName("com.example"),
				bareOuterClassName: "Simple",
				innerClassNames:    []string{"Inner"},
			},
		},
		"nested inner": {
			from: "com.example.Simple.Inner.Nested",
			want: &ClassName{
				packageName:        NewPackageName("com.example"),
				bareOuterClassName: "Simple",
				innerClassNames:    []string{"Inner", "Nested"},
			},
		},
		"lowercase nested proto types": {
			from: "com.example.Outer.lowercase_nested.Value",
			want: &ClassName{
				packageName:        NewPackageName("com.example"),
				bareOuterClassName: "Outer",
				innerClassNames:    []string{"lowercase_nested", "Value"},
			},
		},
		"static member": {
			from: "org.example.DSL.noCondition",
			want: &ClassName{
				packageName:        NewPackageName("org.example"),
				bareOuterClassName: "DSL",
				innerClassNames:    []string{"noCondition"},
			},
		},
		"anonymous inner": {
			from: "com.example.Simple.",
			want: &ClassName{
				packageName:        NewPackageName("com.example"),
				bareOuterClassName: "Simple",
				innerClassNames:    []string{""},
			},
		},
		"gson class": {
			from: "com.google.gson.Gson",
			want: &ClassName{
				packageName:        NewPackageName("com.google.gson"),
				bareOuterClassName: "Gson",
			},
		},
		"guava strings class": {
			from: "com.google.common.base.Strings",
			want: &ClassName{
				packageName:        NewPackageName("com.google.common.base"),
				bareOuterClassName: "Strings",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := ParseClassName(tc.from)
			tc.want.fullyQualifiedClassName = tc.from
			if tc.wantErr && err != nil {
				t.Fatal("wanted error, got nil error")
			}
			if !tc.wantErr {
				if err != nil {
					t.Fatalf("wanted no error, got %v", err)
				}
				if !reflect.DeepEqual(*tc.want, *got) {
					t.Fatalf("want %v got %v", tc.want, got)
				}
				if tc.from != got.FullyQualifiedClassName() {
					t.Fatalf("Fully Qualified Class Name: want %s got %s", tc.from, got.FullyQualifiedClassName())
				}
			}
		})
	}
}

func TestParseClassNameInPackage(t *testing.T) {
	for name, tc := range map[string]struct {
		from        string
		knownPkg    string
		wantPkg     string
		wantOuter   string
		wantInners  []string
		wantFQOuter string
	}{
		"uppercase package segment": {
			from:        "com.Example.api.Widget",
			knownPkg:    "com.Example.api",
			wantPkg:     "com.Example.api",
			wantOuter:   "Widget",
			wantFQOuter: "com.Example.api.Widget",
		},
		"uppercase package nested class": {
			from:        "com.Example.api.Widget.Builder",
			knownPkg:    "com.Example.api",
			wantPkg:     "com.Example.api",
			wantOuter:   "Widget",
			wantInners:  []string{"Builder"},
			wantFQOuter: "com.Example.api.Widget",
		},
		"uppercase package lowercase outer": {
			from:        "com.Example.api.widget.Inner",
			knownPkg:    "com.Example.api",
			wantPkg:     "com.Example.api",
			wantOuter:   "widget",
			wantInners:  []string{"Inner"},
			wantFQOuter: "com.Example.api.widget",
		},
		"different package falls back to ParseClassName": {
			from:        "org.other.Foo.Bar",
			knownPkg:    "com.Example.api",
			wantPkg:     "org.other",
			wantOuter:   "Foo",
			wantInners:  []string{"Bar"},
			wantFQOuter: "org.other.Foo",
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := ParseClassNameInPackage(tc.from, NewPackageName(tc.knownPkg))
			if err != nil {
				t.Fatalf("ParseClassNameInPackage(%q, %q) err = %v", tc.from, tc.knownPkg, err)
			}
			assertParsedClassName(t, got, parsedClassExpectation{pkg: tc.wantPkg, outer: tc.wantOuter, inners: tc.wantInners})
			assertStringEqual(t, "FullyQualifiedOuterClassName", got.FullyQualifiedOuterClassName(), tc.wantFQOuter)
			assertStringEqual(t, "FullyQualifiedClassName", got.FullyQualifiedClassName(), tc.from)
		})
	}
}

func TestParseClassNameWithPackagePrefix(t *testing.T) {
	for name, tc := range map[string]struct {
		from       string
		prefix     string
		wantPkg    string
		wantOuter  string
		wantInners []string
	}{
		"direct class in uppercase package": {
			from:      "com.Example.api.Widget",
			prefix:    "com.Example.api",
			wantPkg:   "com.Example.api",
			wantOuter: "Widget",
		},
		"subpackage under uppercase package": {
			from:       "com.Example.api.sub.Helper.Nested",
			prefix:     "com.Example.api",
			wantPkg:    "com.Example.api.sub",
			wantOuter:  "Helper",
			wantInners: []string{"Nested"},
		},
		"unrelated package falls back": {
			from:       "org.other.Foo.Bar",
			prefix:     "com.Example.api",
			wantPkg:    "org.other",
			wantOuter:  "Foo",
			wantInners: []string{"Bar"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := ParseClassNameWithPackagePrefix(tc.from, NewPackageName(tc.prefix))
			if err != nil {
				t.Fatalf("ParseClassNameWithPackagePrefix(%q, %q) err = %v", tc.from, tc.prefix, err)
			}
			assertParsedClassName(t, got, parsedClassExpectation{pkg: tc.wantPkg, outer: tc.wantOuter, inners: tc.wantInners})
		})
	}
}

type parsedClassExpectation struct {
	pkg    string
	outer  string
	inners []string
}

func assertParsedClassName(t *testing.T, got *ClassName, want parsedClassExpectation) {
	t.Helper()
	assertStringEqual(t, "PackageName", got.PackageName().Name, want.pkg)
	assertStringEqual(t, "BareOuterClassName", got.BareOuterClassName(), want.outer)
	assertStringsEqual(t, "innerClassNames", got.innerClassNames, want.inners)
}

func assertStringEqual(t *testing.T, name, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s() = %q, want %q", name, got, want)
	}
}

func TestEnclosingAndCandidatePackageNames(t *testing.T) {
	t.Run("mixed case package and nested class", func(t *testing.T) {
		parsed := mustParseTestClassName(t, "com.Example.api.Widget.Builder")
		assertStringsEqual(t, "EnclosingClassNames", enclosingFQNStrings(parsed), []string{
			"com.Example.api.Widget",
			"com.Example.api",
			"com.Example",
		})
		assertStringsEqual(t, "CandidatePackageNames", candidatePkgStrings(parsed), []string{
			"com",
			"com.Example.api.Widget",
			"com.Example.api",
			"com.Example",
		})
	})

	t.Run("simple top level class", func(t *testing.T) {
		simple := mustParseTestClassName(t, "com.example.Simple")
		assertStringsEqual(t, "EnclosingClassNames", enclosingFQNStrings(simple), nil)
		assertStringsEqual(t, "CandidatePackageNames", candidatePkgStrings(simple), []string{"com.example"})
	})
}

func mustParseTestClassName(t *testing.T, fqn string) *ClassName {
	t.Helper()
	parsed, err := ParseClassName(fqn)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func enclosingFQNStrings(c *ClassName) []string {
	var out []string
	for _, enc := range c.EnclosingClassNames() {
		out = append(out, enc.FullyQualifiedClassName())
	}
	return out
}

func candidatePkgStrings(c *ClassName) []string {
	var out []string
	for _, pkg := range c.CandidatePackageNames() {
		out = append(out, pkg.Name)
	}
	return out
}

func assertStringsEqual(t *testing.T, name string, got, want []string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s() = %v, want %v", name, got, want)
	}
}
