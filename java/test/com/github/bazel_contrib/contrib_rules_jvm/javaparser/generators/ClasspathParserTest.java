package com.github.bazel_contrib.contrib_rules_jvm.javaparser.generators;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertTrue;
import static org.mockito.AdditionalAnswers.delegatesTo;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.when;
import static org.mockito.Mockito.withSettings;

import edu.umd.cs.findbugs.annotations.SuppressFBWarnings;
import java.io.IOException;
import java.net.URI;
import java.net.URISyntaxException;
import java.nio.file.FileSystems;
import java.nio.file.Files;
import java.nio.file.Path;
import java.nio.file.Paths;
import java.util.Arrays;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.SortedSet;
import java.util.TreeMap;
import java.util.TreeSet;
import java.util.stream.Collectors;
import java.util.stream.Stream;
import javax.tools.JavaCompiler;
import javax.tools.JavaFileObject;
import javax.tools.SimpleJavaFileObject;
import javax.tools.StandardJavaFileManager;
import javax.tools.ToolProvider;
import org.junit.jupiter.api.Assertions;
import org.junit.jupiter.api.BeforeAll;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.io.TempDir;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

public class ClasspathParserTest {
  private static final Logger logger = LoggerFactory.getLogger(ClasspathParserTest.class);

  private static Path workspace;
  private static Path directory;

  private ClasspathParser parser;
  private static Map<String, ? extends JavaFileObject> testFiles;

  @BeforeAll
  @SuppressFBWarnings("RCN_REDUNDANT_NULLCHECK_WOULD_HAVE_BEEN_A_NPE") // See
  // https://github.com/spotbugs/spotbugs/issues/1694
  public static void setup() throws IOException, URISyntaxException {
    URI uri = ClasspathParserTest.class.getClassLoader().getResource("workspace").toURI();
    Map<String, String> env = new HashMap<>();
    env.put("create", "true");
    FileSystems.newFileSystem(uri, env);
    workspace = Paths.get(uri);
    directory = workspace.resolve("com/gazelle/java/javaparser/generators");
    try (Stream<Path> stream = Files.list(directory)) {
      testFiles =
          stream
              .filter(file -> !Files.isDirectory(file))
              .map(JavaSource::new)
              .collect(Collectors.toMap(SimpleJavaFileObject::getName, source -> source));
    }
    logger.info("Got Test Files {}", testFiles);
  }

  @BeforeEach
  public void setupPerTest() {
    parser = new ClasspathParser();
  }

  @Test
  public void pathTest() {
    logger.info("WORKSPACE={}", workspace);
    assertEquals("/workspace", workspace.toString());
    logger.info("directory={}", directory);
    assertEquals("/workspace/com/gazelle/java/javaparser/generators", directory.toString());
  }

  @Test
  public void recordsPackageTypeAndStaticWildcardImports(@TempDir Path root) throws IOException {
    Path source = root.resolve("Consumer.java");
    Files.writeString(
        source,
        "package consumer; import shared.*; import shared.Outer.*; import static shared.Helpers.*;"
            + " class Consumer {}");
    var files = List.of(new JavaSource(source));
    var expected = Set.of("shared.*", "shared.Outer.*", "shared.Helpers.*");
    assertEquals(expected, parser.parseClasses(files).wildcardImports);
  }

  @Test
  public void qualifiesNestedAnnotationsUsingImportedOuterClasses(@TempDir Path directory)
      throws IOException {
    Files.writeString(
        directory.resolve("Example.java"),
        "package sample;\n"
            + "import example.Outer;\n"
            + "import example.Outer.Direct;\n"
            + "@Outer.ClassMarker\n"
            + "class Example {\n"
            + "  @Outer.Nested.FieldMarker @example.OtherMarker Object field;\n"
            + "  @Outer.MethodMarker @Direct void run() {}\n"
            + "}\n");
    ParsedPackageData data = parser.parseClasses(directory, List.of("Example.java"));
    PerClassData annotations = data.perClassData.get("sample.Example");
    assertEquals(Set.of("example.Outer.ClassMarker"), annotations.annotations);
    assertEquals(
        Set.of("example.Outer.MethodMarker", "example.Outer.Direct"),
        annotations.perMethodAnnotations.get("run"));
    assertEquals(
        Set.of("example.Outer.Nested.FieldMarker", "example.OtherMarker"),
        annotations.perFieldAnnotations.get("field"));
  }

  @Test
  public void reportsMalformedSources(@TempDir Path directory) throws IOException {
    Files.writeString(directory.resolve("Broken.java"), "class Broken { void method( }");
    Assertions.assertThrows(
        IOException.class, () -> parser.parseClasses(directory, List.of("Broken.java")));
  }

