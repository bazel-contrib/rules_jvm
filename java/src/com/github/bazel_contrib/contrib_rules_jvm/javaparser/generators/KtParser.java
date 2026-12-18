package com.github.bazel_contrib.contrib_rules_jvm.javaparser.generators;

import static com.github.bazel_contrib.contrib_rules_jvm.javaparser.generators.ClassNames.isLikelyClassName;
import static com.github.bazel_contrib.contrib_rules_jvm.javaparser.generators.ClassNames.isLikelyClassNameInImportPath;

import com.intellij.openapi.Disposable;
import com.intellij.openapi.util.Disposer;
import com.intellij.openapi.vfs.VirtualFile;
import com.intellij.openapi.vfs.VirtualFileManager;
import com.intellij.psi.PsiElement;
import com.intellij.psi.PsiManager;
import java.lang.reflect.Method;
import java.nio.file.Path;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.HashMap;
import java.util.List;
import java.util.Objects;
import java.util.Optional;
import java.util.Set;
import java.util.Stack;
import java.util.TreeSet;
import java.util.regex.Pattern;
import java.util.stream.Collectors;
import java.util.stream.Stream;
import javax.annotation.Nullable;
import org.jetbrains.kotlin.cli.jvm.compiler.EnvironmentConfigFiles;
import org.jetbrains.kotlin.cli.jvm.compiler.KotlinCoreEnvironment;
import org.jetbrains.kotlin.config.CommonConfigurationKeys;
import org.jetbrains.kotlin.config.CompilerConfiguration;
import org.jetbrains.kotlin.descriptors.annotations.AnnotationUseSiteTarget;
import org.jetbrains.kotlin.lexer.KtTokens;
import org.jetbrains.kotlin.name.FqName;
import org.jetbrains.kotlin.name.FqNamesUtilKt;
import org.jetbrains.kotlin.name.Name;
import org.jetbrains.kotlin.name.NameUtils;
import org.jetbrains.kotlin.psi.KtAnnotated;
import org.jetbrains.kotlin.psi.KtAnnotationEntry;
import org.jetbrains.kotlin.psi.KtBlockExpression;
import org.jetbrains.kotlin.psi.KtCallExpression;
import org.jetbrains.kotlin.psi.KtClass;
import org.jetbrains.kotlin.psi.KtClassBody;
import org.jetbrains.kotlin.psi.KtClassOrObject;
import org.jetbrains.kotlin.psi.KtConstructor;
import org.jetbrains.kotlin.psi.KtDeclaration;
import org.jetbrains.kotlin.psi.KtDotQualifiedExpression;
import org.jetbrains.kotlin.psi.KtElement;
import org.jetbrains.kotlin.psi.KtExpression;
import org.jetbrains.kotlin.psi.KtFile;
import org.jetbrains.kotlin.psi.KtImportDirective;
import org.jetbrains.kotlin.psi.KtModifierListOwner;
import org.jetbrains.kotlin.psi.KtNamedDeclaration;
import org.jetbrains.kotlin.psi.KtNamedFunction;
import org.jetbrains.kotlin.psi.KtNullableType;
import org.jetbrains.kotlin.psi.KtObjectDeclaration;
import org.jetbrains.kotlin.psi.KtPackageDirective;
import org.jetbrains.kotlin.psi.KtParameter;
import org.jetbrains.kotlin.psi.KtPrimaryConstructor;
import org.jetbrains.kotlin.psi.KtProperty;
import org.jetbrains.kotlin.psi.KtPropertyAccessor;
import org.jetbrains.kotlin.psi.KtQualifiedExpression;
import org.jetbrains.kotlin.psi.KtReferenceExpression;
import org.jetbrains.kotlin.psi.KtSecondaryConstructor;
import org.jetbrains.kotlin.psi.KtSimpleNameExpression;
import org.jetbrains.kotlin.psi.KtTreeVisitorVoid;
import org.jetbrains.kotlin.psi.KtTypeAlias;
import org.jetbrains.kotlin.psi.KtTypeElement;
import org.jetbrains.kotlin.psi.KtTypeParameterListOwner;
import org.jetbrains.kotlin.psi.KtTypeReference;
import org.jetbrains.kotlin.psi.KtUserType;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

public class KtParser implements AutoCloseable {
  private static final Logger logger = LoggerFactory.getLogger(GrpcServer.class);

  // Matches a dotted identifier chain -- letters/digits/underscores only. Rejects any receiver
  // text with parentheses (a call chain) so we don't record `foo(x).bar(y).Baz` as an FQN.
  private static final Pattern QUALIFIED_NAME =
      Pattern.compile("[A-Za-z_][A-Za-z0-9_]*(\\.[A-Za-z_][A-Za-z0-9_]*)+");

  // Standard reverse-DNS and JVM ecosystem root segments that identify multi-segment
  // package-qualified function calls (e.g. `com.vendor.tools.configure()`) even when the
  // calling file belongs to a different package root.
  private static final Set<String> STANDARD_PACKAGE_ROOTS =
      Set.of(
          "android",
          "androidx",
          "com",
          "dev",
          "edu",
          "gov",
          "io",
          "jakarta",
          "java",
          "javax",
          "kotlin",
          "kotlinx",
          "mil",
          "net",
          "org",
          "scala");

  private static final Set<String> SHADOWED_RECEIVER_KEYWORDS = Set.of("this", "super", "it");

  private final Disposable disposable = Disposer.newDisposable();
  private final CompilerConfiguration compilerConf = createCompilerConfiguration();
  private final KotlinCoreEnvironment env =
      KotlinCoreEnvironment.createForProduction(
          disposable, compilerConf, EnvironmentConfigFiles.JVM_CONFIG_FILES);
  private final VirtualFileManager vfm = VirtualFileManager.getInstance();
  private final PsiManager psiManager = PsiManager.getInstance(env.getProject());
  private boolean closed;

  public ParsedPackageData parseClasses(List<Path> files) {
    if (closed) {
      throw new IllegalStateException("Kotlin parser is closed");
    }
    ParsedPackageData data = new ParsedPackageData();
    Set<String> publicTypes = new TreeSet<>();
    List<KtFile> ktFiles = loadKtFiles(files);
    KtBatchSummary batchSummary = KtBatchSummary.fromFiles(ktFiles);

    for (KtFile ktFile : ktFiles) {
      logKtFile(ktFile);
      KtFileVisitor visitor = new KtFileVisitor(batchSummary);
      ktFile.accept(visitor);
      data.merge(visitor.packageData);
      publicTypes.addAll(visitor.publicTypes);
    }

    pruneParsedPackageData(data, publicTypes);
    return data;
  }

  private List<KtFile> loadKtFiles(List<Path> files) {
    List<KtFile> ktFiles = new ArrayList<>(files.size());
    for (Path file : files) {
      VirtualFile virtualFile = vfm.findFileByNioPath(file);
      if (virtualFile == null) {
        throw new IllegalArgumentException("File not found: " + file);
      }
      ktFiles.add((KtFile) psiManager.findFile(virtualFile));
    }
    return ktFiles;
  }

  private static void logKtFile(KtFile ktFile) {
    logger.debug("ktFile: {}", ktFile);
    logger.debug("name: {}", ktFile.getName());
    logger.debug("script: {}", ktFile.getScript());
    logger.debug("declarations: {}", ktFile.getDeclarations());
    logger.debug(
        "classes: {}",
        Arrays.stream(ktFile.getClasses()).map(Object::toString).collect(Collectors.joining(", ")));
    logger.debug("import directives: {}", ktFile.getImportDirectives());
    logger.debug("import list: {}", ktFile.getImportList());
  }

  private static void pruneParsedPackageData(ParsedPackageData data, Set<String> publicTypes) {
    data.usedTypes.removeAll(data.packages);
    data.exportedTypes.removeAll(data.packages);
    data.defaultImportSamePackageTypes.removeAll(data.packages);
    data.defaultImportSamePackageTypes.removeAll(data.declaredTypes);
    data.defaultImportSamePackageTypes.removeAll(data.usedTypes);
    data.defaultImportSamePackageExportedTypes.removeAll(data.packages);
    data.defaultImportSamePackageExportedTypes.removeAll(data.declaredTypes);
    data.defaultImportSamePackageExportedTypes.removeAll(data.exportedTypes);
    // Imports identify names, not overloads. Preserve ambiguity for publication-aware grouping.
    data.ambiguousInternalTypes.addAll(data.internalTypes);
    data.ambiguousInternalTypes.retainAll(publicTypes);
  }

