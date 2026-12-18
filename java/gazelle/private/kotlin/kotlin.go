package kotlin

import (
	"strings"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
)

var kotlinStdLibPrefix = types.NewPackageName("kotlin")

// Separate artifacts in the `kotlin` namespace that do not ship in kotlin-stdlib
// and must resolve to their own Maven dependency.
var nonStdlibKotlinPrefixes = []types.PackageName{
	types.NewPackageName("kotlin.test"),
	types.NewPackageName("kotlin.metadata"),
	// Root `kotlin.reflect` types such as KClass and KProperty live in kotlin-stdlib;
	// `kotlin.reflect.full` and `kotlin.reflect.jvm` ship in org.jetbrains.kotlin:kotlin-reflect.
	types.NewPackageName("kotlin.reflect.full"),
	types.NewPackageName("kotlin.reflect.jvm"),
}

func IsStdlib(imp types.PackageName) bool {
	if !types.PackageNamesHasPrefix(imp, kotlinStdLibPrefix) {
		return false
	}
	for _, prefix := range nonStdlibKotlinPrefixes {
		if types.PackageNamesHasPrefix(imp, prefix) {
			return false
		}
	}
	return true
}

// IsReflectFunctionClass reports whether class is a compiler-synthesized
// kotlin.reflect.KFunction<N> type provided by kotlin-reflect rather than kotlin-stdlib.
func IsReflectFunctionClass(class types.ClassName) bool {
	const prefix = "kotlin.reflect.KFunction"
	name := class.FullyQualifiedClassName()
	if !strings.HasPrefix(name, prefix) {
		return false
	}

	arity := strings.TrimPrefix(name, prefix)
	if arity == "" {
		return false
	}
	for _, digit := range arity {
		if digit < '0' || digit > '9' {
			return false
		}
	}
	return true
}

// IsStdlibClass reports whether class is supplied implicitly by kotlin-stdlib.
// It keeps root kotlin.reflect types (such as KClass and KProperty) as stdlib
// while excluding synthetic kotlin.reflect.KFunction<N> types that require kotlin-reflect.
func IsStdlibClass(class types.ClassName) bool {
	return IsStdlib(class.PackageName()) && !IsReflectFunctionClass(class)
}
