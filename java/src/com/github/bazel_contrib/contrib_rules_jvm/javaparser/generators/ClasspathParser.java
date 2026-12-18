package com.github.bazel_contrib.contrib_rules_jvm.javaparser.generators;

import static com.github.bazel_contrib.contrib_rules_jvm.javaparser.generators.ClassNames.isLikelyClassName;
import static com.github.bazel_contrib.contrib_rules_jvm.javaparser.generators.ClassNames.isLikelyClassNameInImportPath;
import static javax.lang.model.element.Modifier.PRIVATE;
import static javax.lang.model.element.Modifier.PUBLIC;
import static javax.lang.model.element.Modifier.STATIC;

import com.google.common.annotations.VisibleForTesting;
import com.google.common.base.Joiner;
import com.google.common.collect.Lists;
import com.sun.source.tree.AnnotatedTypeTree;
import com.sun.source.tree.AnnotationTree;
import com.sun.source.tree.ArrayTypeTree;
import com.sun.source.tree.BlockTree;
import com.sun.source.tree.CaseTree;
import com.sun.source.tree.CatchTree;
import com.sun.source.tree.ClassTree;
import com.sun.source.tree.CompilationUnitTree;
import com.sun.source.tree.EnhancedForLoopTree;
import com.sun.source.tree.ExpressionTree;
import com.sun.source.tree.ForLoopTree;
import com.sun.source.tree.ImportTree;
import com.sun.source.tree.LambdaExpressionTree;
import com.sun.source.tree.MemberSelectTree;
import com.sun.source.tree.MethodInvocationTree;
import com.sun.source.tree.MethodTree;
import com.sun.source.tree.NewClassTree;
import com.sun.source.tree.PackageTree;
import com.sun.source.tree.ParameterizedTypeTree;
import com.sun.source.tree.PrimitiveTypeTree;
import com.sun.source.tree.SwitchTree;
import com.sun.source.tree.Tree;
import com.sun.source.tree.TryTree;
import com.sun.source.tree.VariableTree;
import com.sun.source.util.JavacTask;
import com.sun.source.util.TreeScanner;
import java.io.IOException;
import java.nio.file.Path;
import java.nio.file.Paths;
import java.util.ArrayDeque;
import java.util.ArrayList;
import java.util.Deque;
import java.util.HashMap;
import java.util.HashSet;
import java.util.Iterator;
import java.util.List;
import java.util.Map;
import java.util.Optional;
import java.util.Set;
import java.util.TreeSet;
import java.util.stream.Collectors;
import javax.annotation.Nullable;
import javax.lang.model.type.TypeKind;
import javax.tools.Diagnostic;
import javax.tools.DiagnosticCollector;
import javax.tools.JavaCompiler;
import javax.tools.JavaFileObject;
import javax.tools.StandardJavaFileManager;
import javax.tools.ToolProvider;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

public class ClasspathParser {
  private static final Logger logger = LoggerFactory.getLogger(ClasspathParser.class);