  @Test
  public void simpleTest() throws IOException {
    List<? extends JavaFileObject> files =
        List.of(testFiles.get("/workspace/com/gazelle/java/javaparser/generators/Main.java"));
    assertEquals(1, files.size());
    ParsedPackageData data = parser.parseClasses(files);

    Assertions.assertTrue(data.usedTypes.isEmpty());
    assertEquals(Set.of("workspace.com.gazelle.java.javaparser.generators"), data.packages);
    assertEquals(Set.of("Main"), data.mainClasses);
  }

  @Test
  public void verifyPackages() throws IOException {
    List<? extends JavaFileObject> files =
        List.of(testFiles.get("/workspace/com/gazelle/java/javaparser/generators/Main.java"));
    ParsedPackageData data = parser.parseClasses(files);
    assertEquals(Set.of("workspace.com.gazelle.java.javaparser.generators"), data.packages);
  }

  @Test
  public void verifyNoPackageWithAnnotation() throws IOException {
    List<? extends JavaFileObject> files =
        List.of(testFiles.get("/workspace/com/gazelle/java/javaparser/generators/NoPackage.java"));
    ParsedPackageData data = parser.parseClasses(files);
    assertEquals(Set.of(), data.packages);
  }

  @Test
  public void verifyMainClasses() throws IOException {
    List<? extends JavaFileObject> files =
        List.of(testFiles.get("/workspace/com/gazelle/java/javaparser/generators/Main.java"));
    ParsedPackageData data = parser.parseClasses(files);

    assertEquals(Set.of("Main"), data.mainClasses);
  }

  @Test
  public void verifyNoMainClasses() throws IOException {
    List<? extends JavaFileObject> files =
        List.of(
            testFiles.get(
                "/workspace/com/gazelle/java/javaparser/generators/ClasspathParser.java"));
    ParsedPackageData data = parser.parseClasses(files);

    assertEquals(0, data.mainClasses.size());
  }

  @Test
  public void verifyPackagesUnique() throws IOException {
    List<? extends JavaFileObject> files =
        List.of(
            testFiles.get("/workspace/com/gazelle/java/javaparser/generators/Main.java"),
            testFiles.get("/workspace/com/gazelle/java/javaparser/generators/PackageParser.java"),
            testFiles.get(
                "/workspace/com/gazelle/java/javaparser/generators/ClasspathParser.java"));
    ParsedPackageData data = parser.parseClasses(files);

    assertEquals(Set.of("workspace.com.gazelle.java.javaparser.generators"), data.packages);
  }

  @Test
  public void verifyImportsOnParse() throws IOException {
    List<? extends JavaFileObject> files =
        List.of(testFiles.get("/workspace/com/gazelle/java/javaparser/generators/Hello.java"));
    ParsedPackageData data = parser.parseClasses(files);

    assertEquals(
        Set.of(
            "com.google.common.primitives.Ints",
            "workspace.com.gazelle.java.javaparser.generators.DeleteBookRequest",
            "workspace.com.gazelle.java.javaparser.generators.HelloProto"),
        data.usedTypes);
  }

  @Test
  public void testWildcardImportOverlap() throws IOException {
    List<? extends JavaFileObject> files =
        List.of(testFiles.get("/workspace/com/gazelle/java/javaparser/generators/Wildcards.java"));
    ParsedPackageData data = parser.parseClasses(files);
    assertEquals(Set.of("org.junit.jupiter.api.Assertions"), data.usedTypes);
    assertEquals(Set.of("org.junit.jupiter.api"), data.usedPackagesWithoutSpecificTypes);
  }

  @Test
  public void testFullyQualifiedClassUseNotViaImport() throws IOException {
    List<? extends JavaFileObject> files =
        List.of(
            testFiles.get("/workspace/com/gazelle/java/javaparser/generators/PackageParser.java"));
    ParsedPackageData data = parser.parseClasses(files);
    assertEquals(
        Set.of(
            "com.gazelle.java.ArrayParse",
            "com.gazelle.java.ClasspathParser",
            "com.gazelle.java.OtherClasspathParse"),
        data.usedTypes);
  }

  @Test
  public void testStaticImport() throws IOException {
    List<? extends JavaFileObject> files =
        List.of(
            testFiles.get("/workspace/com/gazelle/java/javaparser/generators/StaticImports.java"));
    ParsedPackageData data = parser.parseClasses(files);

    assertEquals(Set.of("com.gazelle.java.javaparser.ClasspathParser"), data.usedTypes);
  }

  @Test
  public void testWildcardImport() throws IOException {
    List<? extends JavaFileObject> files =
        List.of(
            testFiles.get("/workspace/com/gazelle/java/javaparser/generators/WildcardImport.java"));
    ParsedPackageData data = parser.parseClasses(files);

    assertEquals(Set.of("com.google.protobuf.JsonFormat"), data.usedTypes);
    assertEquals(Set.of("com.google.common.primitives"), data.usedPackagesWithoutSpecificTypes);
  }

