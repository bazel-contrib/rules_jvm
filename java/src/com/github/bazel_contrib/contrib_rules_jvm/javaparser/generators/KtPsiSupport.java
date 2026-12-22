package com.github.bazel_contrib.contrib_rules_jvm.javaparser.generators;

import com.intellij.psi.PsiElement;
import java.util.List;
import java.util.Locale;
import java.util.stream.Collectors;
import javax.annotation.Nullable;
import org.jetbrains.kotlin.descriptors.annotations.AnnotationUseSiteTarget;
import org.jetbrains.kotlin.name.FqName;
import org.jetbrains.kotlin.name.Name;
import org.jetbrains.kotlin.psi.KtAnnotation;
import org.jetbrains.kotlin.psi.KtAnnotationEntry;
import org.jetbrains.kotlin.psi.KtAnnotationUseSiteTarget;
import org.jetbrains.kotlin.psi.KtAnonymousInitializer;
import org.jetbrains.kotlin.psi.KtBlockExpression;
import org.jetbrains.kotlin.psi.KtCatchClause;
import org.jetbrains.kotlin.psi.KtClass;
import org.jetbrains.kotlin.psi.KtClassOrObject;
import org.jetbrains.kotlin.psi.KtDeclaration;
import org.jetbrains.kotlin.psi.KtDestructuringDeclaration;
import org.jetbrains.kotlin.psi.KtDestructuringDeclarationEntry;
import org.jetbrains.kotlin.psi.KtEscapeStringTemplateEntry;
import org.jetbrains.kotlin.psi.KtExpression;
import org.jetbrains.kotlin.psi.KtFile;
import org.jetbrains.kotlin.psi.KtFileAnnotationList;
import org.jetbrains.kotlin.psi.KtForExpression;
import org.jetbrains.kotlin.psi.KtFunctionLiteral;
import org.jetbrains.kotlin.psi.KtLiteralStringTemplateEntry;
import org.jetbrains.kotlin.psi.KtNamedFunction;
import org.jetbrains.kotlin.psi.KtObjectDeclaration;
import org.jetbrains.kotlin.psi.KtParameter;
import org.jetbrains.kotlin.psi.KtPrimaryConstructor;
import org.jetbrains.kotlin.psi.KtProperty;
import org.jetbrains.kotlin.psi.KtPropertyAccessor;
import org.jetbrains.kotlin.psi.KtSecondaryConstructor;
import org.jetbrains.kotlin.psi.KtStringTemplateEntry;
import org.jetbrains.kotlin.psi.KtStringTemplateExpression;
import org.jetbrains.kotlin.psi.KtSuperTypeListEntry;
import org.jetbrains.kotlin.psi.KtValueArgument;
import org.jetbrains.kotlin.psi.KtValueArgumentList;
import org.jetbrains.kotlin.psi.KtValueArgumentName;
import org.jetbrains.kotlin.psi.KtWhenExpression;

/** Stateless PSI inspection helpers shared by {@link KtParser}. */
final class KtPsiSupport {

  private KtPsiSupport() {}

  /** Joins nested class path segments using JVM binary-name separators ({@code Outer$Inner}). */
  static String nestedJvmBinaryName(FqName relativeFqName) {
    return relativeFqName.pathSegments().stream()
        .map(Name::asString)
        .collect(Collectors.joining("$"));
  }

  /**
   * Extracts the compile-time string literal from a {@code @file:JvmName("...")} or
   * {@code @file:JvmName(name = "...")} annotation on {@code file}, or {@code null} if absent or
   * not a literal string.
   */
  @Nullable
  static String extractFileJvmName(KtFile file) {
    KtFileAnnotationList annotationList = file.getFileAnnotationList();
    if (annotationList == null) {
      return null;
    }
    for (KtAnnotationEntry entry : annotationList.getAnnotationEntries()) {
      if (!isJvmNameAnnotation(entry)) {
        continue;
      }
      String value = extractJvmNameArgument(entry);
      if (value != null && !value.isEmpty()) {
        return value;
      }
    }
    return null;
  }