  static final Set<String> JAVA_LANG_TYPES =
      Set.of(
          // Primitive wrappers
          "Boolean",
          "Byte",
          "Character",
          "Double",
          "Float",
          "Integer",
          "Long",
          "Short",
          "Void",
          // Core types
          "CharSequence",
          "Class",
          "ClassLoader",
          "Comparable",
          "Enum",
          "Iterable",
          "Math",
          "Number",
          "Object",
          "Package",
          "Process",
          "ProcessBuilder",
          "Record",
          "Runtime",
          "SecurityManager",
          "StackTraceElement",
          "StrictMath",
          "String",
          "StringBuffer",
          "StringBuilder",
          "System",
          "Thread",
          "ThreadGroup",
          "ThreadLocal",
          // Interfaces
          "Appendable",
          "AutoCloseable",
          "Cloneable",
          "Readable",
          "Runnable",
          // Throwable hierarchy (commonly referenced without import)
          "Throwable",
          "Error",
          "Exception",
          "RuntimeException",
          "ArithmeticException",
          "ArrayIndexOutOfBoundsException",
          "ArrayStoreException",
          "ClassCastException",
          "ClassNotFoundException",
          "CloneNotSupportedException",
          "EnumConstantNotPresentException",
          "IllegalAccessException",
          "IllegalArgumentException",
          "IllegalMonitorStateException",
          "IllegalStateException",
          "IllegalThreadStateException",
          "IndexOutOfBoundsException",
          "InstantiationException",
          "InterruptedException",
          "NegativeArraySizeException",
          "NoSuchFieldException",
          "NoSuchMethodException",
          "NullPointerException",
          "NumberFormatException",
          "ReflectiveOperationException",
          "SecurityException",
          "StringIndexOutOfBoundsException",
          "TypeNotPresentException",
          "UnsupportedOperationException",
          "AbstractMethodError",
          "AssertionError",
          "BootstrapMethodError",
          "ClassCircularityError",
          "ClassFormatError",
          "ExceptionInInitializerError",
          "IncompatibleClassChangeError",
          "InternalError",
          "LinkageError",
          "NoClassDefFoundError",
          "NoSuchFieldError",
          "NoSuchMethodError",
          "OutOfMemoryError",
          "StackOverflowError",
          "UnknownError",
          "UnsatisfiedLinkError",
          "UnsupportedClassVersionError",
          "VerifyError",
          "VirtualMachineError",
          // Annotations
          "Deprecated",
          "FunctionalInterface",
          "Override",
          "SafeVarargs",
          "SuppressWarnings");

  // get the system java compiler instance
  private static final JavaCompiler compiler = ToolProvider.getSystemJavaCompiler();
  // The classpath is explicitly unset as the default behaviour is to inherit java.class.path.
  // We don't need any of that for parsing Java files.
  private static final List<String> OPTIONS = List.of("-proc:none", "-classpath", "");

  public ClasspathParser() {
    // Doesn't need to do anything currently
  }

  public ParsedPackageData parseClasses(Path directory, List<String> files) throws IOException {
    return parseClasses(compiler, directory, files);
  }

  public Batch openBatch() {
    return openBatch(compiler);
  }

  @VisibleForTesting
  Batch openBatch(JavaCompiler compiler) {
    return new Batch(compiler);
  }

  @VisibleForTesting
  ParsedPackageData parseClasses(JavaCompiler compiler, Path directory, List<String> files)
      throws IOException {
    try (Batch batch = openBatch(compiler)) {
      return batch.parseClasses(directory, files);
    }
  }

  public ParsedPackageData parseClasses(List<? extends JavaFileObject> files) throws IOException {
    return parseFileGatherDependencies(compiler, null, files);
  }

  public final class Batch implements AutoCloseable {
    private final JavaCompiler batchCompiler;
    private final StandardJavaFileManager fileManager;

    private Batch(JavaCompiler compiler) {
      this.batchCompiler = compiler;
      this.fileManager = compiler.getStandardFileManager(null, null, null);
    }

    public ParsedPackageData parseClasses(Path directory, List<String> files) throws IOException {
      List<? extends JavaFileObject> objectFiles =
          files.stream()
              .map(directory::resolve)
              .map(fileName -> fileManager.getJavaFileObjects(fileName.toString()))
              .map(Lists::newArrayList)
              .flatMap(List::stream)
              .collect(Collectors.toList());
      // This happens when Gazelle is run in module mode, it wants to process the module level
      // directory, which would not have any files. This is not an error, and should just be
      // skipped. The IOException is caught the next level up, logged, and ignored.
      if (objectFiles.isEmpty()) {
        logger.debug("JavaTools: No files given to parse, skipping directory: {}", directory);
        throw new IOException("No files to process");
      }
      return parseFileGatherDependencies(batchCompiler, fileManager, objectFiles);
    }

    @Override
    public void close() throws IOException {
      fileManager.close();
    }
  }

