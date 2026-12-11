package workspace.com.gazelle.kotlin.javaparser.generators

// No imports. Each constructed class is in the same package, possibly in a different Bazel
// target (split package), and the call is its only mention in this file.

class SamePackageConstructorCall {
    fun build(factory: Any): String {
        val constructed = SamePackageConstructed("arg")
        val failure = IllegalStateException("well-known types are not same-package classes")
        val selected = factory.toString().CapitalisedSelector()
        return SamePackageChained().describe() + constructed + failure + selected
    }
}