  private static boolean isJvmNameAnnotation(KtAnnotationEntry entry) {
    Name shortName = entry.getShortName();
    return shortName != null && "JvmName".equals(shortName.asString());
  }

  @Nullable
  private static String extractJvmNameArgument(KtAnnotationEntry entry) {
    KtValueArgumentList argList = entry.getValueArgumentList();
    if (argList == null) {
      return null;
    }
    for (KtValueArgument arg : argList.getArguments()) {
      KtValueArgumentName argName = arg.getArgumentName();
      if (argName != null && !"name".equals(argName.getAsName().asString())) {
        continue;
      }
      String value = extractConstantString(arg.getArgumentExpression());
      if (value != null) {
        return value;
      }
    }
    return null;
  }

  @Nullable
  private static String extractConstantString(@Nullable KtExpression expr) {
    if (!(expr instanceof KtStringTemplateExpression)) {
      return null;
    }
    KtStringTemplateExpression template = (KtStringTemplateExpression) expr;
    StringBuilder sb = new StringBuilder();
    for (KtStringTemplateEntry entry : template.getEntries()) {
      if (entry instanceof KtLiteralStringTemplateEntry) {
        sb.append(entry.getText());
      } else if (entry instanceof KtEscapeStringTemplateEntry) {
        sb.append(((KtEscapeStringTemplateEntry) entry).getUnescapedValue());
      } else {
        return null;
      }
    }
    return sb.toString();
  }

  /**
   * Returns the explicit use-site target of {@code entry}, checking an enclosing grouped {@link
   * KtAnnotation} (e.g. {@code @get:[A B]}) when the entry itself has none.
   */
  @Nullable
  static AnnotationUseSiteTarget useSiteTarget(KtAnnotationEntry entry) {
    KtAnnotationUseSiteTarget target = entry.getUseSiteTarget();
    if (target == null && entry.getParent() instanceof KtAnnotation) {
      target = ((KtAnnotation) entry.getParent()).getUseSiteTarget();
    }
    return target == null ? null : target.getAnnotationUseSiteTarget();
  }

  /** Computes the default JVM getter name for a Kotlin property following Kotlin's JvmAbi rule. */
  static String jvmGetterName(String propertyName) {
    if (startsWithIsPrefix(propertyName)) {
      return propertyName;
    }
    return "get" + capitalizeAsciiFirst(propertyName);
  }

  /** Computes the default JVM setter name for a Kotlin property following Kotlin's JvmAbi rule. */
  static String jvmSetterName(String propertyName) {
    if (startsWithIsPrefix(propertyName)) {
      return "set" + propertyName.substring(2);
    }
    return "set" + capitalizeAsciiFirst(propertyName);
  }

  private static boolean startsWithIsPrefix(String name) {
    if (!name.startsWith("is") || name.length() == 2) {
      return false;
    }
    char third = name.charAt(2);
    return third < 'a' || third > 'z';
  }

  private static String capitalizeAsciiFirst(String name) {
    if (name.isEmpty()) {
      return name;
    }
    char first = name.charAt(0);
    if (first >= 'a' && first <= 'z') {
      return Character.toUpperCase(first) + name.substring(1);
    }
    return name.substring(0, 1).toUpperCase(Locale.ROOT) + name.substring(1);
  }

  /**
   * Returns true when {@code element} is enclosed inside a local class or local/anonymous object.
   */
  static boolean isInLocalOrAnonymousClass(PsiElement element) {
    PsiElement current = element.getParent();
    while (current != null && !(current instanceof KtFile)) {
      if (isLocalOrAnonymousType(current)) {
        return true;
      }
      current = current.getParent();
    }
    return false;
  }

  private static boolean isLocalOrAnonymousType(PsiElement element) {
    if (element instanceof KtClass) {
      return ((KtClass) element).isLocal();
    }
    if (element instanceof KtObjectDeclaration) {
      KtObjectDeclaration obj = (KtObjectDeclaration) element;
      return obj.isLocal() || obj.isObjectLiteral();
    }
    return false;
  }