  private ParsedPackageData parseFileGatherDependencies(
      JavaCompiler compiler,
      @Nullable StandardJavaFileManager fileManager,
      Iterable<? extends JavaFileObject> compUnits)
      throws IOException {
    ParsedPackageData data = new ParsedPackageData();
    DiagnosticCollector<JavaFileObject> diagnostics = new DiagnosticCollector<>();
    JavacTask task =
        (JavacTask) compiler.getTask(null, fileManager, diagnostics, OPTIONS, null, compUnits);
    try {
      ClassScanner scanner = new ClassScanner(data);
      for (CompilationUnitTree compileUnitTree : task.parse()) {
        compileUnitTree.accept(scanner, null);
      }
    } catch (IOException ioException) {
      logger.error("JavaTools unable to read file(s)", ioException);
      throw ioException;
    } catch (Exception exception) {
      throw new IOException("JavaTools failed to parse " + compUnits, exception);
    }
    for (Diagnostic<? extends JavaFileObject> diagnostic : diagnostics.getDiagnostics()) {
      if (diagnostic.getKind() == Diagnostic.Kind.ERROR) {
        throw new IOException(diagnostic.toString());
      }
    }
    return data;
  }

  class ClassScanner extends TreeScanner<Void, Void> {
    private final ParsedPackageData data;
    private CompilationUnitTree compileUnit;
    private String fileName;
    @Nullable private String currentPackage;

    ClassScanner(ParsedPackageData data) {
      this.data = data;
    }

    // Stack of possibly-nested contexts we may currently be in.
    // First element is the outer-most context (e.g. top-level class), last element is the
    // inner-most context (e.g. inner class).
    // Currently tracks classes, so that we can know what outer and inner classes we may be in.
    private final Deque<Tree> stack = new ArrayDeque<>();

    @Nullable private Map<String, String> currentFileImports;
    private Set<String> locallyDefinedClassNames;
    private Set<String> typeParameterNames;
    private Deque<Set<String>> valueNameScopes;

    void popOrThrow(Tree expected) {
      Tree popped = stack.removeLast();
      if (!expected.equals(popped)) {
        throw new IllegalStateException(
            String.format("Expected to pop %s but got %s", expected, popped));
      }
    }

    @Override
    public Void visitCompilationUnit(CompilationUnitTree t, Void v) {
      compileUnit = t;
      fileName = Paths.get(compileUnit.getSourceFile().toUri()).getFileName().toString();
      currentFileImports = new HashMap<>();
      locallyDefinedClassNames = new TreeSet<>();
      typeParameterNames = new TreeSet<>();
      valueNameScopes = new ArrayDeque<>();

      // Pre-scan to collect all class names defined in this compilation unit.
      // This prevents inner/nested class references from being treated as
      // same-package cross-target dependencies.
      collectLocalClassNames(t);
      registerLocalTopLevelClassImports(t);

      return super.visitCompilationUnit(t, v);
    }

    private void collectLocalClassNames(CompilationUnitTree compilationUnit) {
      new TreeScanner<Void, Void>() {
        @Override
        public Void visitClass(ClassTree t, Void v) {
          String simpleName = t.getSimpleName().toString();
          if (!simpleName.isEmpty()) {
            locallyDefinedClassNames.add(simpleName);
          }
          return super.visitClass(t, v);
        }
      }.scan(compilationUnit, null);
    }

    private void registerLocalTopLevelClassImports(CompilationUnitTree compilationUnit) {
      String packageName =
          compilationUnit.getPackageName() == null
              ? null
              : compilationUnit.getPackageName().toString();
      for (Tree declaration : compilationUnit.getTypeDecls()) {
        if (!(declaration instanceof ClassTree)) {
          continue;
        }
        String simpleName = ((ClassTree) declaration).getSimpleName().toString();
        if (simpleName.isEmpty()) {
          continue;
        }
        String qualifiedName =
            packageName == null || packageName.isEmpty()
                ? simpleName
                : packageName + "." + simpleName;
        currentFileImports.put(simpleName, qualifiedName);
      }
    }