  @Test
  public void testAnnotationAfterImport() throws IOException {
    List<? extends JavaFileObject> files =
        List.of(
            testFiles.get(
                "/workspace/com/gazelle/java/javaparser/generators/AnnotationAfterImport.java"));
    ParsedPackageData data = parser.parseClasses(files);

    assertEquals(
        Map.of(
            "workspace.com.gazelle.java.javaparser.generators.AnnotationAfterImport",
            new PerClassData(treeSet("com.example.FlakyTest"), new TreeMap<>(), new TreeMap<>())),
        data.perClassData);
  }

  @Test
  public void testAnnotationAfterImportOnNestedClass() throws IOException {
    List<? extends JavaFileObject> files =
        List.of(
            testFiles.get(
                "/workspace/com/gazelle/java/javaparser/generators/NestedClassAnnotations.java"));
    ParsedPackageData data = parser.parseClasses(files);

    assertEquals(
        Map.of(
            "workspace.com.gazelle.java.javaparser.generators.NestedClassAnnotations.Inner",
            new PerClassData(treeSet("com.example.FlakyTest"), new TreeMap<>(), new TreeMap<>())),
        data.perClassData);
  }

  @Test
  public void testAnnotationOnField() throws IOException {
    List<? extends JavaFileObject> files =
        List.of(
            testFiles.get(
                "/workspace/com/gazelle/java/javaparser/generators/AnnotationOnField.java"));
    ParsedPackageData data = parser.parseClasses(files);

    TreeMap<String, SortedSet<String>> expectedOuterClassFieldAnnotations = new TreeMap<>();
    expectedOuterClassFieldAnnotations.put("someField", treeSet("lombok.Getter"));

    TreeMap<String, SortedSet<String>> expectedInnerClassFieldAnnotations = new TreeMap<>();
    expectedInnerClassFieldAnnotations.put("canBeSet", treeSet("lombok.Setter"));

    TreeMap<String, SortedSet<String>> expectedInnerEnumFieldAnnotations = new TreeMap<>();
    expectedInnerEnumFieldAnnotations.put("size", treeSet("lombok.Getter"));

    TreeMap<String, PerClassData> expected = new TreeMap<>();
    expected.put(
        "workspace.com.gazelle.java.javaparser.generators.AnnotationOnField",
        new PerClassData(new TreeSet<>(), new TreeMap<>(), expectedOuterClassFieldAnnotations));
    expected.put(
        "workspace.com.gazelle.java.javaparser.generators.AnnotationOnField.InnerClass",
        new PerClassData(new TreeSet<>(), new TreeMap<>(), expectedInnerClassFieldAnnotations));
    expected.put(
        "workspace.com.gazelle.java.javaparser.generators.AnnotationOnField.InnerEnum",
        new PerClassData(new TreeSet<>(), new TreeMap<>(), expectedInnerEnumFieldAnnotations));

    assertEquals(expected, data.perClassData);
  }

  @Test
  public void testAnnotationAfterImportOnMethod() throws IOException {
    List<? extends JavaFileObject> files =
        List.of(
            testFiles.get(
                "/workspace/com/gazelle/java/javaparser/generators/AnnotationAfterImportOnMethod.java"));
    ParsedPackageData data = parser.parseClasses(files);

    TreeMap<String, SortedSet<String>> expectedPerMethodAnnotations = new TreeMap<>();
    expectedPerMethodAnnotations.put("someTest", treeSet("org.junit.jupiter.api.Test"));

    assertEquals(
        Map.of(
            "workspace.com.gazelle.java.javaparser.generators.AnnotationAfterImportOnMethod",
            new PerClassData(new TreeSet<>(), expectedPerMethodAnnotations, new TreeMap<>())),
        data.perClassData);
  }

  @Test
  public void testAnnotationFromJavaStandardLibrary() throws IOException {
    List<? extends JavaFileObject> files =
        List.of(
            testFiles.get(
                "/workspace/com/gazelle/java/javaparser/generators/AnnotationFromJavaStandardLibrary.java"));
    ParsedPackageData data = parser.parseClasses(files);

    // java.lang names are never attributed to the current package.
    assertEquals(Map.of(), data.perClassData);
  }

  @Test
  public void testAnnotationWithoutImport() throws IOException {
    List<? extends JavaFileObject> files =
        List.of(
            testFiles.get(
                "/workspace/com/gazelle/java/javaparser/generators/AnnotationWithoutImport.java"));
    ParsedPackageData data = parser.parseClasses(files);

    // An unimported annotation is assumed to live in the same package, as it does for Kotlin.
    assertEquals(
        Map.of(
            "workspace.com.gazelle.java.javaparser.generators.AnnotationWithoutImport",
            new PerClassData(
                treeSet("workspace.com.gazelle.java.javaparser.generators.WhoKnowsWhereIAmFrom"),
                new TreeMap<>(),
                new TreeMap<>())),
        data.perClassData);
  }

