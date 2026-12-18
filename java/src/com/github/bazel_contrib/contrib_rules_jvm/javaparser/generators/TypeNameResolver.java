package com.github.bazel_contrib.contrib_rules_jvm.javaparser.generators;

import java.util.Map;
import java.util.Optional;
import java.util.Set;
import javax.annotation.Nullable;

/**
 * Resolves a (possibly dotted) simple-name string to its fully-qualified form, using imports,
 * already-qualified shape, or a same-package fallback. The policy is identical for Java and Kotlin
 * sources so visitors are responsible for extracting the name string and deciding when to call.
 */
final class TypeNameResolver {

  private TypeNameResolver() {}

  /**
   * Resolves an annotation name like {@link #resolve}, except that an imported outer type keeps its
   * trailing components, since {@code @Outer.Ann} names the nested annotation, not {@code Outer}.
   */
  @SafeVarargs
  static Optional<String> resolveAnnotation(
      String name,
      Map<String, String> imports,
      @Nullable String currentPackage,
      Set<String>... excludedSets) {
    int firstDot = name.indexOf('.');
    String outer = firstDot == -1 ? name : name.substring(0, firstDot);
    String imported = imports.get(outer);
    if (imported != null) {
      return Optional.of(imported + name.substring(outer.length()));
    }
    return resolve(name, imports, currentPackage, excludedSets);
  }

  /**
   * @param typeName a name such as {@code Foo}, {@code Outer.Inner}, or {@code com.example.Foo}
   * @param imports map from simple name (or alias) to fully-qualified name
   * @param currentPackage the file's own package; null or empty disables the same-package fallback
   * @param excludedSets names that should NOT trigger the same-package fallback (e.g. java.lang
   *     built-ins, locally-defined classes, type parameters)
   * @return the resolved fully-qualified name, or empty if no policy applies
   */
  @SafeVarargs
  static Optional<String> resolve(
      String typeName,
      Map<String, String> imports,
      @Nullable String currentPackage,
      Set<String>... excludedSets) {
    if (typeName == null || typeName.isEmpty()) {
      return Optional.empty();
    }
    int firstDot = typeName.indexOf('.');
    String firstSegment = firstDot == -1 ? typeName : typeName.substring(0, firstDot);
    // An import covering the leading segment wins. Trailing components past the imported name
    // are dropped (preserves existing ClasspathParser behaviour for inputs like "Outer.Inner"
    // where Outer is imported).
    if (imports.containsKey(firstSegment)) {
      return Optional.of(imports.get(firstSegment));
    }
    // A multi-segment name with a lowercase leading segment is already package-qualified
    // (for example "com.vendor.Widget"). Check this before excluded sets so an unrelated
    // local type named "com" does not suppress package-qualified references, while uppercase
    // local types like "LocalType.Inner" remain excluded below.
    if (firstDot != -1 && !ClassNames.isLikelyClassNameInImportPath(firstSegment, true)) {
      return Optional.of(typeName);
    }
    for (Set<String> excluded : excludedSets) {
      if (excluded.contains(firstSegment)) {
        return Optional.empty();
      }
    }
    if (currentPackage == null || currentPackage.isEmpty()) {
      return Optional.empty();
    }
    return Optional.of(currentPackage + "." + typeName);
  }
}