    @Override
    public Void visitPackage(PackageTree p, Void v) {
      logger.debug("JavaTools: Got package {} for class: {}", p.getPackageName(), fileName);
      data.packages.add(p.getPackageName().toString());
      currentPackage = p.getPackageName().toString();
      return super.visitPackage(p, v);
    }

    /*
    This code needs to return "package.class" to match what the java/gazelle/private/java/imports.go
    expects. The imports code splits the string into package and class.
    There are two corner cases here:
    Wildcard imports: here we strip the ".*" off the end, matching what the import.go does. Essentially a package
    without a class.
    Static import: The assumption here is they are of the form "import package.class.name" so we strip the ".name" from
    the import to return just the "package.class" as expected.
     */
    @Override
    public Void visitImport(ImportTree i, Void v) {
      logger.debug(
          "JavaTools: found import static {}: {}", i.isStatic(), i.getQualifiedIdentifier());
      String name = i.getQualifiedIdentifier().toString();
      if (name.endsWith(".*")) {
        data.wildcardImports.add(name);
      }
      if (i.isStatic()) {
        String staticPackage = name.substring(0, name.lastIndexOf('.'));
        data.usedTypes.add(staticPackage);
        // Static imports of nested classes (e.g., `import static Outer.Inner`) make the
        // inner class available as a bare type. Register it in currentFileImports so
        // that later type references resolve to the import rather than falling through
        // to the same-package catch-all in checkFullyQualifiedType.
        String lastComponent = name.substring(name.lastIndexOf('.') + 1);
        currentFileImports.put(lastComponent, name);
        if (isLikelyClassName(lastComponent)) {
          data.usedTypes.add(name);
        }
      } else if (name.endsWith(".*")) {
        String wildcardPackage = name.substring(0, name.lastIndexOf('.'));
        String lastComponent = wildcardPackage.substring(wildcardPackage.lastIndexOf('.') + 1);
        if (isLikelyClassNameInImportPath(lastComponent, true)) {
          // A non-static on-demand import may target nested types of a class,
          // for example `import com.google.protobuf.JsonFormat.*`.
          data.usedTypes.add(wildcardPackage);
        } else {
          data.usedPackagesWithoutSpecificTypes.add(wildcardPackage);
        }
      } else {
        String[] parts = i.getQualifiedIdentifier().toString().split("\\.");
        currentFileImports.put(parts[parts.length - 1], i.getQualifiedIdentifier().toString());
        data.usedTypes.add(name);
      }
      return null;
    }

    @Override
    public Void visitClass(ClassTree t, Void v) {
      if (stack.isEmpty() && !t.getSimpleName().toString().isEmpty()) {
        data.declaredTypes.add(qualifiedTopLevelName(t.getSimpleName().toString()));
      }
      stack.addLast(t);
      for (com.sun.source.tree.TypeParameterTree typeParam : t.getTypeParameters()) {
        typeParameterNames.add(typeParam.getName().toString());
        for (Tree bound : typeParam.getBounds()) {
          checkFullyQualifiedType(bound);
        }
      }
      checkFullyQualifiedType(t.getExtendsClause());
      for (Tree implement : t.getImplementsClause()) {
        checkFullyQualifiedType(implement);
      }
      handleAnnotations(t.getModifiers().getAnnotations());
      for (AnnotationTree annotation : t.getModifiers().getAnnotations()) {
        annotationName(annotation).ifPresent(name -> perClassData().addAnnotation(name));
      }
      Set<String> classFields = collectClassFieldNames(t);
      valueNameScopes.addLast(classFields);
      Void ret = super.visitClass(t, v);
      valueNameScopes.removeLast();
      popOrThrow(t);
      return ret;
    }

    private Set<String> collectClassFieldNames(ClassTree t) {
      Set<String> classFields = new HashSet<>();
      for (Tree member : t.getMembers()) {
        if (member instanceof VariableTree) {
          addValueName(classFields, ((VariableTree) member).getName().toString());
        }
      }
      return classFields;
    }