  @Override
  public void close() {
    if (!closed) {
      closed = true;
      Disposer.dispose(disposable);
    }
  }

  private static CompilerConfiguration createCompilerConfiguration() {
    CompilerConfiguration conf = new CompilerConfiguration();
    conf.put(CommonConfigurationKeys.MODULE_NAME, "bazel-module");
    // Kotlin 2.4's KotlinCoreEnvironment requires an ExtensionStorage to be registered on
    // CompilerConfiguration. Configure it reflectively when present so this parser builds and
    // runs against both Kotlin 2.2/2.3 and Kotlin 2.4+.
    configureKotlin24ExtensionStorageIfPresent(conf);

    return conf;
  }

  private static void configureKotlin24ExtensionStorageIfPresent(CompilerConfiguration conf) {
    try {
      Class<?> keysClass = Class.forName("org.jetbrains.kotlin.cli.FrontendConfigurationKeysKt");
      Class<?> storageClass =
          Class.forName(
              "org.jetbrains.kotlin.compiler.plugin.CompilerPluginRegistrar$ExtensionStorage");
      Method setter =
          keysClass.getMethod("setExtensionsStorage", CompilerConfiguration.class, storageClass);
      Object storage = storageClass.getDeclaredConstructor().newInstance();
      setter.invoke(null, conf, storage);
    } catch (ClassNotFoundException | NoSuchMethodException ignored) {
      // Kotlin < 2.4 does not have FrontendConfigurationKeysKt.setExtensionsStorage.
    } catch (ReflectiveOperationException e) {
      throw new IllegalStateException(
          "Failed to configure Kotlin compiler plugin extension storage", e);
    }
  }

  // Matches the key ClasspathParser uses for constructors.
  private static final String CONSTRUCTOR_NAME = "<init>";

  // Auto-imported names from kotlin.*, kotlin.collections.*, kotlin.io.* etc. These should
  // not trigger the same-package fallback in the resolver. Only the bare simple names that
  // can appear in source without an explicit import are listed.
  private static final Set<String> KOTLIN_WELL_KNOWN_TYPES =
      Set.of(
          // Type system
          "Any",
          "Nothing",
          "Unit",
          // Primitive wrappers
          "Boolean",
          "Byte",
          "Char",
          "Double",
          "Float",
          "Int",
          "Long",
          "Short",
          // Strings / text
          "CharSequence",
          "String",
          // Numbers / arrays
          "Number",
          "Array",
          "BooleanArray",
          "ByteArray",
          "CharArray",
          "DoubleArray",
          "FloatArray",
          "IntArray",
          "LongArray",
          "ShortArray",
          // Throwables
          "Throwable",
          "Exception",
          "Error",
          "RuntimeException",
          "IllegalArgumentException",
          "IllegalStateException",
          "NullPointerException",
          "UnsupportedOperationException",
          "IndexOutOfBoundsException",
          "ClassCastException",
          // Common types
          "Comparable",
          "Cloneable",
          "Enum",
          "Lazy",
          "Pair",
          "Triple",
          // Kotlin/JVM default imports
          "JvmStatic",
          "Class",
          "Math",
          "System",
          "Thread",
          "Throws",
          "Suppress",
          "Void",
          // kotlin.annotation
          "Retention",
          "Target",
          // kotlin.collections
          "Collection",
          "MutableCollection",
          "Iterable",
          "MutableIterable",
          "Iterator",
          "MutableIterator",
          "List",
          "MutableList",
          "ListIterator",
          "MutableListIterator",
          "Map",
          "MutableMap",
          "Set",
          "MutableSet",
          "Sequence",
          // Remaining public classes, type aliases and built-ins in the default-import packages
          "AbstractCollection",
          "AbstractIterator",
          "AbstractList",
          "AbstractMap",
          "AbstractMutableCollection",
          "AbstractMutableList",
          "AbstractMutableMap",
          "AbstractMutableSet",
          "AbstractSet",
          "AccessDeniedException",
          "Annotation",
          "AnnotationRetention",
          "AnnotationTarget",
          "ArrayDeque",
          "ArrayList",
          "BooleanIterator",
          "BuilderInference",
          "ByteIterator",
          "CharCategory",
          "CharDirectionality",
          "CharIterator",
          "CharProgression",
          "CharRange",
          "CharacterCodingException",
          "Charsets",
          "ClosedFloatingPointRange",
          "ClosedRange",
          "Comparator",
          "ConcurrentModificationException",
          "ConsistentCopyVisibility",
          "ContextFunctionTypeParams",
          "DeepRecursiveFunction",
          "DeepRecursiveScope",
          "DeprecatedSinceKotlin",
          "DeprecationLevel",
          "DoubleIterator",
          "DslMarker",
          "ExperimentalContextParameters",
          "ExperimentalMultiplatform",
          "ExperimentalStdlibApi",
          "ExperimentalSubclassOptIn",
          "ExperimentalUnsignedTypes",
          "ExposedCopyVisibility",
          "ExtensionFunctionType",
          "FileAlreadyExistsException",
          "FileSystemException",
          "FileTreeWalk",
          "FileWalkDirection",
          "FloatIterator",
          "Function",
          "Function0",
          "Function1",
          "Function2",
          "Function3",
          "Function4",
          "Function5",
          "Function6",
          "Function7",
          "Function8",
          "Function9",
          "Function10",
          "Function11",
          "Function12",
          "Function13",
          "Function14",
          "Function15",
          "Function16",
          "Function17",
          "Function18",
          "Function19",
          "Function20",
          "Function21",
          "Function22",
          "Grouping",
          "HashMap",
          "HashSet",
          "HexFormat",
          "IgnorableReturnValue",
          "ImplicitlyActualizedByJvmDeclaration",
          "IndexedValue",
          "IntIterator",
          "IntProgression",
          "IntRange",
          "JvmDefault",
          "JvmDefaultWithCompatibility",
          "JvmDefaultWithoutCompatibility",
          "JvmExposeBoxed",
          "JvmField",
          "JvmInline",
          "JvmMultifileClass",
          "JvmName",
          "JvmOverloads",
          "JvmRecord",
          "JvmRepeatable",
          "JvmSerializableLambda",
          "JvmSuppressWildcards",
          "JvmSynthetic",
          "JvmWildcard",
          "KotlinNullPointerException",
          "KotlinReflectionNotSupportedError",
          "KotlinVersion",
          "LazyThreadSafetyMode",
          "LinkedHashMap",
          "LinkedHashSet",
          "LongIterator",
          "LongProgression",
          "LongRange",
          "MatchGroup",
          "MatchGroupCollection",
          "MatchNamedGroupCollection",
          "MatchResult",
          "Metadata",
          "MustBeDocumented",
          "MustUseReturnValues",
          "NoSuchElementException",
          "NoSuchFileException",
          "NoWhenBranchMatchedException",
          "NotImplementedError",
          "OnErrorAction",
          "OpenEndRange",
          "OptIn",
          "OptionalExpectation",
          "OverloadResolutionByLambdaReturnType",
          "ParameterName",
          "PublishedApi",
          "PurelyImplements",
          "RandomAccess",
          "Regex",
          "RegexOption",
          "Repeatable",
          "ReplaceWith",
          "RequiresOptIn",
          "Result",
          "SequenceScope",
          "ShortIterator",
          "SinceKotlin",
          "Strictfp",
          "SubclassOptInRequired",
          "Synchronized",
          "Transient",
          "TypeCastException",
          "Typography",
          "UByte",
          "UByteArray",
          "UInt",
          "UIntArray",
          "UIntProgression",
          "UIntRange",
          "ULong",
          "ULongArray",
          "ULongProgression",
          "ULongRange",
          "UShort",
          "UShortArray",
          "UninitializedPropertyAccessException",
          "UnsafeVariance",
          "Volatile");

  public static class KtFileVisitor extends KtTreeVisitorVoid {
    final ParsedPackageData packageData = new ParsedPackageData();
    private final Set<String> publicTypes = new TreeSet<>();
    private final KtBatchSummary batchSummary;

