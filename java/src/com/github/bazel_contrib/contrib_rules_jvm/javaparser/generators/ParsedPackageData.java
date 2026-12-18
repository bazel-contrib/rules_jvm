package com.github.bazel_contrib.contrib_rules_jvm.javaparser.generators;

import java.util.Collections;
import java.util.Map;
import java.util.Set;
import java.util.TreeMap;
import java.util.TreeSet;

public class ParsedPackageData {
  /** Packages defined. */
  final Set<String> packages = new TreeSet<>();

  /** The fully qualified name of types that are imported. */
  final Set<String> usedTypes = new TreeSet<>();

  /** Packages imported by wildcard or as a fallback for named Kotlin functions. */
  final Set<String> usedPackagesWithoutSpecificTypes = new TreeSet<>();

  /** Explicit on-demand imports, including type and static imports, with the trailing ".*". */
  final Set<String> wildcardImports = new TreeSet<>();

  /** The fully qualified names of types that should be exported by this build rule. */
  final Set<String> exportedTypes = new TreeSet<>();

  /**
   * Unimported bare Kotlin references whose simple names match a default import (e.g. {@code
   * Result} -> {@code p.Result}). Gazelle binds these only when an exact same-package declaration
   * exists across split-package targets.
   */
  final Set<String> defaultImportSamePackageTypes = new TreeSet<>();

  /** Subset of {@link #defaultImportSamePackageTypes} that appear in exported type positions. */
  final Set<String> defaultImportSamePackageExportedTypes = new TreeSet<>();

  /**
   * The fully qualified names of top-level {@code internal} declarations in this package. Keyed as
   * an importer would record them (e.g. {@code a.b.foo} for a function), so a depender's imported
   * classes can be matched against them to detect cross-package {@code internal} coupling.
   */
  final Set<String> internalTypes = new TreeSet<>();

  /** Internal names that also have a public declaration in the parsed files. */
  final Set<String> ambiguousInternalTypes = new TreeSet<>();

  /** Whether any Kotlin {@code internal} declaration was seen at any nesting depth. */
  boolean hasInternalDeclarations;

  /**
   * Importable top-level declarations provided by this package. Kotlin top-level functions and
   * properties are keyed as an importer records them, not by their JVM file-facade class.
   */
  final Set<String> declaredTypes = new TreeSet<>();

  /** The short name (no package) of any classes that provide a public static main function. */
  final Set<String> mainClasses = new TreeSet<>();

  /**
   * Maps from fully-qualified class-name to class-names of annotations on that class. Annotations
   * will be fully-qualified where that's known, and not where not known.
   */
  final Map<String, PerClassData> perClassData = new TreeMap<>();

  ParsedPackageData() {}

  public Set<String> packages() {
    return Collections.unmodifiableSet(packages);
  }

  public Set<String> usedTypes() {
    return Collections.unmodifiableSet(usedTypes);
  }

  public Set<String> usedPackagesWithoutSpecificTypes() {
    return Collections.unmodifiableSet(usedPackagesWithoutSpecificTypes);
  }

  public Set<String> exportedTypes() {
    return Collections.unmodifiableSet(exportedTypes);
  }

  public Set<String> mainClasses() {
    return Collections.unmodifiableSet(mainClasses);
  }

  public Set<String> classNames() {
    return Collections.unmodifiableSet(perClassData.keySet());
  }

  void merge(ParsedPackageData other) {
    packages.addAll(other.packages);
    usedTypes.addAll(other.usedTypes);
    usedPackagesWithoutSpecificTypes.addAll(other.usedPackagesWithoutSpecificTypes);
    wildcardImports.addAll(other.wildcardImports);
    exportedTypes.addAll(other.exportedTypes);
    defaultImportSamePackageTypes.addAll(other.defaultImportSamePackageTypes);
    defaultImportSamePackageExportedTypes.addAll(other.defaultImportSamePackageExportedTypes);
    internalTypes.addAll(other.internalTypes);
    ambiguousInternalTypes.addAll(other.ambiguousInternalTypes);
    hasInternalDeclarations |= other.hasInternalDeclarations;
    declaredTypes.addAll(other.declaredTypes);
    mainClasses.addAll(other.mainClasses);
    for (Map.Entry<String, PerClassData> classData : other.perClassData.entrySet()) {
      PerClassData existing = perClassData.get(classData.getKey());
      if (existing == null) {
        existing = new PerClassData();
        perClassData.put(classData.getKey(), existing);
      }
      existing.merge(classData.getValue());
    }
  }
}