    @Override
    public Void visitMethod(com.sun.source.tree.MethodTree m, Void v) {
      stack.addLast(m);
      for (com.sun.source.tree.TypeParameterTree typeParam : m.getTypeParameters()) {
        typeParameterNames.add(typeParam.getName().toString());
        for (Tree bound : typeParam.getBounds()) {
          checkFullyQualifiedType(bound);
        }
      }
      boolean isVoidReturn = false;

      // Check the return type on the method.
      // void -> May be a main method
      // Identifier or Member Select -> May be a fully qualified name and needs to be included in
      // the types list
      if (m.getReturnType() != null
          && m.getReturnType().getKind() == Tree.Kind.PRIMITIVE_TYPE
          && ((PrimitiveTypeTree) m.getReturnType()).getPrimitiveTypeKind() == TypeKind.VOID) {
        isVoidReturn = true;
      } else if (m.getReturnType() != null) {
        Set<String> types = checkFullyQualifiedType(m.getReturnType());
        if (!m.getModifiers().getFlags().contains(PRIVATE)) {
          data.exportedTypes.addAll(types);
        }
      }

      for (ExpressionTree thrown : m.getThrows()) {
        checkFullyQualifiedType(thrown);
      }

      handleAnnotations(m.getModifiers().getAnnotations());

      // Check to see if we have a main method
      if (m.getName().toString().equals("main")
          && m.getModifiers().getFlags().containsAll(Set.of(STATIC, PUBLIC))
          && isVoidReturn) {
        String currentClassName = currentNestedClassNameWithoutPackage();
        logger.debug("JavaTools: Found main method for {}", currentClassName);
        data.mainClasses.add(currentClassName);
      }

      // Check the parameters for the method
      for (VariableTree param : m.getParameters()) {
        checkFullyQualifiedType(param.getType());
        handleAnnotations(param.getModifiers().getAnnotations());
      }

      for (AnnotationTree annotation : m.getModifiers().getAnnotations()) {
        annotationName(annotation)
            .ifPresent(name -> perClassData().addMethodAnnotation(m.getName().toString(), name));
      }

      Set<String> methodScope = new HashSet<>();
      for (VariableTree param : m.getParameters()) {
        addValueName(methodScope, param.getName().toString());
      }
      valueNameScopes.addLast(methodScope);
      Void ret = super.visitMethod(m, v);
      valueNameScopes.removeLast();
      popOrThrow(m);
      return ret;
    }

    @Override
    public Void visitBlock(BlockTree node, Void v) {
      valueNameScopes.addLast(new HashSet<>());
      Void ret = super.visitBlock(node, v);
      valueNameScopes.removeLast();
      return ret;
    }

    @Override
    public Void visitForLoop(ForLoopTree node, Void v) {
      valueNameScopes.addLast(new HashSet<>());
      Void ret = super.visitForLoop(node, v);
      valueNameScopes.removeLast();
      return ret;
    }

    @Override
    public Void visitEnhancedForLoop(EnhancedForLoopTree node, Void v) {
      scan(node.getExpression(), v);
      valueNameScopes.addLast(new HashSet<>());
      scan(node.getVariable(), v);
      Void ret = scan(node.getStatement(), v);
      valueNameScopes.removeLast();
      return ret;
    }

    @Override
    public Void visitCatch(CatchTree node, Void v) {
      valueNameScopes.addLast(new HashSet<>());
      Void ret = super.visitCatch(node, v);
      valueNameScopes.removeLast();
      return ret;
    }

    @Override
    public Void visitTry(TryTree node, Void v) {
      valueNameScopes.addLast(new HashSet<>());
      scan(node.getResources(), v);
      scan(node.getBlock(), v);
      valueNameScopes.removeLast();
      scan(node.getCatches(), v);
      return scan(node.getFinallyBlock(), v);
    }

    @Override
    public Void visitLambdaExpression(LambdaExpressionTree node, Void v) {
      Set<String> lambdaScope = new HashSet<>();
      for (VariableTree param : node.getParameters()) {
        addValueName(lambdaScope, param.getName().toString());
      }
      valueNameScopes.addLast(lambdaScope);
      Void ret = super.visitLambdaExpression(node, v);
      valueNameScopes.removeLast();
      return ret;
    }