  /**
   * Returns true if {@code name} refers to a value declaration lexically in scope at {@code site}.
   * When {@code includeFunctions} is true, in-scope function declarations are also checked (for
   * disambiguating bare call expressions such as {@code Handler()}).
   */
  static boolean isValueBoundInScope(PsiElement site, String name, boolean includeFunctions) {
    return new ScopeLookup(site, name, includeFunctions).isBound();
  }

  private static final class ScopeLookup {
    private final PsiElement site;
    private final String name;
    private final boolean includeFunctions;

    private ScopeLookup(PsiElement site, String name, boolean includeFunctions) {
      this.site = site;
      this.name = name;
      this.includeFunctions = includeFunctions;
    }

    private boolean isBound() {
      PsiElement child = site;
      PsiElement parent = site.getParent();
      while (parent != null) {
        if (isBoundInContainer(parent, child)) {
          return true;
        }
        child = parent;
        parent = parent.getParent();
      }
      return false;
    }

    private boolean isBoundInContainer(PsiElement parent, PsiElement child) {
      if (parent instanceof KtBlockExpression) {
        return isBoundBeforeStatement((KtBlockExpression) parent, child);
      }
      if (isBoundInControlFlow(parent, child)) {
        return true;
      }
      if (isBoundInCallable(parent)) {
        return true;
      }
      return isBoundInTypeOrFile(parent);
    }

    private boolean isBoundInControlFlow(PsiElement parent, PsiElement child) {
      if (parent instanceof KtForExpression) {
        KtForExpression forExpr = (KtForExpression) parent;
        return child != forExpr.getLoopRange() && parameterMatches(forExpr.getLoopParameter());
      }
      if (parent instanceof KtCatchClause) {
        return parameterMatches(((KtCatchClause) parent).getCatchParameter());
      }
      if (parent instanceof KtWhenExpression) {
        KtProperty subject = ((KtWhenExpression) parent).getSubjectVariable();
        return subject != null && child != subject && name.equals(subject.getName());
      }
      return false;
    }

    private boolean isBoundInCallable(PsiElement parent) {
      if (parent instanceof KtFunctionLiteral) {
        return isBoundInFunctionLiteral((KtFunctionLiteral) parent);
      }
      if (parent instanceof KtNamedFunction) {
        return anyParameterMatches(((KtNamedFunction) parent).getValueParameters());
      }
      if (parent instanceof KtSecondaryConstructor) {
        return anyParameterMatches(((KtSecondaryConstructor) parent).getValueParameters());
      }
      if (parent instanceof KtPropertyAccessor) {
        return anyParameterMatches(((KtPropertyAccessor) parent).getValueParameters());
      }
      return false;
    }

    private boolean isBoundInTypeOrFile(PsiElement parent) {
      if (parent instanceof KtClassOrObject) {
        return isBoundInClassOrObject((KtClassOrObject) parent);
      }
      if (parent instanceof KtFile) {
        return isBoundInDeclarations(((KtFile) parent).getDeclarations());
      }
      return false;
    }

    private boolean isBoundBeforeStatement(KtBlockExpression block, PsiElement enclosingStatement) {
      for (KtExpression statement : block.getStatements()) {
        if (statement == enclosingStatement) {
          break;
        }
        if (statementBindsName(statement)) {
          return true;
        }
      }
      return false;
    }

    private boolean statementBindsName(KtExpression statement) {
      if (statement instanceof KtProperty) {
        KtProperty property = (KtProperty) statement;
        return property.getReceiverTypeReference() == null && name.equals(property.getName());
      }
      if (statement instanceof KtDestructuringDeclaration) {
        return destructuringMatches((KtDestructuringDeclaration) statement);
      }
      if (includeFunctions && statement instanceof KtNamedFunction) {
        KtNamedFunction function = (KtNamedFunction) statement;
        return function.getReceiverTypeReference() == null && name.equals(function.getName());
      }
      return false;
    }

    private boolean isBoundInFunctionLiteral(KtFunctionLiteral literal) {
      List<KtParameter> params = literal.getValueParameters();
      if (!params.isEmpty()) {
        return anyParameterMatches(params);
      }
      return literal.getArrow() == null && "it".equals(name);
    }