  @Test
  public void testFullyQualifieds() throws IOException {
    List<? extends JavaFileObject> files =
        List.of(
            testFiles.get(
                "/workspace/com/gazelle/java/javaparser/generators/FullyQualifieds.java"));
    ParsedPackageData data = parser.parseClasses(files);

    Set<String> expected =
        Set.of(
            "workspace.com.gazelle.java.javaparser.generators.DeleteBookRequest",
            "workspace.com.gazelle.java.javaparser.generators.DeleteBookResponse",
            "workspace.com.gazelle.java.javaparser.utils.Printer",
            "workspace.com.gazelle.java.javaparser.factories.Factory",
            "java.util.ArrayList");
    assertEquals(expected, data.usedTypes);
  }

  @Test
  public void testAnonymousInnerClass() throws IOException {
    List<? extends JavaFileObject> files =
        List.of(
            testFiles.get(
                "/workspace/com/gazelle/java/javaparser/generators/AnonymousInnerClass.java"));
    ParsedPackageData data = parser.parseClasses(files);

    Set<String> expectedTypes =
        Set.of(
            "java.util.HashMap", "javax.annotation.Nullable", "org.jetbrains.annotations.Nullable");
    assertEquals(expectedTypes, data.usedTypes);

    Map<String, PerClassData> expectedPerClassMetadata = new TreeMap<>();
    TreeMap<String, SortedSet<String>> expectedPerMethodAnnotations = new TreeMap<>();
    expectedPerMethodAnnotations.put("containsValue", treeSet("javax.annotation.Nullable"));
    // This anonymous inner class really has a name like $1, but we don't know what number it will
    // end up getting given, so we just use the empty string for anonymous inner classes.
    expectedPerClassMetadata.put(
        "workspace.com.gazelle.java.javaparser.generators.AnonymousInnerClass.",
        new PerClassData(treeSet(), expectedPerMethodAnnotations, new TreeMap<>()));
    assertEquals(expectedPerClassMetadata, data.perClassData);
  }

  @Test
  public void testMethodWithImportedType() throws IOException {
    List<? extends JavaFileObject> files =
        List.of(
            testFiles.get(
                "/workspace/com/gazelle/java/javaparser/generators/MethodWithImportedType.java"));
    ParsedPackageData data = parser.parseClasses(files);

    Set<String> expected =
        Set.of(
            "com.example.OuterReturnType",
            "com.example.OtherOuterReturnType",
            "com.example.Outer.InnerReturnType");
    assertEquals(expected, data.usedTypes);
  }

  @Test
  public void testInterfaceExports() throws IOException {
    List<? extends JavaFileObject> files =
        List.of(
            testFiles.get(
                "/workspace/com/gazelle/java/javaparser/generators/ExportingInterface.java"));
    ParsedPackageData data = parser.parseClasses(files);

    Set<String> expected = Set.of("example.external.NeedsExporting", "example.external.Outer");
    assertEquals(expected, data.exportedTypes);
  }

  @Test
  public void testTypeUseAnnotationsDoNotHideExportedTypes() throws IOException {
    ParsedPackageData plain =
        parser.parseClasses(
            List.of(
                testFiles.get(
                    "/workspace/com/gazelle/java/javaparser/generators/PlainTypeExportingClass.java")));
    parser = new ClasspathParser();
    ParsedPackageData annotated =
        parser.parseClasses(
            List.of(
                testFiles.get(
                    "/workspace/com/gazelle/java/javaparser/generators/AnnotatedTypeExportingClass.java")));

    assertFalse(plain.exportedTypes.isEmpty());
    assertEquals(plain.exportedTypes, annotated.exportedTypes);
    assertTrue(annotated.usedTypes.containsAll(plain.usedTypes));
    assertTrue(annotated.usedTypes.contains("example.external.TypeUse"));
  }

  @Test
  public void testClassExports() throws IOException {
    List<? extends JavaFileObject> files =
        List.of(
            testFiles.get("/workspace/com/gazelle/java/javaparser/generators/ExportingClass.java"));
    ParsedPackageData data = parser.parseClasses(files);

    Set<String> expected =
        Set.of(
            "example.external.PackageReturn",
            "example.external.ProtectedReturn",
            "example.external.PublicReturn");
    assertEquals(expected, data.exportedTypes);
  }