    @Override
    public Void visitSwitch(SwitchTree node, Void v) {
      scan(node.getExpression(), v);
      valueNameScopes.addLast(new HashSet<>());
      Void ret = scan(node.getCases(), v);
      valueNameScopes.removeLast();
      return ret;
    }

    @Override
    public Void visitCase(CaseTree node, Void v) {
      if (node.getStatements() != null) {
        return super.visitCase(node, v);
      }
      valueNameScopes.addLast(new HashSet<>());
      Void ret = super.visitCase(node, v);
      valueNameScopes.removeLast();
      return ret;
    }

    private void handleAnnotations(List<? extends AnnotationTree> annotations) {
      for (AnnotationTree annotation : annotations) {
        checkFullyQualifiedType(annotation.getAnnotationType());
      }
    }

    @Override
    public Void visitMethodInvocation(MethodInvocationTree node, Void v) {
      if (node.getMethodSelect() instanceof MemberSelectTree) {
        ExpressionTree container = ((MemberSelectTree) node.getMethodSelect()).getExpression();
        maybeRecordMemberReceiverType(container);
      }
      return super.visitMethodInvocation(node, v);
    }

    private void maybeRecordMemberReceiverType(ExpressionTree container) {
      if (isNonTypeReceiver(container)) {
        return;
      }
      String receiverTypeName = memberReceiverTypeName(container);
      if (receiverTypeName == null) {
        return;
      }
      // Imported identifiers are known types even when they are acronym-style names
      // (for example UUID), which our heuristic would otherwise reject.
      if (currentFileImports.containsKey(receiverTypeName)
          || looksLikeClassName(receiverTypeName)) {
        checkFullyQualifiedType(container);
      }
    }

    private boolean isNonTypeReceiver(ExpressionTree container) {
      ExpressionTree current = container;
      while (current instanceof MemberSelectTree) {
        String memberName = ((MemberSelectTree) current).getIdentifier().toString();
        if ("this".equals(memberName) || "super".equals(memberName)) {
          return true;
        }
        current = ((MemberSelectTree) current).getExpression();
      }
      if (current.getKind() != Tree.Kind.IDENTIFIER) {
        return true;
      }
      String rootName = current.toString();
      return "this".equals(rootName) || "super".equals(rootName) || isValueNameInScope(rootName);
    }

    private boolean isValueNameInScope(String name) {
      for (Set<String> scope : valueNameScopes) {
        if (scope.contains(name)) {
          return true;
        }
      }
      return false;
    }

    private void addValueName(Set<String> scope, String name) {
      if (!name.isEmpty()) {
        scope.add(name);
      }
    }

    @Nullable
    private String memberReceiverTypeName(ExpressionTree container) {
      if (container instanceof MemberSelectTree) {
        return ((MemberSelectTree) container).getIdentifier().toString();
      }
      if (container.getKind() == Tree.Kind.IDENTIFIER) {
        return container.toString();
      }
      return null;
    }

    private boolean looksLikeClassName(String identifier) {
      return isLikelyClassName(identifier);
    }

    @Override
    public Void visitMemberSelect(MemberSelectTree node, Void v) {
      // These qualifiers are types even when their names start with a package.
      String identifier = node.getIdentifier().toString();
      if (identifier.equals("class") || identifier.equals("this") || identifier.equals("super")) {
        checkFullyQualifiedType(node.getExpression());
      } else {
        maybeRecordMemberReceiverType(node.getExpression());
      }
      return super.visitMemberSelect(node, v);
    }

    @Override
    public Void visitNewClass(NewClassTree node, Void v) {
      checkFullyQualifiedType(node.getIdentifier());
      return super.visitNewClass(node, v);
    }

