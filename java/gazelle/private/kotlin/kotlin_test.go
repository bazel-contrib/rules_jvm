package kotlin

import (
	"testing"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
)

func TestIsStdLib(t *testing.T) {
	tests := map[string]bool{
		"":                   false,
		"kotlin":             true,
		"kotlin.math":        true,
		"kotlin.collections": true,
		"java.lang":          false,
		"com.example":        false,
		// kotlin.test ships as a separate artifact, so it is not stdlib.
		"kotlin.test":       false,
		"kotlin.test.junit": false,
		// kotlin.testing is a distinct package that still lives under kotlin, so the
		// kotlin.test exclusion must not match it on a bare string prefix.
		"kotlin.testing": true,
		// kotlin.metadata ships as a separate artifact, so it is not stdlib.
		"kotlin.metadata":     false,
		"kotlin.metadata.jvm": false,
		// kotlin.metadatas is a distinct package that still lives under kotlin, so the
		// kotlin.metadata exclusion must not match it on a bare string prefix.
		"kotlin.metadatas": true,
		// Root kotlin.reflect (KClass, KProperty, ...) ships in kotlin-stdlib, while
		// kotlin.reflect.full and kotlin.reflect.jvm live in kotlin-reflect.
		"kotlin.reflect":              true,
		"kotlin.reflect.full":         false,
		"kotlin.reflect.jvm":          false,
		"kotlin.reflect.jvm.internal": false,
		// kotlin.reflects is a distinct package that still lives under kotlin, so the
		// kotlin.reflect.full/jvm exclusions must not match it.
		"kotlin.reflects": true,
	}

	for pkg, want := range tests {
		t.Run(pkg, func(t *testing.T) {
			if got := IsStdlib(types.NewPackageName(pkg)); got != want {
				t.Errorf("IsStdLib() = %v, want %v", got, want)
			}
		})
	}
}

func TestIsStdlibClass(t *testing.T) {
	tests := map[string]struct {
		wantStdlib  bool
		wantReflect bool
	}{
		"kotlin.Pair":                     {wantStdlib: true},
		"kotlin.reflect.KClass":           {wantStdlib: true},
		"kotlin.reflect.KProperty":        {wantStdlib: true},
		"kotlin.reflect.KFunction":        {wantStdlib: true},
		"kotlin.reflect.KFunction0":       {wantStdlib: false, wantReflect: true},
		"kotlin.reflect.KFunction3":       {wantStdlib: false, wantReflect: true},
		"kotlin.reflect.KFunction123":     {wantStdlib: false, wantReflect: true},
		"kotlin.reflect.KFunction3.Inner": {wantStdlib: true},
		"kotlin.reflect.full.KClasses":    {wantStdlib: false},
		"kotlin.reflect.jvm.ReflectJvmKt": {wantStdlib: false},
		"kotlin.test.Test":                {wantStdlib: false},
		"com.example.Widget":              {wantStdlib: false},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cls, err := types.ParseClassName(name)
			if err != nil {
				t.Fatalf("ParseClassName(%q): %v", name, err)
			}
			if got := IsReflectFunctionClass(*cls); got != tc.wantReflect {
				t.Errorf("IsReflectFunctionClass(%q) = %v, want %v", name, got, tc.wantReflect)
			}
			if got := IsStdlibClass(*cls); got != tc.wantStdlib {
				t.Errorf("IsStdlibClass(%q) = %v, want %v", name, got, tc.wantStdlib)
			}
		})
	}
}