    private Stack<Visibility> visibilityStack = new Stack<>();
    private Set<String> fileLevelTypeNames = Set.of();
    private Stack<Set<String>> lexicalTypeNames = new Stack<>();
    private HashMap<String, String> fqImportByNameOrAlias = new HashMap<>();

    // Track inline functions and their dependencies
    private String currentInlineFunction = null;
    private Set<String> currentInlineFunctionDeps = null;

    // Track extension functions and their dependencies
    private String currentExtensionFunction = null;
    private String currentExtensionReceiverType = null;
    private Set<String> currentExtensionFunctionDeps = null;

    // Track property delegates and their dependencies
    private boolean currentlyInPropertyDelegate = false;
    private Set<String> currentPropertyDelegateDeps = null;

    // Track when we're inside a componentN() function to detect its dependencies
    private String currentComponentFunction = null;
    private Set<String> currentComponentFunctionDeps = null;

    public KtFileVisitor() {
      this(KtBatchSummary.empty());
    }

    KtFileVisitor(KtBatchSummary batchSummary) {
      this.batchSummary = batchSummary;
    }

    @Override
    public void visitPackageDirective(KtPackageDirective packageDirective) {
      packageData.packages.add(packageDirective.getQualifiedName());
      super.visitPackageDirective(packageDirective);
    }

    @Override
    public void visitKtFile(KtFile file) {
      fileLevelTypeNames =
          file.getDeclarations().stream()
              .filter(
                  declaration ->
                      declaration instanceof KtClass
                          || declaration instanceof KtObjectDeclaration
                          || declaration instanceof KtTypeAlias)
              .map(KtNamedDeclaration.class::cast)
              .map(KtNamedDeclaration::getName)
              .filter(Objects::nonNull)
              .collect(Collectors.toUnmodifiableSet());
      if (file.hasTopLevelCallables()) {
        FqName outerClassFqName = javaClassNameForKtFile(file);
        packageData.perClassData.put(outerClassFqName.toString(), new PerClassData());
      }
      super.visitKtFile(file);
      fileLevelTypeNames = Set.of();
    }

    @Override
    public void visitBlockExpression(KtBlockExpression expression) {
      int localScopes = 0;
      for (KtExpression statement : expression.getStatements()) {
        // Unlike file and class members, local types enter scope in declaration order.
        if (statement instanceof KtClass || statement instanceof KtObjectDeclaration) {
          pushLexicalTypeNames(List.of((KtDeclaration) statement));
          localScopes++;
        }
        statement.accept(this);
      }
      for (int i = 0; i < localScopes; i++) {
        popLexicalTypeNames();
      }
    }

    @Override
    public void visitImportDirective(KtImportDirective importDirective) {
      FqName importName = importDirective.getImportedFqName();
      if (importDirective.isAllUnder()) {
        packageData.wildcardImports.add(importName.asString() + ".*");
      }
      boolean foundClass = false;
      int segmentCount = 0;
      List<Name> pathSegments = importName.pathSegments();
      for (Name importPart : pathSegments) {
        segmentCount++;
        // If there is a class-like component, treat that prefix as the outer type.
        if (isLikelyClassNameInImportPath(
            importPart.asString(), segmentCount < pathSegments.size())) {
          foundClass = true;
          break;
        }
      }
      if (foundClass) {
        FqName className =
            new FqName(
                pathSegments.subList(0, segmentCount).stream()
                    .map(Name::asString)
                    .collect(Collectors.joining(".")));
        String localName = importDirective.getAliasName();
        if (localName == null) {
          localName = importName.shortName().toString();
        }
        packageData.usedTypes.add(className.toString());
        fqImportByNameOrAlias.put(localName, importName.toString());
      } else {
        if (importDirective.isAllUnder()) {
          // If it's a wildcard import with no obvious class name, assume it's a package.
          packageData.usedPackagesWithoutSpecificTypes.add(importName.asString());
        } else {
          // If it's not a wildcard import and lacks an obvious class name, assume it's a function
          // in a package.
          packageData.usedPackagesWithoutSpecificTypes.add(importName.parent().asString());
          // Also record the full import (e.g. com.example.logging.getLogger) as a used type. For a
          // split
          // package, class-level resolution can then map the symbol to a single artifact via the
          // class index, which lists top-level functions under their package. The parent package
          // above remains the fallback for wholly-owned packages.
          packageData.usedTypes.add(importName.asString());
        }
      }
      super.visitImportDirective(importDirective);
    }

    @Override
    public void visitClass(KtClass clazz) {
      pushState(clazz);
      pushLexicalTypeNames(clazz.getDeclarations());
      if (clazz.isLocal() || !isVisible()) {
        super.visitClass(clazz);
        popLexicalTypeNames();
        popState(clazz);
        return;
      }
      recordClassAnnotations(clazz);
      recordTopLevelVisibility(clazz, clazz.getFqName());
      recordDeclaredType(clazz, clazz.getFqName());
      addExportedSuperTypes(clazz);
      super.visitClass(clazz);
      popLexicalTypeNames();
      popState(clazz);
    }

    @Override
    public void visitTypeAlias(KtTypeAlias alias) {
      pushState(alias);
      if (isVisible()) {
        recordDeclaredType(alias, alias.getFqName());
        recordTopLevelVisibility(alias, alias.getFqName());
      }
      super.visitTypeAlias(alias);
      popState(alias);
    }

    @Override
    public void visitObjectDeclaration(KtObjectDeclaration object) {
      pushState(object);
      pushLexicalTypeNames(object.getDeclarations());
      if (object.isLocal() || !isVisible()) {
        super.visitObjectDeclaration(object);
        popLexicalTypeNames();
        popState(object);
        return;
      }

      recordClassAnnotations(object);
      recordTopLevelVisibility(object, object.getFqName());
      recordDeclaredType(object, object.getFqName());
      addExportedSuperTypes(object);

      super.visitObjectDeclaration(object);
      popLexicalTypeNames();
      popState(object);
    }

    @Override
    public void visitPrimaryConstructor(KtPrimaryConstructor constructor) {
      recordConstructor(constructor);
      super.visitPrimaryConstructor(constructor);
    }

    @Override
    public void visitSecondaryConstructor(KtSecondaryConstructor constructor) {
      recordConstructor(constructor);
      super.visitSecondaryConstructor(constructor);
    }

    private void recordConstructor(KtConstructor<?> constructor) {
      recordMethodAnnotations(constructor, CONSTRUCTOR_NAME);
      recordInternalDeclaration(constructor);
      if (!isVisible() || constructor.hasModifier(KtTokens.PRIVATE_KEYWORD)) {
        return;
      }
      if (!KtPsiSupport.isInLocalOrAnonymousClass(constructor)) {
        // A constructor's parameter is part of its signature even when its property is private.
        addExportedParameterTypes(constructor.getValueParameters());
      }
    }

    @Override
    public void visitPropertyAccessor(KtPropertyAccessor accessor) {
      recordPropertyAccessorAnnotations(accessor);
      recordInternalDeclaration(accessor);
      super.visitPropertyAccessor(accessor);
    }

    @Override
    public void visitParameter(KtParameter parameter) {
      if (parameter.hasValOrVar()) {
        recordPropertyAnnotations(parameter, parameter.getName());
      } else if (isPrimaryConstructorParam(parameter)) {
        recordExplicitConstructorParamAnnotations(parameter);
      }
      pushState(parameter);
      if (isExportedPrimaryConstructorProperty(parameter)) {
        KtTypeReference typeReference = parameter.getTypeReference();
        if (typeReference != null) {
          addExportedTypeIfNeeded(typeReference);
        }
      }
      super.visitParameter(parameter);
      popState(parameter);
    }

    private boolean isPrimaryConstructorParam(KtParameter parameter) {
      PsiElement parent = parameter.getParent();
      return parent != null && parent.getParent() instanceof KtPrimaryConstructor;
    }

    private boolean isExportedPrimaryConstructorProperty(KtParameter parameter) {
      return parameter.hasValOrVar()
          && isVisible()
          && !KtPsiSupport.isInLocalOrAnonymousClass(parameter);
    }