    @Override
    public Void visitVariable(VariableTree node, Void unused) {
      if (node.getType() != null) {
        checkFullyQualifiedType(node.getType());
      }

      handleAnnotations(node.getModifiers().getAnnotations());

      // Local variables inside methods shouldn't be treated as fields.
      if (isDirectlyInClass()) {
        for (AnnotationTree annotation : node.getModifiers().getAnnotations()) {
          annotationName(annotation)
              .ifPresent(
                  name -> perClassData().addFieldAnnotation(node.getName().toString(), name));
        }
      }

      Set<String> currentScope = valueNameScopes.peekLast();
      if (currentScope != null) {
        addValueName(currentScope, node.getName().toString());
      }

      return super.visitVariable(node, unused);
    }

    private Set<String> checkFullyQualifiedType(@Nullable Tree identifier) {
      if (identifier == null) {
        return Set.of();
      }
      Set<String> types = new TreeSet<>();
      if (identifier.getKind() == Tree.Kind.IDENTIFIER
          || identifier.getKind() == Tree.Kind.MEMBER_SELECT) {
        Optional<String> resolved =
            TypeNameResolver.resolve(
                identifier.toString(),
                currentFileImports,
                currentPackage,
                JAVA_LANG_TYPES,
                locallyDefinedClassNames,
                typeParameterNames);
        if (resolved.isPresent()) {
          data.usedTypes.add(resolved.get());
          types.add(resolved.get());
        }
      } else if (identifier.getKind() == Tree.Kind.PARAMETERIZED_TYPE) {
        Tree baseType = ((ParameterizedTypeTree) identifier).getType();
        types.addAll(checkFullyQualifiedType(baseType));
        ((ParameterizedTypeTree) identifier)
            .getTypeArguments().stream()
                .flatMap(t -> checkFullyQualifiedType(t).stream())
                .forEach(types::add);
      } else if (identifier.getKind() == Tree.Kind.ARRAY_TYPE) {
        Tree baseType = ((ArrayTypeTree) identifier).getType();
        types.addAll(checkFullyQualifiedType(baseType));
      } else if (identifier.getKind() == Tree.Kind.ANNOTATED_TYPE) {
        AnnotatedTypeTree annotatedType = (AnnotatedTypeTree) identifier;
        handleAnnotations(annotatedType.getAnnotations());
        types.addAll(checkFullyQualifiedType(annotatedType.getUnderlyingType()));
      }
      return types;
    }

    private boolean isDirectlyInClass() {
      Iterator<Tree> treeIterator = stack.descendingIterator();
      while (treeIterator.hasNext()) {
        Tree tree = treeIterator.next();
        if (tree instanceof ClassTree) {
          return true;
        }
        if (tree instanceof MethodTree) {
          return false;
        }
      }
      return false;
    }

    @Nullable
    private String currentNestedClassNameWithoutPackage() {
      List<String> parts = new ArrayList<>();
      boolean sawClass = false;
      for (Tree tree : stack) {
        if (tree instanceof ClassTree) {
          sawClass = true;
          parts.add(((ClassTree) tree).getSimpleName().toString());
        }
      }
      if (!sawClass) {
        return null;
      }
      return Joiner.on('.').join(parts);
    }

    private String qualifiedTopLevelName(String simpleName) {
      if (currentPackage == null || currentPackage.isEmpty()) {
        return simpleName;
      }
      return currentPackage + "." + simpleName;
    }

    @Nullable
    private String currentFullyQualifiedClassName() {
      String nestedClassName = currentNestedClassNameWithoutPackage();
      if (nestedClassName == null) {
        return null;
      }
      List<String> parts = new ArrayList<>();
      if (currentPackage != null) {
        parts.add(currentPackage);
      }
      parts.add(nestedClassName);
      return Joiner.on('.').join(parts);
    }

    private Optional<String> annotationName(AnnotationTree annotation) {
      return TypeNameResolver.resolveAnnotation(
          annotation.getAnnotationType().toString(),
          currentFileImports,
          currentPackage,
          JAVA_LANG_TYPES);
    }

    private PerClassData perClassData() {
      return data.perClassData.computeIfAbsent(
          currentFullyQualifiedClassName(), unused -> new PerClassData());
    }
  }
}