  @Test
  public void testSamePackageBareClassReference() throws IOException {
    List<? extends JavaFileObject> files =
        List.of(
            testFiles.get(
                "/workspace/com/gazelle/java/javaparser/generators/SamePackageReference.java"));
    ParsedPackageData data = parser.parseClasses(files);
    assertEquals(
        Set.of(
            "workspace.com.gazelle.java.javaparser.generators.AbstractIdentifier",
            "workspace.com.gazelle.java.javaparser.generators.SomeHelper",
            "workspace.com.gazelle.java.javaparser.generators.SomeInput",
            "workspace.com.gazelle.java.javaparser.generators.SomeInterface"),
        data.usedTypes);
  }

  @Test
  public void testSamePackageFiltersInnerClasses() throws IOException {
    List<? extends JavaFileObject> files =
        List.of(
            testFiles.get(
                "/workspace/com/gazelle/java/javaparser/generators/SamePackageWithInnerClass.java"));
    ParsedPackageData data = parser.parseClasses(files);
    assertEquals(
        Set.of("workspace.com.gazelle.java.javaparser.generators.ExternalHelper"), data.usedTypes);
  }

  @Test
  public void testSamePackageFiltersTypeParameters() throws IOException {
    List<? extends JavaFileObject> files =
        List.of(
            testFiles.get(
                "/workspace/com/gazelle/java/javaparser/generators/SamePackageWithGenerics.java"));
    ParsedPackageData data = parser.parseClasses(files);
    assertEquals(
        Set.of("workspace.com.gazelle.java.javaparser.generators.SomeBound"), data.usedTypes);
  }

  @Test
  public void testSamePackageAllTypePositions() throws IOException {
    // Exercises many code paths where checkFullyQualifiedType is called:
    // class annotation, field type, method annotation, method type param bound, throws clause.
    // Also verifies filtering of type parameters (R) and java.lang types (String).
    List<? extends JavaFileObject> files =
        List.of(
            testFiles.get(
                "/workspace/com/gazelle/java/javaparser/generators/SamePackageAllPositions.java"));
    ParsedPackageData data = parser.parseClasses(files);
    assertEquals(
        Set.of(
            "workspace.com.gazelle.java.javaparser.generators.SomeClassAnnotation",
            "workspace.com.gazelle.java.javaparser.generators.SomeFieldType",
            "workspace.com.gazelle.java.javaparser.generators.SomeMethodAnnotation",
            "workspace.com.gazelle.java.javaparser.generators.SomeMethodBound",
            "workspace.com.gazelle.java.javaparser.generators.SomeCheckedException"),
        data.usedTypes);
  }

  @Test
  public void testFqnAnnotationOnFieldAndClass() throws IOException {
    // `visitClass` and `visitVariable` have annotation loops that call
    // noteAnnotatedClass/noteAnnotatedField but never call handleAnnotations,
    // so FQN annotations (e.g. @com.example.ClassAnnotation) don't get passed
    // through checkFullyQualifiedType and are invisible to dependency resolution.
    // `visitMethod` does call `handleAnnotations`, so method-level FQN annotations work.
    List<? extends JavaFileObject> files =
        List.of(
            testFiles.get(
                "/workspace/com/gazelle/java/javaparser/generators/FqnAnnotationOnFieldAndClass.java"));
    ParsedPackageData data = parser.parseClasses(files);

    assertEquals(
        Set.of("com.example.ClassAnnotation", "com.example.FieldAnnotation"), data.usedTypes);
  }

  @Test
  public void testClassLiteral() throws IOException {
    // There is no `visitMemberSelect` override, so `Foo.class` patterns go
    // undetected. The expression part (`Foo`) should be treated as a type reference.
    List<? extends JavaFileObject> files =
        List.of(
            testFiles.get("/workspace/com/gazelle/java/javaparser/generators/ClassLiteral.java"));
    ParsedPackageData data = parser.parseClasses(files);

    assertEquals(
        Set.of(
            "com.example.Registry", "workspace.com.gazelle.java.javaparser.generators.MyHandler"),
        data.usedTypes);
  }

  @Test
  public void testBareClassMethodReceiver() throws IOException {
    // `visitMethodInvocation` only handles MemberSelectTree receivers
    // (`a.B.method()`), not IdentifierTree receivers (`B.method()`). A same-package
    // class used as a bare method receiver is missed because there's no import
    // to catch it and the method-invocation path never reaches `checkFullyQualifiedType`.
    List<? extends JavaFileObject> files =
        List.of(
            testFiles.get(
                "/workspace/com/gazelle/java/javaparser/generators/BareClassMethodReceiver.java"));
    ParsedPackageData data = parser.parseClasses(files);

    assertEquals(
        Set.of("workspace.com.gazelle.java.javaparser.generators.SamePackageHelper"),
        data.usedTypes);
  }

