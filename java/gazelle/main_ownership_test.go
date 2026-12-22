package gazelle

import (
	"testing"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
)

func TestJavaFileClassesOwnMainHandlesJvmBinarySeparators(t *testing.T) {
	classes := map[string]struct{}{
		"p.FooTest": {},
	}
	pkgP := types.NewPackageName("p")
	for _, tc := range []struct {
		name string
		main types.ClassName
		want bool
	}{
		{name: "exact class", main: types.NewClassName(pkgP, "FooTest"), want: true},
		{name: "dot nested class", main: types.NewClassName(pkgP, "FooTest.Runner"), want: true},
		{name: "jvm binary nested class", main: types.NewClassName(pkgP, "FooTest$Runner"), want: true},
		{name: "jvm binary deeply nested", main: types.NewClassName(pkgP, "FooTest$Outer$Inner"), want: true},
		{name: "unrelated class", main: types.NewClassName(pkgP, "OtherTest$Runner"), want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := javaFileClassesOwnMain(classes, tc.main); got != tc.want {
				t.Fatalf("javaFileClassesOwnMain(%s) = %v, want %v", tc.main.FullyQualifiedClassName(), got, tc.want)
			}
		})
	}
}