    private boolean isNonExportedMember(KtDeclaration declaration, boolean isLocal) {
      if (isLocal || !isVisible()) {
        return true;
      }
      return isObjectLiteralMember(declaration)
          || KtPsiSupport.isInLocalOrAnonymousClass(declaration);
    }

    @Override
    public void visitProperty(KtProperty property) {
      recordPropertyAnnotations(property, property.getName());
      pushState(property);
      if (isNonExportedMember(property, property.isLocal())) {
        super.visitProperty(property);
        popState(property);
        return;
      }

      recordTopLevelVisibility(property, packageQualifiedName(property));

      KtTypeReference typeReference = property.getTypeReference();
      if (typeReference != null) {
        addExportedTypeIfNeeded(typeReference);
      }

      recordDeclaredType(property, packageQualifiedName(property, property.getName()));

      // Check if this property has a delegate (uses 'by' keyword)
      if (property.hasDelegate()) {
        FqName propertyFqName = getPropertyFqName(property);
        currentlyInPropertyDelegate = true;
        currentPropertyDelegateDeps = new TreeSet<>();

        // Get delegate expression to determine delegate type
        KtExpression delegateExpression = property.getDelegateExpression();
        String delegateType = "unknown";
        if (delegateExpression != null) {
          delegateType = getDelegateType(delegateExpression);
          logger.debug(
              "Found property delegate: "
                  + propertyFqName
                  + " with delegate type: "
                  + delegateType);
        }
      }

      super.visitProperty(property);

      // If this was a property delegate, add its dependencies to exported types
      if (property.hasDelegate() && currentlyInPropertyDelegate) {
        packageData.exportedTypes.addAll(currentPropertyDelegateDeps);
        logger.debug(
            "Property delegate "
                + getPropertyFqName(property)
                + " added "
                + currentPropertyDelegateDeps.size()
                + " exported types (from property delegate): "
                + currentPropertyDelegateDeps);
        currentlyInPropertyDelegate = false;
        currentPropertyDelegateDeps = null;
      }

      popState(property);
    }

    @Override
    public void visitNamedFunction(KtNamedFunction function) {
      recordMethodAnnotations(function, function.getName());
      pushState(function);
      if (isNonExportedMember(function, function.isLocal())) {
        super.visitNamedFunction(function);
        popState(function);
        return;
      }

      recordTopLevelVisibility(function, packageQualifiedName(function));
      recordDeclaredType(function, packageQualifiedName(function, function.getName()));
      addExportedParameterTypes(function.getValueParameters());

      // Check if this is a componentN() function for destructuring
      boolean isComponentFunction =
          function.getName() != null
              && function.getName().startsWith("component")
              && function.hasModifier(KtTokens.OPERATOR_KEYWORD);
      if (isComponentFunction) {
        // Start tracking dependencies for this componentN() function
        FqName functionFqName = getFunctionFqName(function);
        currentComponentFunction = functionFqName.toString();
        currentComponentFunctionDeps = new TreeSet<>();
        logger.debug("Found componentN() function: " + currentComponentFunction);
      }

      // Check if this is an inline function
      boolean isInline = function.hasModifier(KtTokens.INLINE_KEYWORD);
      logger.debug(
          "Checking function: "
              + function.getName()
              + ", isInline: "
              + isInline
              + ", modifiers: "
              + function.getModifierList());
      if (isInline) {
        // Start tracking dependencies for this inline function
        FqName functionFqName = getFunctionFqName(function);
        currentInlineFunction = functionFqName.toString();
        currentInlineFunctionDeps = new TreeSet<>();
        logger.debug("Found inline function: " + currentInlineFunction);
      }
      // Check if this is an extension function
      boolean isExtension = function.getReceiverTypeReference() != null;
      logger.debug("Checking function: " + function.getName() + ", isExtension: " + isExtension);
      if (isExtension) {
        // Start tracking dependencies for this extension function
        FqName functionFqName = getFunctionFqName(function);
        currentExtensionFunction = functionFqName.toString();
        currentExtensionFunctionDeps = new TreeSet<>();

        // Get receiver type
        KtTypeReference receiverTypeRef = function.getReceiverTypeReference();
        if (receiverTypeRef != null) {
          currentExtensionReceiverType = getTypeString(receiverTypeRef);
          logger.debug(
              "Found extension function: "
                  + currentExtensionFunction
                  + " extending "
                  + currentExtensionReceiverType);
        } else {
          currentExtensionReceiverType = "unknown";
        }
      }

      if (hasMainFunctionShape(function)) {
        if (function.isTopLevel()) {
          FqName outerClassFqName = javaClassNameForKtFile(function.getContainingKtFile());
          String outerClassName = outerClassFqName.shortName().asString();
          packageData.mainClasses.add(outerClassName);
        } else if (function.getParent().getParent() instanceof KtObjectDeclaration) {
          // The parent is a class/object body, then the next parent should be a class or object.
          KtObjectDeclaration object = (KtObjectDeclaration) function.getParent().getParent();
          FqName relativeFqName =
              packageRelativeName(object.getFqName(), object.getContainingKtFile());
          if (isJvmStatic(function)) {
            // A companion's static main is emitted on its containing class. A named object's
            // static main is emitted on the object itself; nested types use JVM `$` separators
            // (e.g. `Outer$Inner`).
            FqName targetFqName = object.isCompanion() ? relativeFqName.parent() : relativeFqName;
            packageData.mainClasses.add(KtPsiSupport.nestedJvmBinaryName(targetFqName));
          } else {
            packageData.mainClasses.add(relativeFqName.asString());
          }
        }
      }

      KtTypeReference returnType = function.getTypeReference();
      if (returnType != null) {
        addExportedTypeIfNeeded(returnType);
      }

      // Visit the function body to collect dependencies
      super.visitNamedFunction(function);

      // If this was an inline function, add its dependencies to exported types
      if (isInline) {
        packageData.exportedTypes.addAll(currentInlineFunctionDeps);
        logger.debug(
            "Inline function "
                + currentInlineFunction
                + " added "
                + currentInlineFunctionDeps.size()
                + " exported types (from inline function): "
                + currentInlineFunctionDeps);
        currentInlineFunction = null;
        currentInlineFunctionDeps = null;
      }
      // If this was an extension function, add its dependencies to exported types
      if (isExtension) {
        packageData.exportedTypes.addAll(currentExtensionFunctionDeps);
        logger.debug(
            "Extension function "
                + currentExtensionFunction
                + " extending "
                + currentExtensionReceiverType
                + " added "
                + currentExtensionFunctionDeps.size()
                + " exported types (from extension function): "
                + currentExtensionFunctionDeps);
        currentExtensionFunction = null;
        currentExtensionReceiverType = null;
        currentExtensionFunctionDeps = null;
      }

      // If this was a componentN() function, add its dependencies to exported types since
      // they'll be needed for destructuring
      if (isComponentFunction) {
        packageData.exportedTypes.addAll(currentComponentFunctionDeps);
        logger.debug(
            "ComponentN function "
                + currentComponentFunction
                + " uses: "
                + currentComponentFunctionDeps);
        currentComponentFunction = null;
        currentComponentFunctionDeps = null;
      }

      popState(function);
    }

    @Override
    public void visitQualifiedExpression(KtQualifiedExpression expression) {
      if (logger.isDebugEnabled()) {
        logger.debug("Qualified expression: " + expression.getText());
      }

      super.visitQualifiedExpression(expression);
    }

    @Override
    public void visitTypeReference(KtTypeReference reference) {
      logger.debug("Type reference: " + reference.getText());

      // Type references in any position (parameters, return types, properties, supertypes,
      // is/as casts, annotations) flow through the shared resolver:
      //   - FQN names like com.example.Foo are reconstructed from the qualifier chain and
      //     pass through as-is.
      //   - Bare imported names resolve via the import map.
      //   - Bare class-like names not in imports fall back to the file's package
      //     (split-package case), unless they are well-known kotlin.* types.
      // Generic type arguments are KtTypeReference children and are visited via super.
      KtTypeElement rootType = getRootType(reference);
      if (rootType instanceof KtUserType) {
        KtUserType userType = (KtUserType) rootType;
        String name =
            userType.getQualifier() != null
                ? reconstructQualifiedName(userType)
                : userType.getReferencedName();
        // Gate bare names so value-like identifiers do not trigger the same-package fallback.
        // FQN names always have dots and pass through.
        if (name != null && (name.contains(".") || isLikelyClassName(name))) {
          FqName filePackage = reference.getContainingKtFile().getPackageFqName();
          String currentPackage = filePackage.isRoot() ? null : filePackage.asString();
          resolveTypeName(name, currentPackage, DefaultImportMode.USED)
              .ifPresent(packageData.usedTypes::add);
        }
      }

      super.visitTypeReference(reference);
    }