  @Test
  public void testLowercaseLocalMemberReceiversAreNotTypes() throws IOException {
    List<? extends JavaFileObject> files =
        List.of(
            testFiles.get(
                "/workspace/com/gazelle/java/javaparser/generators/MethodReceiverTypes.java"));
    ParsedPackageData data = parser.parseClasses(files);

    assertEquals(
        Set.of(
            "com.example.ImportedOuter",
            "com.example.UUID",
            "com.example.Utility",
            "workspace.com.gazelle.java.javaparser.generators.Outer",
            "workspace.com.gazelle.java.javaparser.generators.Outer.Inner",
            "workspace.com.gazelle.java.javaparser.generators.SamePackageHelper"),
        data.usedTypes);
    assertFalse(data.usedTypes.contains("jsonResp.TransmissionResults"));
    assertFalse(data.usedTypes.contains("record.AddressLine1"));
  }

  @Test
  public void recordsSamePackageStaticFieldReceivers(@TempDir Path directory) throws IOException {
    Files.writeString(
        directory.resolve("Consumer.java"),
        "package sample;\n"
            + "class Consumer {\n"
            + "  boolean matches(Object record, Object jsonResp) {\n"
            + "    return SampleState.ACTIVE == SampleState.INACTIVE\n"
            + "        || Settings.DEFAULT == record.AddressLine1\n"
            + "        || Settings.DEFAULT == jsonResp.TransmissionResults;\n"
            + "  }\n"
            + "}\n");
    ParsedPackageData data = parser.parseClasses(directory, List.of("Consumer.java"));
    assertEquals(Set.of("sample.SampleState", "sample.Settings"), data.usedTypes);
  }

  @Test
  public void recordsQualifiedThisReceivers(@TempDir Path directory) throws IOException {
    for (String expression :
        List.of(
            "Consumer.this",
            "Consumer.this.field",
            "Consumer.this.method()",
            "sample.Consumer.this",
            "sample.Consumer.this.field",
            "sample.Consumer.this.method()")) {
      assertQualifiedReceiverTypes(directory, expression);
    }
  }

  @Test
  public void recordsQualifiedSuperReceivers(@TempDir Path directory) throws IOException {
    for (String expression :
        List.of(
            "Consumer.super.field",
            "Consumer.super.method()",
            "sample.Consumer.super.field",
            "sample.Consumer.super.method()")) {
      assertQualifiedReceiverTypes(directory, expression);
    }
  }

  private void assertQualifiedReceiverTypes(Path directory, String expression) throws IOException {
    Files.writeString(
        directory.resolve("Consumer.java"),
        "package sample;\n"
            + "class Consumer extends Parent {\n"
            + "  Object field;\n"
            + "  Object method() { return null; }\n"
            + "  class Inner {\n"
            + "    Object value() { return "
            + expression
            + "; }\n"
            + "  }\n"
            + "}\n");
    var expected = Set.of("sample.Consumer", "sample.Parent");
    assertEquals(
        expected, parser.parseClasses(directory, List.of("Consumer.java")).usedTypes, expression);
  }

  @Test
  public void recordsQualifiedInterfaceSuperReceivers(@TempDir Path directory) throws IOException {
    Files.writeString(
        directory.resolve("Consumer.java"),
        "package sample;\n"
            + "import external.Imported;\n"
            + "class Consumer implements Imported, SamePackage {\n"
            + "  void run() {\n"
            + "    this.toString();\n"
            + "    super.toString();\n"
            + "    Imported.super.run();\n"
            + "    SamePackage.super.run();\n"
            + "  }\n"
            + "}\n");
    var expected = Set.of("external.Imported", "sample.SamePackage");
    assertEquals(expected, parser.parseClasses(directory, List.of("Consumer.java")).usedTypes);
  }

  @Test
  public void testStaticImportNestedClass() throws IOException {
    // Explicit static imports make nested types available as bare type owners.
    List<? extends JavaFileObject> files =
        List.of(
            testFiles.get(
                "/workspace/com/gazelle/java/javaparser/generators/StaticImportNestedClass.java"));
    ParsedPackageData data = parser.parseClasses(files);

    // Should contain the nested class FQN from the static import, not a
    // same-package fallback like workspace.com.gazelle...Inner
    assertEquals(
        Set.of("com.example.Outer", "com.example.Outer.Inner", "com.example.Outer.android_process"),
        data.usedTypes);
  }

  @Test
  public void testLowercaseLocalNestedOwner() throws IOException {
    List<? extends JavaFileObject> files =
        List.of(
            testFiles.get(
                "/workspace/com/gazelle/java/javaparser/generators/LowercaseLocalNestedOwner.java"));
    ParsedPackageData data = parser.parseClasses(files);

    assertTrue(
        data.usedTypes.contains("workspace.com.gazelle.java.javaparser.generators.sample_record"));
    assertFalse(data.usedTypes.contains("sample_record.Builder"));
  }