    private boolean isBoundInClassOrObject(KtClassOrObject clazz) {
      KtParameter enclosingDefault = enclosingPrimaryConstructorDefaultParameter(clazz);
      if (isBoundInPrimaryConstructor(clazz, enclosingDefault)) {
        return true;
      }
      if (enclosingDefault == null && isBoundInDeclarations(clazz.getDeclarations())) {
        return true;
      }
      for (KtObjectDeclaration companion : clazz.getCompanionObjects()) {
        if (isBoundInDeclarations(companion.getDeclarations())) {
          return true;
        }
      }
      return false;
    }

    private boolean isBoundInPrimaryConstructor(
        KtClassOrObject clazz, @Nullable KtParameter enclosingDefault) {
      boolean nonPropertyVisible = enclosingDefault != null || isInClassInitializerScope(clazz);
      for (KtParameter param : clazz.getPrimaryConstructorParameters()) {
        if (param == enclosingDefault) {
          break;
        }
        if (!name.equals(param.getName())) {
          continue;
        }
        if (param.hasValOrVar() || nonPropertyVisible) {
          return true;
        }
      }
      return false;
    }

    @Nullable
    private KtParameter enclosingPrimaryConstructorDefaultParameter(KtClassOrObject clazz) {
      KtPrimaryConstructor primaryConstructor = clazz.getPrimaryConstructor();
      if (primaryConstructor == null) {
        return null;
      }
      PsiElement child = site;
      for (PsiElement current = site.getParent();
          current != null && current != clazz;
          child = current, current = current.getParent()) {
        if (current instanceof KtParameter
            && current.getParent() == primaryConstructor.getValueParameterList()) {
          KtParameter param = (KtParameter) current;
          return child == param.getDefaultValue() ? param : null;
        }
      }
      return null;
    }

    private boolean isInClassInitializerScope(KtClassOrObject clazz) {
      PsiElement current = site;
      while (current != null && current != clazz) {
        if (current instanceof KtNamedFunction || current instanceof KtSecondaryConstructor) {
          return false;
        }
        if (isClassInitializerElement(clazz, current)) {
          return true;
        }
        current = current.getParent();
      }
      return false;
    }

    private static boolean isClassInitializerElement(KtClassOrObject clazz, PsiElement element) {
      if (element instanceof KtAnonymousInitializer || element instanceof KtSuperTypeListEntry) {
        return true;
      }
      return element instanceof KtProperty && element.getParent() == clazz.getBody();
    }

    private boolean isBoundInDeclarations(List<KtDeclaration> declarations) {
      for (KtDeclaration declaration : declarations) {
        if (declarationBindsName(declaration)) {
          return true;
        }
      }
      return false;
    }

    private boolean declarationBindsName(KtDeclaration declaration) {
      if (!name.equals(declaration.getName())) {
        return false;
      }
      if (declaration instanceof KtProperty) {
        return ((KtProperty) declaration).getReceiverTypeReference() == null;
      }
      return includeFunctions
          && declaration instanceof KtNamedFunction
          && ((KtNamedFunction) declaration).getReceiverTypeReference() == null;
    }

    private boolean anyParameterMatches(List<KtParameter> parameters) {
      for (KtParameter parameter : parameters) {
        if (parameterMatches(parameter)) {
          return true;
        }
      }
      return false;
    }

    private boolean parameterMatches(@Nullable KtParameter parameter) {
      if (parameter == null) {
        return false;
      }
      if (name.equals(parameter.getName())) {
        return true;
      }
      KtDestructuringDeclaration destructuring = parameter.getDestructuringDeclaration();
      return destructuring != null && destructuringMatches(destructuring);
    }

    private boolean destructuringMatches(KtDestructuringDeclaration destructuring) {
      for (KtDestructuringDeclarationEntry entry : destructuring.getEntries()) {
        if (name.equals(entry.getName())) {
          return true;
        }
      }
      return false;
    }
  }
}