    @Override
    public void visitReferenceExpression(KtReferenceExpression reference) {
      if (logger.isDebugEnabled()) {
        logger.debug("Reference expression: " + reference.getText());
      }

      super.visitReferenceExpression(reference);
    }

    @Override
    public void visitSimpleNameExpression(KtSimpleNameExpression expression) {
      logger.debug(
          "Simple name expression: {}, Referenced name: {}",
          expression.getText(),
          expression.getReferencedName());

      String referencedName = expression.getReferencedName();
      if (isLikelyClassName(referencedName)) {
        trackClassUsage(referencedName, currentInlineFunction, currentInlineFunctionDeps);
        trackClassUsage(referencedName, currentExtensionFunction, currentExtensionFunctionDeps);
        if (currentlyInPropertyDelegate) {
          trackClassUsage(referencedName, "property delegate", currentPropertyDelegateDeps);
        }
        trackClassUsage(referencedName, currentComponentFunction, currentComponentFunctionDeps);
      }

      super.visitSimpleNameExpression(expression);
    }

    private void trackClassUsage(String referencedName, String context, Set<String> deps) {
      if (context == null || deps == null || isInnerLexicallyDeclaredType(referencedName)) {
        return;
      }
      if (fqImportByNameOrAlias.containsKey(referencedName)) {
        String fqName = fqImportByNameOrAlias.get(referencedName);
        deps.add(fqName);
        logger.debug(context + " uses class: " + fqName);
      } else if (fileLevelTypeNames.contains(referencedName)) {
        return;
      } else if (referencedName.contains(".")) {
        deps.add(referencedName);
        logger.debug(context + " uses class: " + referencedName);
      } else {
        logger.debug(context + " uses unresolved class: " + referencedName);
      }
    }

    @Override
    public void visitCallExpression(KtCallExpression expression) {
      if (logger.isDebugEnabled()) {
        logger.debug("AST: Call expression: " + expression.getText());
      }

      KtExpression calleeExpression = expression.getCalleeExpression();
      if (calleeExpression != null) {
        // Same-package bare constructor call: SamePackageHelper(args). A qualified call's
        // selector (receiver.Name()) is resolved by visitDotQualifiedExpression instead.
        if (!isQualifiedSelector(expression)) {
          recordSamePackageClassIfBare(calleeExpression, expression, /* includeFunctions= */ true);
        }
      }

      super.visitCallExpression(expression);
    }

    @Override
    public void visitDotQualifiedExpression(KtDotQualifiedExpression expression) {
      if (logger.isDebugEnabled()) {
        logger.debug("AST: Dot qualified expression: " + expression.getText());
      }

      KtExpression selectorExpression = expression.getSelectorExpression();
      KtExpression receiverExpression = expression.getReceiverExpression();
      if (selectorExpression instanceof KtCallExpression) {
        KtCallExpression callExpr = (KtCallExpression) selectorExpression;
        if (receiverExpression != null && callExpr.getCalleeExpression() != null) {
          String functionName = callExpr.getCalleeExpression().getText();
          String resolvedReceiver = resolveImportedExpressionReceiver(receiverExpression);
          // FQN constructor / static call: com.example.ClassName(args) or
          // com.example.ClassName.fn() — when the call's name is a class-like
          // identifier and the receiver is a dotted identifier chain (not an arbitrary
          // call chain like `foo(x).bar(y)`), record the full qualified type.
          if (isLikelyClassName(functionName)
              && isPackageQualifiedTypeReceiver(receiverExpression, resolvedReceiver)) {
            packageData.usedTypes.add(resolvedReceiver + "." + functionName);
          } else if (isLowerCaseIdentifier(functionName)
              && isPackageQualifiedFunctionReceiver(receiverExpression, resolvedReceiver)) {
            packageData.usedTypes.add(resolvedReceiver + "." + functionName);
          }
        }

        // Same-package bare class method receiver: SamePackageHelper.create() —
        // a single class-like identifier as the receiver, with no import. This
        // matters for split packages where the class lives in a different Bazel target.
        recordSamePackageClassIfBare(receiverExpression, expression, /* includeFunctions= */ false);
      } else if (selectorExpression instanceof KtSimpleNameExpression) {
        // FQN class reference as the selector of a DQE chain:
        // com.example.ClassName.staticMember or com.example.ClassName.staticMethod()
        // is parsed as outer-DQE(receiver=com.example.ClassName, selector=staticMethod()),
        // and the inner DQE here has receiver=com.example, selector=ClassName.
        String selectorName = ((KtSimpleNameExpression) selectorExpression).getReferencedName();
        String resolvedReceiver = resolveImportedExpressionReceiver(receiverExpression);
        if (isLikelyClassName(selectorName)
            && isPackageQualifiedTypeReceiver(receiverExpression, resolvedReceiver)) {
          packageData.usedTypes.add(resolvedReceiver + "." + selectorName);
        }
      }

      super.visitDotQualifiedExpression(expression);
    }

    private boolean isQualifiedName(String text) {
      return QUALIFIED_NAME.matcher(text).matches();
    }

    private FqName packageRelativeName(FqName name, KtFile file) {
      return FqNamesUtilKt.tail(name, file.getPackageFqName());
    }

    private boolean hasMainFunctionShape(KtNamedFunction function) {
      // TODO: Check return type
      if (!"main".equals(function.getName())
          || function.hasModifier(KtTokens.INTERNAL_KEYWORD)
          || function.hasModifier(KtTokens.PROTECTED_KEYWORD)
          || function.hasModifier(KtTokens.PRIVATE_KEYWORD)) {
        return false;
      }
      List<KtParameter> parameters = function.getValueParameters();
      if (parameters.size() > 1) {
        return false;
      } else if (parameters.size() == 1) {
        KtParameter parameter = parameters.get(0);
        boolean isValidMainArgs =
            (parameter.isVarArg() && parameter.getTypeReference().getTypeText().equals("String"))
                || parameter.getTypeReference().getTypeText().equals("Array<String>");
        if (!isValidMainArgs) {
          return false;
        }
      }
      return true;
    }

    private boolean isVisible() {
      return !visibilityStack.contains(Visibility.PRIVATE);
    }

    /** True when the declaration currently being visited is itself declared {@code internal}. */
    private boolean isInternal() {
      return !visibilityStack.isEmpty() && visibilityStack.peek() == Visibility.INTERNAL;
    }

    private boolean isTopLevel(KtElement element) {
      return element.getParent() instanceof KtFile;
    }

    /**
     * Records top-level visibility so grouping can distinguish ambiguous internal imports. Only
     * top-level symbols are recorded: coupling is package-to-package and nested members aren't
     * importable on their own. The name must match what an importer records for {@code import
     * a.b.foo} (see {@link #visitImportDirective}) -- i.e. {@code a.b.foo} for a function/property,
     * not its {@code a.b.FooKt.foo} JVM identity.
     */
    private void recordTopLevelVisibility(KtElement declaration, FqName fqName) {
      if (fqName != null && isTopLevel(declaration)) {
        if (isInternal()) {
          packageData.internalTypes.add(fqName.toString());
        } else if (visibilityStack.peek() == Visibility.PUBLIC) {
          publicTypes.add(fqName.toString());
        }
      }
    }

    /**
     * The package-qualified simple name (e.g. {@code a.b.foo}), matching an importer's used type.
     */
    private FqName packageQualifiedName(KtNamedDeclaration declaration) {
      String name = declaration.getName();
      if (name == null) {
        return null;
      }
      return declaration.getContainingKtFile().getPackageFqName().child(Name.identifier(name));
    }

    private void recordDeclaredType(KtElement declaration, FqName fqName) {
      if (fqName != null && isTopLevel(declaration)) {
        packageData.declaredTypes.add(fqName.toString());
      }
    }