  @Test
  public void parseClassesByPath(@TempDir Path tempDir) throws IOException {
    Path src = tempDir.resolve("Greeter.java");
    Files.writeString(src, "package demo; public class Greeter {}");

    ParsedPackageData data = parser.parseClasses(tempDir, List.of("Greeter.java"));

    assertEquals(Set.of("demo"), data.packages);
    assertEquals(Set.of("demo.Greeter"), data.declaredTypes);
  }

  @Test
  public void parseClassesByPathClosesFileManager(@TempDir Path tempDir) throws IOException {
    Path src = tempDir.resolve("Greeter.java");
    Files.writeString(src, "package demo; public class Greeter {}");

    JavaCompiler realCompiler = ToolProvider.getSystemJavaCompiler();
    try (StandardJavaFileManager realFm = realCompiler.getStandardFileManager(null, null, null)) {
      // delegatesTo gives us a recording proxy that forwards every call to realFm — unlike spy(),
      // which fails on JavacFileManager because of its internal init state. We deliberately don't
      // close observableFm from here: its close() call is what this test is asserting.
      @SuppressWarnings("PMD.CloseResource")
      StandardJavaFileManager observableFm =
          mock(StandardJavaFileManager.class, withSettings().defaultAnswer(delegatesTo(realFm)));
      JavaCompiler mockCompiler = mock(JavaCompiler.class);
      when(mockCompiler.getStandardFileManager(any(), any(), any())).thenReturn(observableFm);
      when(mockCompiler.getTask(any(), any(), any(), any(), any(), any()))
          .thenAnswer(
              inv ->
                  realCompiler.getTask(
                      inv.getArgument(0),
                      inv.getArgument(1),
                      inv.getArgument(2),
                      inv.getArgument(3),
                      inv.getArgument(4),
                      inv.getArgument(5)));

      parser.parseClasses(mockCompiler, tempDir, List.of("Greeter.java"));

      verify(observableFm).close();
    }
  }

  @Test
  public void batchReusesAndClosesSingleFileManager(@TempDir Path tempDir) throws IOException {
    Files.writeString(tempDir.resolve("First.java"), "package demo; public class First {}");
    Files.writeString(tempDir.resolve("Second.java"), "package demo; public class Second {}");

    JavaCompiler realCompiler = ToolProvider.getSystemJavaCompiler();
    try (StandardJavaFileManager realFm = realCompiler.getStandardFileManager(null, null, null)) {
      @SuppressWarnings("PMD.CloseResource")
      StandardJavaFileManager observableFm =
          mock(StandardJavaFileManager.class, withSettings().defaultAnswer(delegatesTo(realFm)));
      JavaCompiler mockCompiler = mock(JavaCompiler.class);
      when(mockCompiler.getStandardFileManager(any(), any(), any())).thenReturn(observableFm);
      when(mockCompiler.getTask(any(), any(), any(), any(), any(), any()))
          .thenAnswer(
              inv ->
                  realCompiler.getTask(
                      inv.getArgument(0),
                      inv.getArgument(1),
                      inv.getArgument(2),
                      inv.getArgument(3),
                      inv.getArgument(4),
                      inv.getArgument(5)));

      try (ClasspathParser.Batch batch = parser.openBatch(mockCompiler)) {
        ParsedPackageData first = batch.parseClasses(tempDir, List.of("First.java"));
        ParsedPackageData second = batch.parseClasses(tempDir, List.of("Second.java"));
        assertEquals(Set.of("demo.First"), first.declaredTypes);
        assertEquals(Set.of("demo.Second"), second.declaredTypes);
      }

      verify(mockCompiler).getStandardFileManager(any(), any(), any());
      verify(observableFm).close();
    }
  }

  @Test
  public void genericReturnTypesExportArguments(@TempDir Path tempDir) throws IOException {
    Files.writeString(
        tempDir.resolve("GenericExports.java"),
        "package demo;\n"
            + "import wrapper.Container;\n"
            + "import item.Item;\n"
            + "import nested.Nested;\n"
            + "import direct.Direct;\n"
            + "public interface GenericExports {\n"
            + "  Container<Item> single();\n"
            + "  Container<Nested<Item>> nested();\n"
            + "  Container<Item>[] array();\n"
            + "  Direct direct();\n"
            + "}\n");

    ParsedPackageData data = parser.parseClasses(tempDir, List.of("GenericExports.java"));

    assertEquals(
        Set.of("wrapper.Container", "nested.Nested", "item.Item", "direct.Direct"),
        data.exportedTypes);
    assertEquals(
        Set.of("wrapper.Container", "nested.Nested", "item.Item", "direct.Direct"), data.usedTypes);
  }

