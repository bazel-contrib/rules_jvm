package com.github.bazel_contrib.contrib_rules_jvm.javaparser.generators;

import com.intellij.psi.util.PsiTreeUtil;
import java.util.ArrayDeque;
import java.util.ArrayList;
import java.util.Collections;
import java.util.Deque;
import java.util.HashMap;
import java.util.HashSet;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.regex.Pattern;
import java.util.stream.Collectors;
import org.jetbrains.kotlin.lexer.KtTokens;
import org.jetbrains.kotlin.name.FqName;
import org.jetbrains.kotlin.name.Name;
import org.jetbrains.kotlin.psi.KtClassOrObject;
import org.jetbrains.kotlin.psi.KtDeclaration;
import org.jetbrains.kotlin.psi.KtFile;
import org.jetbrains.kotlin.psi.KtImportDirective;
import org.jetbrains.kotlin.psi.KtNamedDeclaration;
import org.jetbrains.kotlin.psi.KtTypeAlias;
import org.jetbrains.kotlin.psi.KtUserType;

/**
 * Lightweight pre-scan summary across all Kotlin files in a parse batch: tracks top-level type
 * declarations per package (for default-import shadowing) and observed package names/roots (for
 * cross-root qualified function call detection).
 */
final class KtBatchSummary {
  private static final Pattern PACKAGE_SEGMENT_PATTERN = Pattern.compile("[a-z][a-z0-9_]*");

  private final Map<String, Set<String>> declaredTypesByPackage;
  private final Set<String> knownPackages;
  private final Set<String> knownPackageRoots;

  private KtBatchSummary(
      Map<String, Set<String>> declaredTypesByPackage,
      Set<String> knownPackages,
      Set<String> knownPackageRoots) {
    this.declaredTypesByPackage = declaredTypesByPackage;
    this.knownPackages = knownPackages;
    this.knownPackageRoots = knownPackageRoots;
  }

  static KtBatchSummary empty() {
    return new KtBatchSummary(
        Collections.emptyMap(), Collections.emptySet(), Collections.emptySet());
  }

  static KtBatchSummary fromFiles(List<KtFile> ktFiles) {
    Map<String, Set<String>> declaredTypesByPackage = new HashMap<>();
    Set<String> knownPackages = new HashSet<>();
    Set<String> knownPackageRoots = new HashSet<>();
    KtBatchSummary summary =
        new KtBatchSummary(declaredTypesByPackage, knownPackages, knownPackageRoots);
    for (KtFile ktFile : ktFiles) {
      summary.collectFile(ktFile);
    }
    return summary;
  }

  static boolean isPackageSegment(String segment) {
    return segment != null && PACKAGE_SEGMENT_PATTERN.matcher(segment).matches();
  }

  boolean isDeclaredInPackage(String packageName, String simpleName) {
    Set<String> declared = declaredTypesByPackage.get(packageName);
    return declared != null && declared.contains(simpleName);
  }

  boolean hasKnownPackage(String packageName) {
    return knownPackages.contains(packageName);
  }

  boolean hasKnownPackageRoot(String root) {
    return knownPackageRoots.contains(root);
  }

  private void collectFile(KtFile ktFile) {
    collectDeclaredTypes(ktFile);
    collectImportPackages(ktFile);
    collectQualifiedTypePackages(ktFile);
  }

  private void collectDeclaredTypes(KtFile ktFile) {
    FqName packageFqName = ktFile.getPackageFqName();
    if (packageFqName.isRoot()) {
      return;
    }
    String pkgName = packageFqName.asString();
    recordKnownPackage(pkgName);
    Set<String> declared =
        declaredTypesByPackage.computeIfAbsent(pkgName, unused -> new HashSet<>());
    for (KtDeclaration declaration : ktFile.getDeclarations()) {
      if (declaration.hasModifier(KtTokens.PRIVATE_KEYWORD)) {
        continue;
      }
      String name = topLevelTypeName(declaration);
      if (name != null) {
        declared.add(name);
      }
    }
  }

  private static String topLevelTypeName(KtDeclaration declaration) {
    if (declaration instanceof KtClassOrObject || declaration instanceof KtTypeAlias) {
      return ((KtNamedDeclaration) declaration).getName();
    }
    return null;
  }

  private void collectImportPackages(KtFile ktFile) {
    for (KtImportDirective directive : ktFile.getImportDirectives()) {
      FqName importName = directive.getImportedFqName();
      if (importName != null && !importName.isRoot()) {
        recordImportPackageEvidence(importName, directive.isAllUnder());
      }
    }
  }

  private void recordImportPackageEvidence(FqName importName, boolean allUnder) {
    List<Name> segments = importName.pathSegments();
    int classIndex = firstClassSegmentIndex(segments);
    int packageEnd =
        (classIndex == segments.size() && !allUnder) ? segments.size() - 1 : classIndex;
    if (packageEnd > 0) {
      String pkg =
          segments.subList(0, packageEnd).stream()
              .map(Name::asString)
              .collect(Collectors.joining("."));
      recordKnownPackage(pkg);
    }
  }

  private static int firstClassSegmentIndex(List<Name> segments) {
    for (int i = 0; i < segments.size(); i++) {
      boolean hasFollowing = i + 1 < segments.size();
      if (ClassNames.isLikelyClassNameInImportPath(segments.get(i).asString(), hasFollowing)) {
        return i;
      }
    }
    return segments.size();
  }

  private void collectQualifiedTypePackages(KtFile ktFile) {
    for (KtUserType userType : PsiTreeUtil.findChildrenOfType(ktFile, KtUserType.class)) {
      if (userType.getQualifier() != null && !(userType.getParent() instanceof KtUserType)) {
        recordQualifiedTypePackageEvidence(userType);
      }
    }
  }

  private void recordQualifiedTypePackageEvidence(KtUserType userType) {
    List<String> parts = extractUserTypeParts(userType);
    if (parts.size() < 2) {
      return;
    }
    int packageEnd = 0;
    while (packageEnd < parts.size() - 1 && isPackageSegment(parts.get(packageEnd))) {
      packageEnd++;
    }
    if (packageEnd > 0) {
      recordKnownPackage(String.join(".", parts.subList(0, packageEnd)));
    }
  }

  private static List<String> extractUserTypeParts(KtUserType userType) {
    Deque<String> parts = new ArrayDeque<>();
    for (KtUserType cur = userType; cur != null; cur = cur.getQualifier()) {
      String ref = cur.getReferencedName();
      if (ref != null) {
        parts.addFirst(ref);
      }
    }
    return new ArrayList<>(parts);
  }

  private void recordKnownPackage(String packageName) {
    if (packageName.isEmpty()) {
      return;
    }
    knownPackages.add(packageName);
    int dot = packageName.indexOf('.');
    String root = dot == -1 ? packageName : packageName.substring(0, dot);
    if (isPackageSegment(root)) {
      knownPackageRoots.add(root);
    }
  }
}