    private FqName packageQualifiedName(KtElement declaration, String name) {
      if (name == null) {
        return null;
      }
      return declaration.getContainingKtFile().getPackageFqName().child(Name.identifier(name));
    }

    private void recordClassAnnotations(KtClassOrObject declaration) {
      PerClassData data = new PerClassData();
      annotationNames(declaration).forEach(data::addAnnotation);
      packageData.perClassData.put(declaration.getFqName().toString(), data);
    }

    private void recordMethodAnnotations(KtDeclaration method, String name) {
      PerClassData owner = ownerData(method);
      if (name != null && owner != null) {
        annotationNames(method).forEach(annotation -> owner.addMethodAnnotation(name, annotation));
      }
    }

    private void recordPropertyAnnotations(KtDeclaration property, @Nullable String name) {
      PerClassData owner = ownerData(property);
      if (name == null || owner == null) {
        return;
      }
      for (KtAnnotationEntry entry : property.getAnnotationEntries()) {
        resolveAnnotationEntry(entry)
            .ifPresent(
                annotation ->
                    applyPropertyAnnotation(
                        owner, name, annotation, KtPsiSupport.useSiteTarget(entry)));
      }
    }

    private static void applyPropertyAnnotation(
        PerClassData owner,
        String propertyName,
        String annotation,
        @Nullable AnnotationUseSiteTarget target) {
      if (target == AnnotationUseSiteTarget.PROPERTY_GETTER) {
        owner.addMethodAnnotation(KtPsiSupport.jvmGetterName(propertyName), annotation);
      } else if (target == AnnotationUseSiteTarget.PROPERTY_SETTER
          || target == AnnotationUseSiteTarget.SETTER_PARAMETER) {
        owner.addMethodAnnotation(KtPsiSupport.jvmSetterName(propertyName), annotation);
      } else if (target == AnnotationUseSiteTarget.CONSTRUCTOR_PARAMETER) {
        owner.addMethodAnnotation(CONSTRUCTOR_NAME, annotation);
      } else {
        owner.addFieldAnnotation(propertyName, annotation);
      }
    }

    private void recordExplicitConstructorParamAnnotations(KtParameter parameter) {
      PerClassData owner = ownerData(parameter);
      if (owner == null) {
        return;
      }
      for (KtAnnotationEntry entry : parameter.getAnnotationEntries()) {
        if (KtPsiSupport.useSiteTarget(entry) != AnnotationUseSiteTarget.CONSTRUCTOR_PARAMETER) {
          continue;
        }
        resolveAnnotationEntry(entry)
            .ifPresent(annotation -> owner.addMethodAnnotation(CONSTRUCTOR_NAME, annotation));
      }
    }

    private void recordPropertyAccessorAnnotations(KtPropertyAccessor accessor) {
      KtProperty property = accessor.getProperty();
      String name = property.getName();
      PerClassData owner = ownerData(property);
      if (name == null || owner == null) {
        return;
      }
      String methodName =
          accessor.isGetter() ? KtPsiSupport.jvmGetterName(name) : KtPsiSupport.jvmSetterName(name);
      annotationNames(accessor)
          .forEach(annotation -> owner.addMethodAnnotation(methodName, annotation));
    }

    /**
     * The data of the class that declares {@code member}, or null when that class isn't recorded
     * (private, local or anonymous), so such members are skipped as their class is.
     */
    private PerClassData ownerData(KtDeclaration member) {
      PsiElement parent = member.getParent();
      if (member instanceof KtParameter) {
        parent = parent.getParent();
      }
      String owner = null;
      if (parent instanceof KtFile) {
        owner = javaClassNameForKtFile((KtFile) parent).toString();
      } else if (parent instanceof KtPrimaryConstructor) {
        parent = ((KtPrimaryConstructor) parent).getContainingClassOrObject();
      } else if (parent instanceof KtClassBody) {
        parent = parent.getParent();
      }
      if (parent instanceof KtClassOrObject && ((KtClassOrObject) parent).getFqName() != null) {
        owner = ((KtClassOrObject) parent).getFqName().toString();
      }
      return owner == null ? null : packageData.perClassData.get(owner);
    }

    private Stream<String> annotationNames(KtAnnotated annotated) {
      return annotated.getAnnotationEntries().stream()
          .flatMap(entry -> resolveAnnotationEntry(entry).stream());
    }

    private Optional<String> resolveAnnotationEntry(KtAnnotationEntry entry) {
      KtTypeReference typeRef = entry.getTypeReference();
      if (typeRef == null) {
        return Optional.empty();
      }
      KtTypeElement rootType = getRootType(typeRef);
      if (!(rootType instanceof KtUserType)) {
        return Optional.empty();
      }
      return resolveAnnotationName((KtUserType) rootType);
    }

    private Optional<String> resolveAnnotationName(KtUserType type) {
      String name = reconstructQualifiedName(type);
      String firstSegment = leadingSegment(name);
      if (isInnerLexicallyDeclaredType(firstSegment)) {
        return Optional.empty();
      }
      FqName filePackage = type.getContainingKtFile().getPackageFqName();
      String currentPackage = filePackage.isRoot() ? null : filePackage.asString();
      Optional<String> localOrFqn =
          resolveUnimportedAnnotationName(name, firstSegment, currentPackage);
      if (localOrFqn.isPresent()) {
        return localOrFqn;
      }
      return TypeNameResolver.resolveAnnotation(
          name,
          fqImportByNameOrAlias,
          currentPackage,
          KOTLIN_WELL_KNOWN_TYPES,
          ClasspathParser.JAVA_LANG_TYPES);
    }

    private Optional<String> resolveUnimportedAnnotationName(
        String name, String firstSegment, @Nullable String currentPackage) {
      if (fqImportByNameOrAlias.containsKey(firstSegment)) {
        return Optional.empty();
      }
      if (isPackageQualifiedName(name, firstSegment)) {
        return Optional.of(name);
      }
      if (fileLevelTypeNames.contains(firstSegment)) {
        return Optional.of(currentPackage == null ? name : currentPackage + "." + name);
      }
      if (currentPackage != null
          && batchSummary.isDeclaredInPackage(currentPackage, firstSegment)) {
        return Optional.of(currentPackage + "." + name);
      }
      return Optional.empty();
    }

    private static String leadingSegment(String name) {
      int firstDot = name.indexOf('.');
      return firstDot == -1 ? name : name.substring(0, firstDot);
    }

    private static boolean isPackageQualifiedName(String name, String firstSegment) {
      return name.indexOf('.') != -1 && !isLikelyClassNameInImportPath(firstSegment, true);
    }

    private boolean isJvmStatic(KtAnnotated annotatedThing) {
      return annotatedThing.getAnnotationEntries().stream()
          .anyMatch(
              entry ->
                  entry.getShortName() != null
                      && "JvmStatic".equals(entry.getShortName().asString()));
    }

    private void addExportedSuperTypes(KtClassOrObject declaration) {
      declaration
          .getSuperTypeListEntries()
          .forEach(
              entry -> {
                KtTypeReference typeReference = entry.getTypeReference();
                if (typeReference != null) {
                  addExportedTypeIfNeeded(typeReference);
                }
              });
    }

    private void addExportedParameterTypes(List<KtParameter> parameters) {
      for (KtParameter parameter : parameters) {
        KtTypeReference typeReference = parameter.getTypeReference();
        if (typeReference != null) {
          addExportedTypeIfNeeded(typeReference);
        }
      }
    }

    private void addExportedTypeIfNeeded(KtTypeReference theType) {
      theType.accept(
          new KtTreeVisitorVoid() {
            @Override
            public void visitTypeReference(KtTypeReference reference) {
              KtTypeElement typeElement = getRootType(reference);
              Optional<String> maybeQualifiedType = tryGetFullyQualifiedName(typeElement);
              // TODO: Check for java and Kotlin standard library types.
              maybeQualifiedType.ifPresent(packageData.exportedTypes::add);
              super.visitTypeReference(reference);
            }
          });
    }

    private KtTypeElement getRootType(KtTypeReference typeReference) {
      KtTypeElement typeElement = typeReference.getTypeElement();
      if (typeElement instanceof KtNullableType) {
        KtNullableType nullableType = (KtNullableType) typeElement;
        return nullableType.getInnerType();
      }
      return typeElement;
    }