  @Test
  public void oneSegmentPackageReceiversAreRecordedWhileScopedValuesAreExcluded(
      @TempDir Path tempDir) throws IOException {
    Files.writeString(
        tempDir.resolve("SingleSegmentPackageReceivers.java"),
        "package demo;\n"
            + "public class SingleSegmentPackageReceivers {\n"
            + "  private Object fieldObj;\n"
            + "  public void run(Object paramObj) {\n"
            + "    Object localObj = null;\n"
            + "    foo.Utility.create();\n"
            + "    Object c = bar.Constants.DEFAULT;\n"
            + "    localObj.TransmissionResults.trim();\n"
            + "    paramObj.AddressLine1.replaceFirst();\n"
            + "    fieldObj.NestedField.call();\n"
            + "    this.fieldObj.NestedField.call();\n"
            + "    for (Object loopVar : new Object[0]) {\n"
            + "      loopVar.NestedItem.process();\n"
            + "    }\n"
            + "    try {\n"
            + "      baz.Scoped.run();\n"
            + "    } catch (RuntimeException ex) {\n"
            + "      ex.Detail.format();\n"
            + "    }\n"
            + "  }\n"
            + "}\n");

    ParsedPackageData data =
        parser.parseClasses(tempDir, List.of("SingleSegmentPackageReceivers.java"));

    assertEquals(Set.of("foo.Utility", "bar.Constants", "baz.Scoped"), data.usedTypes);
  }

  @Test
  public void singleSegmentPackageReceiversRespectLoopTryAndSwitchScopes(@TempDir Path tempDir)
      throws IOException {
    Files.writeString(
        tempDir.resolve("ScopedReceivers.java"),
        "package demo;\n"
            + "public class ScopedReceivers {\n"
            + "  void test(int n) throws Exception {\n"
            + "    for (String iter : iter.Source.items()) {\n"
            + "      iter.Length();\n"
            + "    }\n"
            + "    try (AutoCloseable res = null) {\n"
            + "      res.Close();\n"
            + "    } catch (Exception e) {\n"
            + "      res.CatchHelper.log(e);\n"
            + "    } finally {\n"
            + "      res.FinallyHelper.done();\n"
            + "    }\n"
            + "    switch (n) {\n"
            + "      case 1:\n"
            + "        Object sw = null;\n"
            + "        break;\n"
            + "      case 2:\n"
            + "        sw.Fake();\n"
            + "        break;\n"
            + "    }\n"
            + "    sw.AfterSwitch.run();\n"
            + "  }\n"
            + "}\n");

    ParsedPackageData data = parser.parseClasses(tempDir, List.of("ScopedReceivers.java"));

    assertEquals(
        Set.of("iter.Source", "res.CatchHelper", "res.FinallyHelper", "sw.AfterSwitch"),
        data.usedTypes);
  }

  @Test
  public void unrelatedLocalLowercaseClassDoesNotHidePackageQualifiedType(@TempDir Path tempDir)
      throws IOException {
    Files.writeString(
        tempDir.resolve("LocalLowercaseType.java"),
        "package demo;\n"
            + "public class LocalLowercaseType {\n"
            + "  static class com {}\n"
            + "  static class LocalType {\n"
            + "    static class Inner {}\n"
            + "  }\n"
            + "  public com.vendor.Widget build(LocalType.Inner inner) {\n"
            + "    return null;\n"
            + "  }\n"
            + "}\n");

    ParsedPackageData data = parser.parseClasses(tempDir, List.of("LocalLowercaseType.java"));

    assertEquals(Set.of("com.vendor.Widget"), data.usedTypes);
    assertEquals(Set.of("com.vendor.Widget"), data.exportedTypes);
  }

  private <T> TreeSet<T> treeSet(T... values) {
    return new TreeSet<>(Arrays.asList(values));
  }

  @edu.umd.cs.findbugs.annotations.SuppressFBWarnings(
      value = "THROWS",
      justification = "Just a test, and function is used in stream")
  static class JavaSource extends SimpleJavaFileObject {
    String fileSource;

    @SuppressFBWarnings
    public JavaSource(Path path) {
      // The superclass requires that the path points at a filesystem not a jar, so we make up a
      // sketchy fake path for it.
      super(Path.of(path.toString()).toUri(), JavaFileObject.Kind.SOURCE);
      readFileFromSource(path);
    }

    private void readFileFromSource(Path path) {
      try {
        fileSource = Files.readString(path);
      } catch (IOException ex) {
        throw new RuntimeException(
            String.format("Unable to read java file: %s: %s", path, ex.getMessage()), ex);
      }
    }

    @Override
    public CharSequence getCharContent(boolean ignoreEncodingErrors) {
      return fileSource;
    }
  }
}