    private Optional<String> tryGetFullyQualifiedName(KtTypeElement typeElement) {
      if (typeElement instanceof KtUserType) {
        KtUserType userType = (KtUserType) typeElement;
        FqName filePackage = typeElement.getContainingKtFile().getPackageFqName();
        String currentPackage = filePackage.isRoot() ? null : filePackage.asString();
        // FQN-shaped and alias-qualified types share the resolver so a leading alias wins.
        if (userType.getQualifier() != null) {
          return resolveTypeName(
              reconstructQualifiedName(userType), currentPackage, DefaultImportMode.EXPORTED);
        }
        String identifier = userType.getReferencedName();
        boolean isClassLike = identifier != null && isLikelyClassName(identifier);
        return resolveTypeName(
            identifier,
            isClassLike ? currentPackage : null,
            isClassLike ? DefaultImportMode.EXPORTED : DefaultImportMode.NONE);
      }
      return Optional.empty();
    }

    private static boolean isQualifiedSelector(KtCallExpression call) {
      return call.getParent() instanceof KtQualifiedExpression
          && ((KtQualifiedExpression) call.getParent()).getSelectorExpression() == call;
    }

    private void recordSamePackageClassIfBare(
        KtExpression nameExpression, KtElement contextElement, boolean includeFunctions) {
      if (!(nameExpression instanceof KtSimpleNameExpression)) {
        return;
      }
      String name = ((KtSimpleNameExpression) nameExpression).getReferencedName();
      // Receivers and callees are often values or functions (someObject.method(), listOf()),
      // so the class-name heuristic is the gate that decides whether to consult the resolver.
      if (!isLikelyClassName(name)) {
        return;
      }
      if (KtPsiSupport.isValueBoundInScope(nameExpression, name, includeFunctions)) {
        return;
      }
      FqName filePackage = contextElement.getContainingKtFile().getPackageFqName();
      String currentPackage = filePackage.isRoot() ? null : filePackage.asString();
      resolveTypeName(name, currentPackage, DefaultImportMode.USED)
          .ifPresent(packageData.usedTypes::add);
    }

    private Optional<String> resolveTypeName(
        @Nullable String name, @Nullable String currentPackage, DefaultImportMode mode) {
      if (name == null || name.isEmpty()) {
        return Optional.empty();
      }
      String firstSegment = leadingSegment(name);
      // Precedence in Kotlin: inner lexical scopes (nested classes, local classes, type params)
      // > explicit imports > file-level declarations > same-package declarations > default imports.
      if (isInnerLexicallyDeclaredType(firstSegment)) {
        return Optional.empty();
      }
      if (fqImportByNameOrAlias.containsKey(firstSegment)) {
        return Optional.of(fqImportByNameOrAlias.get(firstSegment));
      }
      if (isPackageQualifiedName(name, firstSegment)) {
        return Optional.of(name);
      }
      if (fileLevelTypeNames.contains(firstSegment)
          || currentPackage == null
          || currentPackage.isEmpty()) {
        return Optional.empty();
      }
      return resolveSamePackageTypeName(name, currentPackage, mode);
    }

    private Optional<String> resolveSamePackageTypeName(
        String name, String currentPackage, DefaultImportMode mode) {
      String firstSegment = leadingSegment(name);
      if (batchSummary.isDeclaredInPackage(currentPackage, firstSegment)) {
        return Optional.of(currentPackage + "." + name);
      }
      if (isDefaultImportedSimpleName(firstSegment)) {
        recordDefaultImportCandidate(currentPackage + "." + firstSegment, mode);
        return Optional.empty();
      }
      return Optional.of(currentPackage + "." + name);
    }

    private static boolean isDefaultImportedSimpleName(String simpleName) {
      return KOTLIN_WELL_KNOWN_TYPES.contains(simpleName)
          || ClasspathParser.JAVA_LANG_TYPES.contains(simpleName);
    }

    private void recordDefaultImportCandidate(String candidate, DefaultImportMode mode) {
      if (mode == DefaultImportMode.NONE) {
        return;
      }
      packageData.defaultImportSamePackageTypes.add(candidate);
      if (mode == DefaultImportMode.EXPORTED) {
        packageData.defaultImportSamePackageExportedTypes.add(candidate);
      }
    }

    // Nested.Inner is in scope when Nested is, so only the leading segment matters.
    private boolean isInnerLexicallyDeclaredType(String name) {
      String outermost = name.split("\\.", 2)[0];
      return lexicalTypeNames.stream().anyMatch(scope -> scope.contains(outermost));
    }

    private void pushLexicalTypeNames(List<KtDeclaration> declarations) {
      lexicalTypeNames.push(
          declarations.stream()
              .filter(
                  declaration ->
                      declaration instanceof KtClass || declaration instanceof KtObjectDeclaration)
              .map(KtNamedDeclaration.class::cast)
              .map(KtNamedDeclaration::getName)
              .filter(name -> name != null)
              .collect(Collectors.toUnmodifiableSet()));
    }

    private void popLexicalTypeNames() {
      lexicalTypeNames.pop();
    }

    private String reconstructQualifiedName(KtUserType userType) {
      java.util.Deque<String> parts = new java.util.ArrayDeque<>();
      KtUserType current = userType;
      while (current != null) {
        String name = current.getReferencedName();
        if (name != null) {
          parts.addFirst(name);
        }
        current = current.getQualifier();
      }
      return String.join(".", parts);
    }

    private String resolveImportedExpressionReceiver(KtExpression receiverExpression) {
      if (receiverExpression == null) {
        return null;
      }
      String receiver = receiverExpression.getText();
      int firstDot = receiver.indexOf('.');
      String firstSegment = firstDot == -1 ? receiver : receiver.substring(0, firstDot);
      if (isInnerLexicallyDeclaredType(firstSegment)) {
        return null;
      }
      String importedReceiver = fqImportByNameOrAlias.get(firstSegment);
      if (importedReceiver != null) {
        return firstDot == -1 ? importedReceiver : importedReceiver + receiver.substring(firstDot);
      }
      if (isFileLevelTypeReceiver(firstSegment, firstDot)) {
        return null;
      }
      return receiver;
    }

    private boolean isFileLevelTypeReceiver(String firstSegment, int firstDot) {
      if (!fileLevelTypeNames.contains(firstSegment)) {
        return false;
      }
      return firstDot == -1 || isLikelyClassNameInImportPath(firstSegment, true);
    }

    private boolean isPackageQualifiedFunctionReceiver(
        KtExpression receiverExpression, @Nullable String resolvedReceiver) {
      if (resolvedReceiver == null || resolvedReceiver.isEmpty()) {
        return false;
      }
      String[] segments = resolvedReceiver.split("\\.");
      if (!areAllPackageSegments(segments)) {
        return false;
      }
      String firstSegment = leadingSegment(receiverExpression.getText());
      if (isShadowedValueRoot(receiverExpression, firstSegment)) {
        return false;
      }
      if (segments.length == 1) {
        return batchSummary.hasKnownPackage(resolvedReceiver);
      }
      return STANDARD_PACKAGE_ROOTS.contains(firstSegment)
          || batchSummary.hasKnownPackageRoot(firstSegment)
          || batchSummary.hasKnownPackage(resolvedReceiver);
    }

    private static boolean areAllPackageSegments(String[] segments) {
      for (String segment : segments) {
        if (!KtBatchSummary.isPackageSegment(segment)) {
          return false;
        }
      }
      return true;
    }

    private boolean isLowerCaseIdentifier(String name) {
      return name != null
          && !name.isEmpty()
          && Character.isLowerCase(name.codePointAt(0))
          && name.chars().allMatch(c -> Character.isLetterOrDigit(c) || c == '_');
    }

    private boolean isPackageQualifiedTypeReceiver(
        KtExpression receiverExpression, @Nullable String resolvedReceiver) {
      if (resolvedReceiver == null || resolvedReceiver.isEmpty()) {
        return false;
      }
      String rawFirstSegment = leadingSegment(receiverExpression.getText());
      if (isQualifiedName(resolvedReceiver)) {
        return fqImportByNameOrAlias.containsKey(rawFirstSegment)
            || !isShadowedValueRoot(receiverExpression, rawFirstSegment);
      }
      if (!(receiverExpression instanceof KtSimpleNameExpression)
          || !isLowerCaseIdentifier(resolvedReceiver)) {
        return false;
      }

      String receiverName = ((KtSimpleNameExpression) receiverExpression).getReferencedName();
      return resolvedReceiver.equals(receiverName)
          && !isShadowedValueRoot(receiverExpression, receiverName);
    }

    private boolean isShadowedValueRoot(KtExpression receiverExpression, String firstSegment) {
      if (SHADOWED_RECEIVER_KEYWORDS.contains(firstSegment)
          || fqImportByNameOrAlias.containsKey(firstSegment)) {
        return true;
      }
      return KtPsiSupport.isValueBoundInScope(receiverExpression, firstSegment, false);
    }

    private FqName javaClassNameForKtFile(KtFile file) {
      FqName filePackage = file.getPackageFqName();
      String outerClassName = KtPsiSupport.extractFileJvmName(file);
      if (outerClassName == null) {
        outerClassName = NameUtils.getScriptNameForFile(file.getName()) + "Kt";
      }
      return filePackage.child(Name.identifier(outerClassName));
    }

    /** Get the string representation of a type reference. */
    private String getTypeString(KtTypeReference typeRef) {
      if (typeRef == null) {
        return "unknown";
      }

      // Get the text representation and try to resolve it
      String typeText = typeRef.getText();

      // Try to resolve to fully qualified name if it's in imports
      if (fqImportByNameOrAlias.containsKey(typeText)) {
        return fqImportByNameOrAlias.get(typeText);
      }

      // For built-in types like String, Int, etc., add java.lang prefix if needed
      if (typeText.equals("String")) {
        return "java.lang.String";
      } else if (typeText.equals("Int")) {
        return "java.lang.Integer";
      } else if (typeText.equals("Double")) {
        return "java.lang.Double";
      } else if (typeText.equals("Boolean")) {
        return "java.lang.Boolean";
      }

      // Return as-is for now (could be a local class or unresolved type)
      return typeText;
    }

    private boolean isObjectLiteralMember(KtDeclaration declaration) {
      if (!(declaration.getParent().getParent() instanceof KtObjectDeclaration)) {
        return false;
      }
      KtObjectDeclaration object = (KtObjectDeclaration) declaration.getParent().getParent();
      return object.isObjectLiteral();
    }

    private FqName getFunctionFqName(KtNamedFunction function) {
      String functionName = function.getName();

      // Check if it's a top-level function
      if (function.isTopLevel()) {
        // Top-level functions belong to the file's generated class
        FqName fileFqName = javaClassNameForKtFile(function.getContainingKtFile());
        return fileFqName.child(Name.identifier(functionName));
      }

      // Check if it's inside a class
      if (function.getParent().getParent() instanceof KtClass) {
        KtClass clazz = (KtClass) function.getParent().getParent();
        FqName classFqName = clazz.getFqName();
        return classFqName.child(Name.identifier(functionName));
      }

      // Check if it's inside an object
      if (function.getParent().getParent() instanceof KtObjectDeclaration) {
        KtObjectDeclaration object = (KtObjectDeclaration) function.getParent().getParent();
        FqName objectFqName = object.getFqName();
        return objectFqName.child(Name.identifier(functionName));
      }

      // Fallback: use the file package and function name
      FqName packageFqName = function.getContainingKtFile().getPackageFqName();
      return packageFqName.child(Name.identifier(functionName));
    }

    /** Get the fully qualified name for a property. */
    private FqName getPropertyFqName(KtProperty property) {
      String propertyName = property.getName();

      // Check if it's a top-level property
      if (property.isTopLevel()) {
        // Top-level properties belong to the file's generated class
        FqName fileFqName = javaClassNameForKtFile(property.getContainingKtFile());
        return fileFqName.child(Name.identifier(propertyName));
      }

      // Check if it's inside a class
      if (property.getParent().getParent() instanceof KtClass) {
        KtClass clazz = (KtClass) property.getParent().getParent();
        FqName classFqName = clazz.getFqName();
        return classFqName.child(Name.identifier(propertyName));
      }

      // Check if it's inside an object
      if (property.getParent().getParent() instanceof KtObjectDeclaration) {
        KtObjectDeclaration object = (KtObjectDeclaration) property.getParent().getParent();
        FqName objectFqName = object.getFqName();
        return objectFqName.child(Name.identifier(propertyName));
      }

      // Fallback: use the file package and property name
      FqName packageFqName = property.getContainingKtFile().getPackageFqName();
      return packageFqName.child(Name.identifier(propertyName));
    }

    /** Determine the delegate type from a delegate expression. */
    private String getDelegateType(KtExpression delegateExpression) {
      String expressionText = delegateExpression.getText();

      // Handle common delegate patterns
      if (expressionText.startsWith("lazy")) {
        return "kotlin.Lazy";
      } else if (expressionText.contains("observable")) {
        return "kotlin.properties.ObservableProperty";
      } else if (expressionText.contains("vetoable")) {
        return "kotlin.properties.VetoableProperty";
      } else if (expressionText.contains("notNull")) {
        return "kotlin.properties.NotNullVar";
      } else if (expressionText.contains("Delegates.")) {
        // Extract delegate type from Delegates.xxx() calls
        if (expressionText.contains("Delegates.observable")) {
          return "kotlin.properties.ObservableProperty";
        } else if (expressionText.contains("Delegates.vetoable")) {
          return "kotlin.properties.VetoableProperty";
        } else if (expressionText.contains("Delegates.notNull")) {
          return "kotlin.properties.NotNullVar";
        }
      }

      // Try to resolve the delegate expression type using simple heuristics
      if (delegateExpression instanceof KtCallExpression) {
        KtCallExpression callExpr = (KtCallExpression) delegateExpression;
        KtExpression calleeExpr = callExpr.getCalleeExpression();
        if (calleeExpr instanceof KtSimpleNameExpression) {
          KtSimpleNameExpression simpleExpr = (KtSimpleNameExpression) calleeExpr;
          String calleeName = simpleExpr.getReferencedName();

          // Try to resolve from imports
          if (fqImportByNameOrAlias.containsKey(calleeName)) {
            return fqImportByNameOrAlias.get(calleeName);
          }

          // Return the simple name as a fallback
          return calleeName;
        }
      }

      // Fallback: return the expression text as-is
      return expressionText;
    }

    private void pushState(KtElement element) {
      if (element instanceof KtTypeParameterListOwner) {
        KtTypeParameterListOwner owner = (KtTypeParameterListOwner) element;
        lexicalTypeNames.push(
            owner.getTypeParameters().stream()
                .map(KtNamedDeclaration::getName)
                .filter(name -> name != null)
                .collect(Collectors.toUnmodifiableSet()));
      }
      if (element instanceof KtModifierListOwner) {
        KtModifierListOwner modifiedThing = (KtModifierListOwner) element;
        pushVisibility(modifiedThing);
      }
    }

    private void popState(KtElement element) {
      if (element instanceof KtModifierListOwner) {
        popVisibility();
      }
      if (element instanceof KtTypeParameterListOwner) {
        popLexicalTypeNames();
      }
    }

    private void pushVisibility(KtModifierListOwner modifiedThing) {
      if (modifiedThing.hasModifier(KtTokens.PROTECTED_KEYWORD)) {
        visibilityStack.push(Visibility.PROTECTED);
      } else if (modifiedThing.hasModifier(KtTokens.INTERNAL_KEYWORD)) {
        visibilityStack.push(Visibility.INTERNAL);
        packageData.hasInternalDeclarations = true;
      } else if (modifiedThing.hasModifier(KtTokens.PRIVATE_KEYWORD)) {
        visibilityStack.push(Visibility.PRIVATE);
      } else {
        visibilityStack.push(Visibility.PUBLIC);
      }
    }

    private void recordInternalDeclaration(KtModifierListOwner owner) {
      if (owner.hasModifier(KtTokens.INTERNAL_KEYWORD)) {
        packageData.hasInternalDeclarations = true;
      }
    }

    private void popVisibility() {
      visibilityStack.pop();
    }
  }

  private enum DefaultImportMode {
    NONE,
    USED,
    EXPORTED,
  }

  private enum Visibility {
    PUBLIC,
    PROTECTED,
    INTERNAL,
    PRIVATE,
  }
}
