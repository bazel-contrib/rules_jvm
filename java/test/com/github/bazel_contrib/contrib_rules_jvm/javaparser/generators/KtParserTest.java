package com.github.bazel_contrib.contrib_rules_jvm.javaparser.generators;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import java.io.IOException;
import java.net.URI;
import java.net.URISyntaxException;
import java.nio.file.FileSystem;
import java.nio.file.FileSystems;
import java.nio.file.Files;
import java.nio.file.Path;
import java.nio.file.Paths;
import java.util.HashMap;
import java.util.List;
import java.util.Set;
import java.util.stream.Collectors;
import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.BeforeAll;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.io.TempDir;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

public class KtParserTest {
  private static final Logger logger = LoggerFactory.getLogger(KtParserTest.class);

  private static Path workspace;
  private static Path directory;

  private KtParser parser;

  @BeforeAll
  public static void setup() throws IOException, URISyntaxException {
    URI workspaceUri = KtParserTest.class.getClassLoader().getResource("workspace").toURI();
    try (@SuppressWarnings("unused")
        FileSystem fileSystem = FileSystems.newFileSystem(workspaceUri, new HashMap<>())) {
      // The IntelliJ file manager doesn't support reading resources from a jar, so we need to
      // extract them into a temporary directory before accessing them from the KtParser.
      Path workspaceResourcePath = Paths.get(workspaceUri);
      Path directoryResourcePath =
          workspaceResourcePath.resolve("com/gazelle/kotlin/javaparser/generators");

      workspace = Files.createTempDirectory("workspace");
      directory = workspace.resolve("com/gazelle/kotlin/javaparser/generators");
      directory = Files.createDirectories(directory);

      Files.walk(directoryResourcePath)
          .forEach(
              file -> {
                if (Files.isDirectory(file)) {
                  return;
                }
                try {
                  byte[] bytes = Files.readAllBytes(file);
                  Files.write(directory.resolve(file.getFileName().toString()), bytes);
                } catch (Exception e) {
                  logger.error("Error copying file " + file.toString(), e);
                }
              });
    }
  }

  @BeforeEach
  public void setupPerTest() {
    parser = new KtParser();
  }

  @AfterEach
  public void closeParser() {
    parser.close();
  }

  @Test
  public void defaultJvmStaticDoesNotCreateSamePackageDependency(@TempDir Path root)
      throws IOException {
    Path source = root.resolve("Example.kt");
    Files.writeString(
        source,
        "package example\n" + "object Example { @JvmStatic fun task(): Runnable = Runnable {} }");
    ParsedPackageData data = parser.parseClasses(List.of(source));

    assertFalse(data.usedTypes.contains("example.JvmStatic"), data.usedTypes.toString());
    assertFalse(data.usedTypes.contains("example.Runnable"), data.usedTypes.toString());
  }

  private ParsedPackageData parseKotlin(Path root, String source) throws IOException {
    Files.createDirectories(root);
    Path file = root.resolve("Example.kt");
    Files.writeString(file, source);
    return parser.parseClasses(List.of(file));
  }

  @Test
  public void recordsClassAnnotationsResolvedThroughImportsPackageAndQualifiedNames(
      @TempDir Path root) throws IOException {
    ParsedPackageData data =
        parseKotlin(
            root,
            "package example\n"
                + "import com.squareup.moshi.JsonClass\n"
                + "import com.other.Alias as Renamed\n"
                + "import com.other.Holder\n"
                + "@JsonClass(generateAdapter = true) class Imported\n"
                + "@Local class SamePackage\n"
                + "@com.fq.Qualified class FullyQualified\n"
                + "@Renamed object Aliased\n"
                + "@Holder.Nested class Nested\n"
                + "@Deprecated class BuiltIn\n");

    assertEquals(
        Set.of("com.squareup.moshi.JsonClass"),
        data.perClassData.get("example.Imported").annotations);
    assertEquals(Set.of("example.Local"), data.perClassData.get("example.SamePackage").annotations);
    assertEquals(
        Set.of("com.fq.Qualified"), data.perClassData.get("example.FullyQualified").annotations);
    assertEquals(Set.of("com.other.Alias"), data.perClassData.get("example.Aliased").annotations);
    assertEquals(
        Set.of("com.other.Holder.Nested"), data.perClassData.get("example.Nested").annotations);
    assertEquals(Set.of(), data.perClassData.get("example.BuiltIn").annotations);
  }

  @Test
  public void recordsAnnotationsDeclaredInTheSameFile(@TempDir Path root) throws IOException {
    ParsedPackageData data =
        parseKotlin(
            root,
            "package example\n"
                + "annotation class SlowTest\n"
                + "@SlowTest class Tagged\n"
                + "class Holder { annotation class Inner }\n");

    assertEquals(Set.of("example.SlowTest"), data.perClassData.get("example.Tagged").annotations);
    assertFalse(data.usedTypes.contains("example.SlowTest"), data.usedTypes.toString());
  }

  @Test
  public void recordsMemberAnnotationsByNameLikeJava(@TempDir Path root) throws IOException {
    ParsedPackageData data =
        parseKotlin(
            root,
            "package example\n"
                + "import a.OnMethod\n"
                + "import a.OnProperty\n"
                + "import a.OnParam\n"
                + "import a.OnCtor\n"
                + "class Example @OnCtor constructor(@OnParam val param: String) {\n"
                + "  @OnProperty val property = 1\n"
                + "  @OnMethod fun method() {}\n"
                + "}\n");

    PerClassData example = data.perClassData.get("example.Example");
    assertEquals(Set.of("a.OnMethod"), example.perMethodAnnotations.get("method"));
    assertEquals(Set.of("a.OnCtor"), example.perMethodAnnotations.get("<init>"));
    assertEquals(Set.of("a.OnProperty"), example.perFieldAnnotations.get("property"));
    assertEquals(Set.of("a.OnParam"), example.perFieldAnnotations.get("param"));
  }

  @Test
  public void recordsTopLevelCallableAnnotationsOnTheFileFacade(@TempDir Path root)
      throws IOException {
    ParsedPackageData data =
        parseKotlin(root, "package example\nimport a.Marker\n@Marker fun top() {}\n");

    assertEquals(
        Set.of("a.Marker"),
        data.perClassData.get("example.ExampleKt").perMethodAnnotations.get("top"));
  }

  @Test
  public void doesNotRecordAnnotationsOfPrivateClasses(@TempDir Path root) throws IOException {
    ParsedPackageData data =
        parseKotlin(
            root,
            "package example\nimport a.Marker\n"
                + "@Marker private class Hidden { @Marker fun member() {} }\n");

    assertFalse(data.perClassData.containsKey("example.Hidden"), data.perClassData.toString());
  }

  @Test
  public void explicitJvmStaticImportStillResolves(@TempDir Path root) throws IOException {
    Path source = root.resolve("Example.kt");
    Files.writeString(
        source,
        "package example\n"
            + "import custom.JvmStatic\n"
            + "object Example { @JvmStatic fun task() {} }");
    ParsedPackageData data = parser.parseClasses(List.of(source));

    assertTrue(data.usedTypes.contains("custom.JvmStatic"), data.usedTypes.toString());
    assertFalse(data.usedTypes.contains("example.JvmStatic"), data.usedTypes.toString());
  }

  @Test
  public void distinguishesWildcardImportsFromNamedFunctions(@TempDir Path root)
      throws IOException {
    Path named = root.resolve("Named.kt");
    Path wildcard = root.resolve("Wildcard.kt");
    Files.writeString(named, "package consumer\nimport shared.function\nclass Named");
    Files.writeString(
        wildcard,
        "package consumer\n"
            + "import shared.function\n"
            + "import shared.*\n"
            + "import other.Outer.*\n"
            + "class Wildcard");
    ParsedPackageData namedData = parser.parseClasses(List.of(named));
    assertEquals(Set.of("shared"), namedData.usedPackagesWithoutSpecificTypes);
    assertEquals(Set.of(), namedData.wildcardImports);
    ParsedPackageData wildcardData = parser.parseClasses(List.of(wildcard));
    assertEquals(Set.of("shared.*", "other.Outer.*"), wildcardData.wildcardImports);
  }

  @Test
  public void reusedParserKeepsPackagesAndImportsIsolated(@TempDir Path root) throws IOException {
    Path first = Files.createDirectories(root.resolve("first")).resolve("Example.kt");
    Path second = Files.createDirectories(root.resolve("second")).resolve("Example.kt");
    Files.writeString(
        first, "package first\nimport external.First\nclass Example(val value: First)");
    Files.writeString(
        second, "package second\nimport external.Second\nclass Example(val value: Second)");
    ParsedPackageData firstData = parser.parseClasses(List.of(first));
    ParsedPackageData secondData = parser.parseClasses(List.of(second));
    ParsedPackageData repeated = parser.parseClasses(List.of(first));

    assertEquals(Set.of("first"), firstData.packages);
    assertEquals(Set.of("second"), secondData.packages);
    assertTrue(firstData.usedTypes.contains("external.First"));
    assertFalse(firstData.usedTypes.contains("external.Second"));
    assertTrue(secondData.usedTypes.contains("external.Second"));
    assertFalse(secondData.usedTypes.contains("external.First"));
    assertEquals(firstData.packages, repeated.packages);
    assertEquals(firstData.usedTypes, repeated.usedTypes);
    assertEquals(firstData.declaredTypes, repeated.declaredTypes);
    assertEquals(firstData.exportedTypes, repeated.exportedTypes);
    assertEquals(firstData.perClassData.keySet(), repeated.perClassData.keySet());
  }

  @Test
  public void reusedParserReflectsInPlaceFileEdits(@TempDir Path root) throws IOException {
    Path source = root.resolve("Example.kt");
    Files.writeString(
        source, "package example\nimport external.First\nclass Example(val value: First)");
    ParsedPackageData initial = parser.parseClasses(List.of(source));
    assertTrue(initial.usedTypes.contains("external.First"));

    Files.writeString(
        source,
        "\uFEFFpackage example\r\nimport external.Second\r\nclass Example(val value: Second)");
    ParsedPackageData updated = parser.parseClasses(List.of(source));
    assertTrue(updated.usedTypes.contains("external.Second"));
    assertFalse(updated.usedTypes.contains("external.First"));
  }

  @Test
  public void filesKeepImportsIsolatedRegardlessOfOrder(@TempDir Path root) throws IOException {
    Path imported = root.resolve("Imported.kt");
    Path samePackage = root.resolve("SamePackage.kt");
    Files.writeString(
        imported,
        "package example\nimport external.Value as Shared\nclass Imported(val value: Shared)");
    Files.writeString(samePackage, "package example\nclass SamePackage(val value: Shared)");
    ParsedPackageData expected = parser.parseClasses(List.of(imported));
    expected.merge(parser.parseClasses(List.of(samePackage)));

    for (List<Path> files :
        List.of(List.of(imported, samePackage), List.of(samePackage, imported))) {
      ParsedPackageData actual = parser.parseClasses(files);
      assertEquals(expected.usedTypes, actual.usedTypes);
      assertEquals(expected.exportedTypes, actual.exportedTypes);
      assertEquals(expected.declaredTypes, actual.declaredTypes);
      assertEquals(expected.perClassData, actual.perClassData);
    }
  }

  @Test
  public void failedRequestDoesNotPoisonReusedParser(@TempDir Path root) throws IOException {
    assertThrows(
        RuntimeException.class, () -> parser.parseClasses(List.of(root.resolve("Missing.kt"))));
    Path valid = root.resolve("Valid.kt");
    Files.writeString(valid, "package valid\nclass Valid");
    assertEquals(Set.of("valid.Valid"), parser.parseClasses(List.of(valid)).declaredTypes);
  }

  @Test
  public void recordsImportableTypeAliases(@TempDir Path root) throws IOException {
    Path source = root.resolve("Aliases.kt");
    Files.writeString(
        source,
        "package example\ntypealias PublicAlias = String\n"
            + "internal typealias InternalAlias = String\nprivate typealias PrivateAlias = String");

    ParsedPackageData data = parser.parseClasses(List.of(source));

    assertEquals(Set.of("example.PublicAlias", "example.InternalAlias"), data.declaredTypes);
    assertEquals(Set.of("example.InternalAlias"), data.internalTypes);
  }

  @Test
  public void privateNestedTypeIsNotAnExternalUse(@TempDir Path root) throws IOException {
    Path source = root.resolve("Outer.kt");
    Files.writeString(
        source,
        "package example\n"
            + "\n"
            + "class Outer {\n"
            + "  val data: TestData? = null\n"
            + "\n"
            + "  private data class TestData(val value: String)\n"
            + "}\n");

    ParsedPackageData data = parser.parseClasses(List.of(source));

    assertEquals(Set.of("example.Outer"), data.declaredTypes);
    assertEquals(Set.of(), data.usedTypes);
  }

  @Test
  public void qualifiedNestedTypeIsNotAnExternalUse(@TempDir Path root) throws IOException {
    Path source = root.resolve("Outer.kt");
    Files.writeString(
        source,
        "package example\n"
            + "\n"
            + "object Outer {\n"
            + "  sealed interface Availability {\n"
            + "    data class Range(val min: Int) : Availability\n"
            + "  }\n"
            + "\n"
            + "  fun describe(availability: Availability): Availability.Range? =\n"
            + "    when (availability) {\n"
            + "      is Availability.Range -> Availability.Range(availability.min)\n"
            + "    }\n"
            + "}\n");

    ParsedPackageData data = parser.parseClasses(List.of(source));

    assertEquals(Set.of(), data.usedTypes);
  }

  @Test
  public void localClassDoesNotExportShadowedImport(@TempDir Path root) throws IOException {
    Path source = root.resolve("Example.kt");
    Files.writeString(
        source,
        "package example\n"
            + "import external.Flag\n"
            + "\n"
            + "fun String.example() {\n"
            + "  class Flag(val value: String)\n"
            + "  Flag(\"local\")\n"
            + "}\n");

    ParsedPackageData data = parser.parseClasses(List.of(source));

    assertEquals(Set.of("external.Flag"), data.usedTypes);
    assertEquals(Set.of(), data.exportedTypes);
  }

  @Test
  public void localClassScopesPreserveExternalExports(@TempDir Path root) throws IOException {
    Path source = root.resolve("Example.kt");
    Files.writeString(
        source,
        "package example\n"
            + "import external.Before\n"
            + "import external.After\n"
            + "\n"
            + "fun String.example() {\n"
            + "  Before()\n"
            + "  class Before\n"
            + "  Before()\n"
            + "  run {\n"
            + "    class After\n"
            + "    After()\n"
            + "  }\n"
            + "  After()\n"
            + "}\n");

    ParsedPackageData data = parser.parseClasses(List.of(source));

    assertEquals(Set.of("external.Before", "external.After"), data.exportedTypes);
  }

  @Test
  public void lexicalClassesDoNotResolveToImportedReceivers(@TempDir Path root) throws IOException {
    Path source = root.resolve("Example.kt");
    Files.writeString(
        source,
        "package example\n"
            + "import external.Flag\n"
            + "\n"
            + "class Example {\n"
            + "  class Flag { class Nested }\n"
            + "\n"
            + "  fun example() {\n"
            + "    Flag.Nested()\n"
            + "    Flag.Nested::class.java\n"
            + "  }\n"
            + "}\n");

    ParsedPackageData data = parser.parseClasses(List.of(source));

    assertEquals(Set.of("external.Flag"), data.usedTypes);
  }

  @Test
  public void localTypesAreNotExternalUses(@TempDir Path root) throws IOException {
    Path source = root.resolve("Example.kt");
    Files.writeString(
        source,
        "package example\n"
            + "\n"
            + "class Example {\n"
            + "  fun parse() {\n"
            + "    data class Payload(val value: String, val previous: Payload? = null)\n"
            + "    val value: Payload = Payload(\"value\")\n"
            + "    listOf<Payload>(value)\n"
            + "    Payload::class.java\n"
            + "    run {\n"
            + "      val outer: Payload = value\n"
            + "      data class Payload(val count: Int)\n"
            + "      Payload(1)\n"
            + "    }\n"
            + "    Payload(\"after nested block\")\n"
            + "  }\n"
            + "}\n");

    ParsedPackageData data = parser.parseClasses(List.of(source));

    assertEquals(Set.of(), data.usedTypes);
    assertEquals(Set.of("example.Example"), data.declaredTypes);
    assertEquals(Set.of("example.Example"), data.perClassData.keySet());
  }

  @Test
  public void localTypeScopesPreserveExternalUses(@TempDir Path root) throws IOException {
    Path source = root.resolve("Example.kt");
    Files.writeString(
        source,
        "package example\n"
            + "\n"
            + "import external.OtherFunction\n"
            + "\n"
            + "class Example {\n"
            + "  fun parse() {\n"
            + "    BeforeDeclaration()\n"
            + "    class BeforeDeclaration\n"
            + "    BeforeDeclaration()\n"
            + "    run {\n"
            + "      class AfterBlock\n"
            + "      AfterBlock()\n"
            + "    }\n"
            + "    AfterBlock()\n"
            + "    class OtherFunction\n"
            + "  }\n"
            + "\n"
            + "  fun outside(): OtherFunction = OtherFunction()\n"
            + "}\n");

    ParsedPackageData data = parser.parseClasses(List.of(source));

    assertEquals(
        Set.of("example.BeforeDeclaration", "example.AfterBlock", "external.OtherFunction"),
        data.usedTypes);
    assertEquals(Set.of("external.OtherFunction"), data.exportedTypes);
  }

  @Test
  public void kotlinDefaultImportsAreNotSamePackageTypes(@TempDir Path root) throws IOException {
    Path source = root.resolve("Defaults.kt");
    Files.writeString(
        source,
        "package example\n"
            + "\n"
            + "class Defaults {\n"
            + "  @JvmField val pattern = Regex(\"[a-z]+\")\n"
            + "  val names = ArrayList<String>()\n"
            + "  val counts = HashMap<String, Int>()\n"
            + "  val range: IntRange = IntRange(0, 1)\n"
            + "\n"
            + "  val transform: Function1<String, Int>? = null\n"
            + "\n"
            + "  @OptIn(ExperimentalStdlibApi::class)\n"
            + "  fun attempt(): Result<Unit> = Result.success(Unit)\n"
            + "\n"
            + "  fun <A : Annotation> describe(annotation: A): String = annotation.toString()\n"
            + "}\n");

    ParsedPackageData data = parser.parseClasses(List.of(source));

    assertEquals(Set.of(), data.usedTypes);
  }

  @Test
  public void anonymousObjectMembersAreNotDeclaredAsPackageSymbols() throws IOException {
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("AnonymousObjectMembers.kt"));

    assertTrue(data.usedTypes.contains("com.example.ConfigureDependency"));
    assertTrue(data.usedTypes.contains("com.example.InstallDependency"));
    assertTrue(data.usedTypes.contains("com.example.PrivateInstallDependency"));
    assertTrue(data.usedTypes.contains("com.example.ObjectPropertyDependency"));
    assertTrue(data.usedTypes.contains("com.example.MutableObjectPropertyDependency"));
    assertTrue(data.usedTypes.contains("com.example.DelegatedObjectPropertyDependency"));
    assertEquals(
        Set.of("workspace.com.gazelle.kotlin.javaparser.generators.ExampleModuleFactory"),
        data.declaredTypes);
    assertEquals(
        Set.of("workspace.com.gazelle.kotlin.javaparser.generators.ExampleModuleFactory"),
        data.perClassData.keySet());
  }

  @Test
  public void closedParserRejectsFurtherRequests() {
    parser.close();
    parser.close();
    assertThrows(IllegalStateException.class, () -> parser.parseClasses(List.of()));
  }

  @Test
  public void topLevelMainFunction() throws IOException {
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("Main.kt"));

    assertEquals(Set.of("workspace.com.gazelle.kotlin.javaparser.generators"), data.packages);
    assertEquals(Set.of("MainKt"), data.mainClasses);
    assertEquals(
        Set.of("workspace.com.gazelle.kotlin.javaparser.generators.main"), data.declaredTypes);
    assertEquals(
        Set.of("workspace.com.gazelle.kotlin.javaparser.generators.MainKt"),
        data.perClassData.keySet());
  }

  @Test
  public void fileJvmNameSetsTopLevelFacade() throws IOException {
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("JvmNamedMain.kt"));

    assertEquals(Set.of("Osgi"), data.mainClasses);
    assertEquals(
        Set.of("workspace.com.gazelle.kotlin.javaparser.generators.Osgi"),
        data.perClassData.keySet());
  }

  @Test
  public void mainInClass() throws IOException {
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("MainInClass.kt"));

    assertEquals(Set.of("workspace.com.gazelle.kotlin.javaparser.generators"), data.packages);
    assertEquals(Set.of("MainInClass"), data.mainClasses);
    assertEquals(
        Set.of(
            "workspace.com.gazelle.kotlin.javaparser.generators.MainInClass",
            "workspace.com.gazelle.kotlin.javaparser.generators.MainInClass.Companion"),
        data.perClassData.keySet());
    assertEquals(
        Set.of("workspace.com.gazelle.kotlin.javaparser.generators.MainInClass"),
        data.declaredTypes);
  }

  @Test
  public void mainInNamedObject() throws IOException {
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("MainInNamedObject.kt"));

    assertEquals(Set.of("workspace.com.gazelle.kotlin.javaparser.generators"), data.packages);
    assertEquals(Set.of("MainInNamedObject"), data.mainClasses);
    assertEquals(
        Set.of("workspace.com.gazelle.kotlin.javaparser.generators.MainInNamedObject"),
        data.perClassData.keySet());
  }

  @Test
  public void mainOnCompanion() throws IOException {
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("MainOnCompanion.kt"));

    assertEquals(Set.of("workspace.com.gazelle.kotlin.javaparser.generators"), data.packages);
    assertEquals(Set.of("MainOnCompanion.Companion"), data.mainClasses);
  }

  @Test
  public void exportingClassTest() throws IOException {
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("ExportingClass.kt"));

    assertEquals(
        Set.of(
            "example.external.FinalProperty",
            "example.external.VarProperty",
            "example.external.InternalReturn",
            "example.external.ProtectedReturn",
            "example.external.PublicReturn",
            "example.external.ParameterizedReturn"),
        data.exportedTypes);
  }

  @Test
  public void exportsVisibleConstructorAndFunctionParameterTypes(@TempDir Path root)
      throws IOException {
    Path source = root.resolve("Config.kt");
    Files.writeString(
        source,
        "package example\n"
            + "import external.Masked\n"
            + "import external.MutableValue\n"
            + "import external.StoredInput\n"
            + "import external.Input\n"
            + "import external.SecondaryInput\n"
            + "import external.MethodInput\n"
            + "import external.PrivateInput\n"
            + "import external.LocalClassInput\n"
            + "class Config(\n"
            + "  val password: Masked?,\n"
            + "  var value: MutableValue,\n"
            + "  private val stored: StoredInput,\n"
            + "  input: Input,\n"
            + ") {\n"
            + "  constructor(input: SecondaryInput) : this(null, TODO(), TODO(), TODO())\n"
            + "  fun call(input: List<MethodInput>) {}\n"
            + "  private fun hidden(input: PrivateInput) {}\n"
            + "}\n"
            + "class Hidden constructor() {\n"
            + "  private constructor(input: PrivateInput) : this()\n"
            + "}\n"
            + "fun makeLocal() {\n"
            + "  class Local {\n"
            + "    fun call(input: LocalClassInput) {}\n"
            + "  }\n"
            + "}\n");

    ParsedPackageData data = parser.parseClasses(List.of(source));

    assertEquals(
        Set.of(
            "external.Input",
            "external.Masked",
            "external.MethodInput",
            "external.MutableValue",
            "external.SecondaryInput",
            "external.StoredInput"),
        data.exportedTypes);
    assertTrue(
        data.usedTypes.containsAll(Set.of("external.PrivateInput", "external.LocalClassInput")));
  }

  @Test
  public void exportsGenericSignatureTypesWithoutExportingPrivateOrBodyTypes(@TempDir Path root)
      throws IOException {
    Path source = root.resolve("Api.kt");
    Files.writeString(
        source,
        "package example\n"
            + "import external.BodyOnly\n"
            + "import external.ConstructorValue\n"
            + "import external.NestedValue\n"
            + "import external.PrivateOwnerValue\n"
            + "import external.PrivateValue\n"
            + "import external.ProtectedValue\n"
            + "import external.ReturnValue\n"
            + "class Api(val values: List<ConstructorValue>) {\n"
            + "  val nestedValues: Map<String, List<NestedValue?>>? = null\n"
            + "  protected val protectedValues: List<ProtectedValue>? = null\n"
            + "  fun values(): List<ReturnValue>? = null\n"
            + "  private val hiddenValues: List<PrivateValue>? = null\n"
            + "  val label: String = BodyOnly.label()\n"
            + "}\n"
            + "private class HiddenApi {\n"
            + "  val values: List<PrivateOwnerValue>? = null\n"
            + "}\n");

    ParsedPackageData data = parser.parseClasses(List.of(source));

    assertEquals(
        Set.of(
            "external.ConstructorValue",
            "external.NestedValue",
            "external.ProtectedValue",
            "external.ReturnValue"),
        data.exportedTypes);
    assertTrue(
        data.usedTypes.containsAll(
            Set.of("external.BodyOnly", "external.PrivateValue", "external.PrivateOwnerValue")));
  }

  @Test
  public void exportsSamePackageSignatureTypesWithoutExportingPrivateOrLocalTypes(
      @TempDir Path root) throws IOException {
    Path source = root.resolve("Api.kt");
    Files.writeString(
        source,
        "package example\n"
            + "class Api<T>(val value: ConstructorValue) : SuperOwner<SuperValue>() {\n"
            + "  val values: List<PropertyValue?>? = null\n"
            + "  fun values(): List<ReturnValue>? = null\n"
            + "  fun ownValue(): Nested.Value? = null\n"
            + "  fun parameter(): T? = null\n"
            + "  private val hiddenValues: List<PrivateValue>? = null\n"
            + "  class Nested { class Value }\n"
            + "}\n"
            + "object ApiObject : ObjectOwner<ObjectValue>()\n"
            + "private class HiddenApi : PrivateOwner<PrivateSuperValue>() {\n"
            + "  val values: List<PrivateOwnerValue>? = null\n"
            + "}\n");

    ParsedPackageData data = parser.parseClasses(List.of(source));

    assertEquals(
        Set.of(
            "example.ConstructorValue",
            "example.ObjectOwner",
            "example.ObjectValue",
            "example.PropertyValue",
            "example.ReturnValue",
            "example.SuperOwner",
            "example.SuperValue"),
        data.exportedTypes);
  }

  @Test
  public void privateExportingClassTest() throws IOException {
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("PrivateExportingClass.kt"));

    assertEquals(Set.of(), data.exportedTypes);
  }

  @Test
  public void anonymousObjectFunctionsKeepUsedTypesWithoutExportingMembers() throws IOException {
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("AnonymousObjectFunctions.kt"));

    assertTrue(data.usedTypes.contains("com.example.Receiver"));
    assertTrue(data.usedTypes.contains("com.example.Argument"));
    assertTrue(data.usedTypes.contains("com.example.Result"));
    assertTrue(data.usedTypes.contains("com.example.BodyDependency"));
    assertEquals(Set.of(), data.exportedTypes);
    assertEquals(
        Set.of("workspace.com.gazelle.kotlin.javaparser.generators.FunctionContainer"),
        data.declaredTypes);
    assertEquals(data.declaredTypes, data.perClassData.keySet());
  }

  @Test
  public void anonymousObjectPropertiesKeepUsedTypesWithoutExportingMembers() throws IOException {
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("AnonymousObjectProperties.kt"));

    assertTrue(data.usedTypes.contains("com.example.PropertyType"));
    assertTrue(data.usedTypes.contains("com.example.MutablePropertyType"));
    assertTrue(data.usedTypes.contains("com.example.DelegatedPropertyType"));
    assertEquals(Set.of(), data.exportedTypes);
    assertEquals(
        Set.of("workspace.com.gazelle.kotlin.javaparser.generators.PropertyContainer"),
        data.declaredTypes);
    assertEquals(data.declaredTypes, data.perClassData.keySet());
  }

  @Test
  public void internalSymbolsTest() throws IOException {
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("InternalSymbols.kt"));

    // Only top-level internal declarations are recorded, keyed as an importer records them (the
    // function/constant by package + simple name, not their `…Kt` JVM identity). Public, private,
    // protected, and nested-internal declarations are excluded.
    String pkg = "workspace.com.gazelle.kotlin.javaparser.generators";
    assertEquals(
        Set.of(
            pkg + ".InternalClass",
            pkg + ".InternalObject",
            pkg + ".internalFunction",
            pkg + ".INTERNAL_CONSTANT"),
        data.internalTypes);
  }

  @Test
  public void publicOverloadsPreserveAmbiguousInternalAccess(@TempDir Path root)
      throws IOException {
    Path publicSource = root.resolve("Public.kt");
    Files.writeString(
        publicSource,
        "package example\n"
            + "fun initialize(serviceName: String? = null) = initialize(serviceName, false)\n"
            + "public fun explicit(value: String) = value\n"
            + "fun String.extension() = this\n"
            + "class Container { fun internalOnly() = Unit }\n");
    Path internalSource = root.resolve("Internal.kt");
    Files.writeString(
        internalSource,
        "package example\n"
            + "internal fun initialize(serviceName: String?, useDefaults: Boolean) ="
            + " serviceName\n"
            + "internal fun explicit(value: String, enabled: Boolean) = value\n"
            + "internal fun Int.extension() = this\n"
            + "internal fun internalOnly() = Unit\n"
            + "internal fun privateOverload(value: String) = value\n"
            + "private fun privateOverload(value: Int) = value\n");

    for (List<Path> sources :
        List.of(List.of(publicSource, internalSource), List.of(internalSource, publicSource))) {
      ParsedPackageData data = parser.parseClasses(sources);

      assertEquals(
          Set.of(
              "example.initialize",
              "example.explicit",
              "example.extension",
              "example.internalOnly",
              "example.privateOverload"),
          data.internalTypes);
      assertEquals(
          Set.of("example.initialize", "example.explicit", "example.extension"),
          data.ambiguousInternalTypes);
      assertTrue(data.declaredTypes.contains("example.initialize"));
    }
  }

  @Test
  public void helloTest() throws IOException {
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("Hello.kt"));

    assertEquals(Set.of("workspace.com.gazelle.kotlin.javaparser.generators"), data.packages);
    assertEquals(
        Set.of(
            "com.gazelle.java.javaparser.generators.DeleteBookRequest",
            "com.gazelle.java.javaparser.generators.HelloProto",
            "com.google.common.primitives.Ints"),
        data.usedTypes);
    assertEquals(
        Set.of("workspace.com.gazelle.kotlin.javaparser.generators.Hello"), data.declaredTypes);
    assertEquals(Set.of(), data.usedPackagesWithoutSpecificTypes);
    assertEquals(Set.of(), data.exportedTypes);
    assertEquals(Set.of(), data.mainClasses);
    assertEquals(
        Set.of("workspace.com.gazelle.kotlin.javaparser.generators.Hello"),
        data.perClassData.keySet());
  }

  @Test
  public void constantTest() throws IOException {
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("Constant.kt"));

    assertEquals(
        Set.of("workspace.com.gazelle.kotlin.javaparser.generators.ConstantKt"),
        data.perClassData.keySet());
    assertEquals(
        Set.of("workspace.com.gazelle.kotlin.javaparser.generators.SOME_CONSTANT"),
        data.declaredTypes);
  }

  @Test
  public void testFqnExpressionsDetected() throws IOException {
    // `visitDotQualifiedExpression` doesn't reconstruct FQN class references.
    // FQN constructor calls (`com.example.Foo()`) and FQN static calls
    // (`com.example.Foo.method()`) bypass imports entirely and are invisible.
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("FullyQualifieds.kt"));

    // FQN constructor call: workspace.com.gazelle.java.javaparser.generators.DeleteBookRequest()
    assertTrue(
        data.usedTypes.contains(
            "workspace.com.gazelle.java.javaparser.generators.DeleteBookRequest"),
        "Should detect FQN constructor call. Found: " + data.usedTypes);

    // FQN class reference: workspace.com.gazelle.java.javaparser.utils.Printer.print()
    assertTrue(
        data.usedTypes.contains("workspace.com.gazelle.java.javaparser.utils.Printer"),
        "Should detect FQN class in static method call. Found: " + data.usedTypes);

    // FQN class reference: workspace.com.gazelle.java.javaparser.factories.Factory.create()
    assertTrue(
        data.usedTypes.contains("workspace.com.gazelle.java.javaparser.factories.Factory"),
        "Should detect FQN class in static method call. Found: " + data.usedTypes);

    // FQN constructor call: java.util.ArrayList<String>()
    assertTrue(
        data.usedTypes.contains("java.util.ArrayList"),
        "Should detect FQN constructor call for ArrayList. Found: " + data.usedTypes);
  }

  @Test
  public void testCallChainWithClassLikeSelectorNotTreatedAsFqn() throws IOException {
    // A Kotlin call chain like `Value.foo(1).Bar()` has a receiver whose text
    // contains a `.` but is not a fully-qualified identifier (it has parens).
    // The class-like final selector must not cause the chain to be recorded as a
    // fully-qualified class reference.
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("CallChainReceivers.kt"));

    assertTrue(
        data.usedTypes.contains("okio.Buffer"),
        "Should detect a constructor call through a single-segment package. Found: "
            + data.usedTypes);

    assertFalse(
        data.usedTypes.contains("Value.foo(1).Bar"),
        "Call-chain receivers with parens must not be treated as FQN class references. Found: "
            + data.usedTypes);
    assertFalse(
        data.usedTypes.contains("localReceiver.Buffer"),
        "Should not treat a local value receiver as a package. Found: " + data.usedTypes);
    assertFalse(
        data.usedTypes.contains("parameterReceiver.Buffer"),
        "Should not treat a parameter receiver as a package. Found: " + data.usedTypes);
    assertFalse(
        data.usedTypes.contains("it.Buffer"),
        "Should not treat an implicit lambda parameter as a package. Found: " + data.usedTypes);
  }

  @Test
  public void testFullyQualifiedTopLevelFunctionDetected() throws IOException {
    ParsedPackageData data =
        parser.parseClasses(getPathsWithNames("FullyQualifiedTopLevelFunctions.kt"));

    assertTrue(
        data.usedTypes.contains("com.example.helpers.doThing"),
        "Should record the importable top-level function symbol. Found: " + data.usedTypes);
    assertTrue(
        data.usedTypes.contains("com.example.Helper"),
        "Should keep detecting a fully-qualified class receiver. Found: " + data.usedTypes);
    assertFalse(
        data.usedTypes.contains("com.example.Helper.doThing"),
        "Should not misclassify a static class call as a top-level function. Found: "
            + data.usedTypes);
    assertFalse(
        data.usedTypes.contains("valueReceiver.helpers.doThing"),
        "Should not misclassify a value receiver as a package. Found: " + data.usedTypes);
    assertFalse(
        data.usedTypes.contains("lineItems.discountList.map"),
        "Should not misclassify an undeclared member chain as a package. Found: " + data.usedTypes);
    assertFalse(
        data.usedTypes.contains("javaClass.classLoader.getResourceAsStream"),
        "Should not misclassify a javaClass member chain as a package. Found: " + data.usedTypes);
    assertFalse(
        data.usedTypes.contains("builder.data.build"),
        "Should not misclassify a builder chain as a package. Found: " + data.usedTypes);
    assertFalse(
        data.usedTypes.contains("data.items.map"),
        "Should not misclassify a data chain as a package. Found: " + data.usedTypes);
  }

  @Test
  public void testGenericTypeParametersAreNotClassDependencies() throws IOException {
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("GenericTypeParameters.kt"));

    for (String name :
        List.of(
            "TProto",
            "TResult",
            "TItem",
            "TReceiver",
            "TLocal",
            "TPrivate",
            "TReified",
            "TOuter",
            "TInner")) {
      String qualifiedName = "com.example.generics." + name;
      assertFalse(data.usedTypes.contains(qualifiedName), "Type parameter used as class: " + name);
      assertFalse(
          data.exportedTypes.contains(qualifiedName), "Type parameter exported as class: " + name);
    }
    assertFalse(data.exportedTypes.contains("com.external.Result"));
    assertTrue(data.usedTypes.contains("com.squareup.wire.Message"));
    assertTrue(data.usedTypes.contains("com.example.generics.ExternalBound"));
    assertTrue(data.usedTypes.contains("com.example.generics.ExternalReceiver"));
    assertTrue(data.usedTypes.contains("com.example.generics.NestedBound"));
  }

  @Test
  public void testTypeParameterNamesRemainClassDependenciesOutsideTheirScope() throws IOException {
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("TypeParameterScopeExit.kt"));

    assertTrue(data.usedTypes.contains("com.example.generics.TScoped"));
    assertTrue(data.exportedTypes.contains("com.external.TExported"));
  }

  @Test
  public void testFqnTypePositionsDetected() throws IOException {
    // `tryGetFullyQualifiedName` calls `KtUserType.getReferencedName()` which returns
    // only the last segment (e.g. "InputData"), never the full "com.example.types.InputData".
    // The qualifier chain was never walked, so FQN types in all type positions are invisible.
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("FqnTypePositions.kt"));

    // FQN function parameter type
    assertTrue(
        data.usedTypes.contains("com.example.types.InputData"),
        "Should detect FQN parameter type. Found: " + data.usedTypes);

    // FQN function return type
    assertTrue(
        data.usedTypes.contains("com.example.types.OutputData"),
        "Should detect FQN return type. Found: " + data.usedTypes);

    // FQN property type
    assertTrue(
        data.usedTypes.contains("com.example.config.AppConfig"),
        "Should detect FQN property type. Found: " + data.usedTypes);

    // FQN in is-check
    assertTrue(
        data.usedTypes.contains("com.example.types.Marker"),
        "Should detect FQN in is-check. Found: " + data.usedTypes);

    // FQN in as-cast
    assertTrue(
        data.usedTypes.contains("com.example.types.Castable"),
        "Should detect FQN in as-cast. Found: " + data.usedTypes);
  }

  @Test
  public void testFqnAnnotationsDetected() throws IOException {
    // FQN annotations (`@com.example.MyAnnotation`) bypassed import handling entirely.
    // In Kotlin PSI, annotation types are KtUserType nodes with qualifier chains,
    // but no annotation-specific handling routes them through FQN detection.
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("FqnAnnotations.kt"));

    assertTrue(
        data.usedTypes.contains("com.example.annotations.ClassAnnotation"),
        "Should detect FQN class annotation. Found: " + data.usedTypes);

    assertTrue(
        data.usedTypes.contains("com.example.annotations.FieldAnnotation"),
        "Should detect FQN field annotation. Found: " + data.usedTypes);

    assertTrue(
        data.usedTypes.contains("com.example.annotations.MethodAnnotation"),
        "Should detect FQN method annotation. Found: " + data.usedTypes);
  }

  @Test
  public void testSamePackageInAllTypePositions() throws IOException {
    // Mirrors ClasspathParserTest.testSamePackageAllTypePositions: same-package
    // class names used as supertype, field type, parameter type, return type,
    // is-check, and as-cast should all flow through the resolver and end up in
    // usedTypes with the file's package prefixed. Built-in names like Boolean
    // and Any must not be added (kotlin.* skip list).
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("SamePackageAllPositions.kt"));

    assertEquals(
        Set.of(
            "workspace.com.gazelle.kotlin.javaparser.generators.SomeSuperType",
            "workspace.com.gazelle.kotlin.javaparser.generators.SomeFieldType",
            "workspace.com.gazelle.kotlin.javaparser.generators.SomeParamType",
            "workspace.com.gazelle.kotlin.javaparser.generators.SomeReturnType",
            "workspace.com.gazelle.kotlin.javaparser.generators.SomeMarker",
            "workspace.com.gazelle.kotlin.javaparser.generators.SomeCastTarget"),
        data.usedTypes);
  }

  @Test
  public void testBareClassMethodReceiver() throws IOException {
    // `KtParser` relied entirely on imports for `usedTypes`. A same-package class
    // used as a bare method receiver (`SamePackageHelper.create()`) has no import,
    // and `visitSimpleNameExpression` never adds unresolved class names to `usedTypes`.
    // This matters for split packages where the class is in a different Bazel target.
    // `ClasspathParser` handles this via `checkFullyQualifiedType`'s same-package fallback.
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("BareClassMethodReceiver.kt"));

    assertTrue(
        data.usedTypes.contains(
            "workspace.com.gazelle.kotlin.javaparser.generators.SamePackageHelper"),
        "Should detect same-package bare class method receiver. Found: " + data.usedTypes);
  }

  @Test
  public void testBareSamePackageConstructorCall() throws IOException {
    // A constructor call whose type is inferred never reaches visitTypeReference, so a
    // same-package class in a split package needs the same fallback as a bare receiver.
    ParsedPackageData data =
        parser.parseClasses(getPathsWithNames("SamePackageConstructorCall.kt"));
    String pkg = "workspace.com.gazelle.kotlin.javaparser.generators.";

    assertTrue(
        data.usedTypes.contains(pkg + "SamePackageConstructed"),
        "Should detect bare constructor call. Found: " + data.usedTypes);
    assertTrue(
        data.usedTypes.contains(pkg + "SamePackageChained"),
        "Should detect constructor call used as a receiver. Found: " + data.usedTypes);
    assertFalse(
        data.usedTypes.contains(pkg + "IllegalStateException"),
        "Should not treat well-known Kotlin types as same-package. Found: " + data.usedTypes);
    assertFalse(
        data.usedTypes.contains(pkg + "CapitalisedSelector"),
        "Should not treat a qualified call's selector as same-package. Found: " + data.usedTypes);
  }

  @Test
  public void staticImportsTest() throws IOException {
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("StaticImports.kt"));

    // Function and constant imports (no class-name segment) are recorded as used types in addition
    // to their package, so a symbol from a split package can be resolved at class granularity. The
    // package is retained below as the fallback for wholly-owned packages.
    assertEquals(
        Set.of(
            "com.gazelle.java.javaparser.ClasspathParser",
            "com.gazelle.kotlin.constantpackage.CONSTANT",
            "com.gazelle.kotlin.constantpackage2.FOO",
            "com.gazelle.kotlin.functionpackage.someFunction"),
        data.usedTypes);
    assertEquals(
        Set.of(
            "com.gazelle.kotlin.constantpackage",
            "com.gazelle.kotlin.constantpackage2",
            "com.gazelle.kotlin.functionpackage"),
        data.usedPackagesWithoutSpecificTypes);
  }

  @Test
  public void wildcardsTest() throws IOException {
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("Wildcards.kt"));

    assertEquals(Set.of("org.junit.jupiter.api"), data.usedPackagesWithoutSpecificTypes);
    assertEquals(Set.of("org.junit.jupiter.api.Assertions"), data.usedTypes);
  }

  @Test
  public void detectsInlineFunction() throws IOException {
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("InlineFunction.kt"));

    // Verify inline function dependencies are in exported types
    assertNotNull(data.exportedTypes, "exportedTypes should not be null");
    assertTrue(
        data.exportedTypes.contains("com.example.Helper"),
        "Should detect Helper dependency from inline function: " + data.exportedTypes);
    assertTrue(
        data.exportedTypes.contains("com.google.gson.Gson"),
        "Should detect Gson dependency from inline function: " + data.exportedTypes);
  }

  @Test
  public void detectsMultipleInlineFunctions() throws IOException {
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("MultipleInlines.kt"));

    assertNotNull(data.exportedTypes, "exportedTypes should not be null");

    // Should detect all three inline functions' dependencies
    assertTrue(
        data.exportedTypes.contains("com.example.utils.StringUtils"),
        "Should detect StringUtils from inline functions: " + data.exportedTypes);
    assertTrue(
        data.exportedTypes.contains("java.util.ArrayList"),
        "Should detect ArrayList from inline functions: " + data.exportedTypes);
  }

  @Test
  public void detectsGsonAndArrayListInInlineFunction() throws IOException {
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("InlineWithGson.kt"));

    assertNotNull(data.exportedTypes, "exportedTypes should not be null");

    // Should detect the processData inline function's dependencies
    assertTrue(
        data.exportedTypes.contains("com.google.gson.Gson"),
        "Should detect Gson from inline function: " + data.exportedTypes);
    assertTrue(
        data.exportedTypes.contains("java.util.ArrayList"),
        "Should detect ArrayList from inline function: " + data.exportedTypes);
  }

  @Test
  public void nestedImportsAliasesAndJvmDefaults() throws IOException {
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("ImportAliases.kt"));

    assertTrue(
        data.usedTypes.containsAll(
            Set.of(
                "com.example.api.Outer",
                "com.example.api.Outer.SignRequest",
                "com.example.alias.Outer",
                "com.example.alias.Outer.Nested",
                "com.example.deep.Outer",
                "com.example.deep.Outer.Middle.Deep")));
    assertTrue(
        data.exportedTypes.containsAll(
            Set.of(
                "com.example.api.Outer.SignRequest",
                "com.example.alias.Outer",
                "com.example.deep.Outer.Middle.Deep")));
    assertFalse(
        data.usedTypes.stream()
            .anyMatch(
                type ->
                    type.startsWith("proto.")
                        || type.startsWith("Namespace.")
                        || type.endsWith(".SignRequest") && type.startsWith("workspace.")));

    String samePackage = "workspace.com.gazelle.kotlin.javaparser.generators.";
    for (String defaultType :
        Set.of("Class", "Math", "Suppress", "System", "Thread", "Throws", "Void")) {
      assertFalse(data.usedTypes.contains(samePackage + defaultType));
      assertFalse(data.exportedTypes.contains(samePackage + defaultType));
    }
  }

  @Test
  public void ownCapitalizedPackageNamespaceIsNotAType() throws IOException {
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("OwnPackageNamespace.kt"));
    String ownPackage =
        "workspace.com.gazelle.kotlin.javaparser.generators.queryengines.ExampleQueries";

    assertTrue(data.packages.contains(ownPackage));
    assertFalse(data.usedTypes.contains(ownPackage));
    assertFalse(data.exportedTypes.contains(ownPackage));
  }

  @Test
  public void defaultAnnotationTypesAreNotSamePackageDependencies() throws IOException {
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("DefaultAnnotations.kt"));

    assertEquals(
        Set.of(), data.usedTypes, "Default annotations must not resolve to the local package");
    assertEquals(Set.of(), data.exportedTypes);
    assertEquals(
        Set.of("workspace.com.gazelle.kotlin.javaparser.generators.LocalAnnotation"),
        data.declaredTypes);
  }

  private List<Path> getPathsWithNames(String... names) throws IOException {
    Set<String> namesSet = Set.of(names);
    return Files.walk(directory)
        .filter(file -> namesSet.contains(file.getFileName().toString()))
        .collect(Collectors.toUnmodifiableList());
  }

  @Test
  public void detectsSimpleExtensionFunctions() throws IOException {
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("SimpleExtensions.kt"));

    // Extension function dependencies should be in exported types
    assertTrue(
        data.exportedTypes.contains("com.example.Helper"),
        "Should detect Helper from extension function: " + data.exportedTypes);
    assertTrue(
        data.exportedTypes.contains("com.google.gson.Gson"),
        "Should detect Gson from extension function: " + data.exportedTypes);
    assertTrue(
        data.exportedTypes.contains("com.google.gson.JsonArray"),
        "Should detect JsonArray from extension function: " + data.exportedTypes);
    assertTrue(
        data.declaredTypes.contains(
            "workspace.com.gazelle.kotlin.javaparser.generators.parseAsJson"),
        "Should declare parseAsJson: " + data.declaredTypes);
    assertTrue(
        data.declaredTypes.contains(
            "workspace.com.gazelle.kotlin.javaparser.generators.parseAsJsonArray"),
        "Should declare parseAsJsonArray: " + data.declaredTypes);
    assertTrue(
        data.declaredTypes.contains(
            "workspace.com.gazelle.kotlin.javaparser.generators.processWithHelper"),
        "Should declare processWithHelper: " + data.declaredTypes);
    assertTrue(
        data.declaredTypes.contains(
            "workspace.com.gazelle.kotlin.javaparser.generators.regularFunction"),
        "Should declare regularFunction: " + data.declaredTypes);
  }

  @Test
  public void detectsExtensionOperators() throws IOException {
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("ExtensionOperators.kt"));

    // Extension operator dependencies should be in exported types
    assertTrue(
        data.exportedTypes.contains("com.example.MathUtils"),
        "Should detect MathUtils from extension operator: " + data.exportedTypes);
    assertTrue(
        data.exportedTypes.contains("com.google.gson.JsonArray"),
        "Should detect JsonArray from extension operator: " + data.exportedTypes);
    assertTrue(
        data.exportedTypes.contains("com.google.gson.JsonObject"),
        "Should detect JsonObject from extension operator: " + data.exportedTypes);
  }

  @Test
  public void testAstEnhancementsAreActive() throws IOException {
    // This test verifies that our AST-based enhancements are active and working
    // by checking that the enhanced visitor methods are being called

    // Test with inline functions - dependencies should be in exportedTypes
    ParsedPackageData inlineData = parser.parseClasses(getPathsWithNames("InlineWithGson.kt"));
    assertTrue(
        inlineData.exportedTypes.contains("com.google.gson.Gson"),
        "Should detect Gson in exportedTypes: " + inlineData.exportedTypes);
    assertTrue(
        inlineData.exportedTypes.contains("java.util.ArrayList"),
        "Should detect ArrayList in exportedTypes: " + inlineData.exportedTypes);

    // Test with extension functions - dependencies should be in exportedTypes
    ParsedPackageData extensionData = parser.parseClasses(getPathsWithNames("SimpleExtensions.kt"));
    assertTrue(
        extensionData.exportedTypes.contains("com.example.Helper"),
        "Should detect Helper in exportedTypes: " + extensionData.exportedTypes);
    assertTrue(
        extensionData.exportedTypes.contains("com.google.gson.Gson"),
        "Should detect Gson in exportedTypes: " + extensionData.exportedTypes);
    assertTrue(
        extensionData.exportedTypes.contains("com.google.gson.JsonArray"),
        "Should detect JsonArray in exportedTypes: " + extensionData.exportedTypes);

    // Test with extension operators - dependencies should be in exportedTypes
    ParsedPackageData operatorData =
        parser.parseClasses(getPathsWithNames("ExtensionOperators.kt"));
    assertTrue(
        operatorData.exportedTypes.contains("com.example.MathUtils"),
        "Should detect MathUtils in exportedTypes: " + operatorData.exportedTypes);
    assertTrue(
        operatorData.exportedTypes.contains("com.google.gson.JsonArray"),
        "Should detect JsonArray in exportedTypes: " + operatorData.exportedTypes);
    assertTrue(
        operatorData.exportedTypes.contains("com.google.gson.JsonObject"),
        "Should detect JsonObject in exportedTypes: " + operatorData.exportedTypes);
  }

  @Test
  public void detectsDestructuringWithCustomComponentFunctions() throws IOException {
    ParsedPackageData data = parser.parseClasses(getPathsWithNames("DestructuringWithDeps.kt"));

    assertNotNull(data.exportedTypes, "exportedTypes should not be null");

    // Log what we found for debugging
    logger.info("=== Destructuring Detection Test ===");
    logger.info("Exported types found: " + data.exportedTypes);

    // Should detect dependencies from componentN() functions in exportedTypes
    assertTrue(
        data.exportedTypes.contains("com.google.gson.Gson")
            || data.exportedTypes.contains("com.google.code.gson.Gson"),
        "Should detect Gson dependency from component1() function. Found: " + data.exportedTypes);

    assertTrue(
        data.exportedTypes.contains("com.google.common.base.Strings"),
        "Should detect Guava Strings dependency from component2() function. Found: "
            + data.exportedTypes);

    // Verify that we have at least some exported types from componentN() functions
    assertTrue(
        data.exportedTypes.size() > 0,
        "Should have detected some exported types from componentN() functions");

    logger.info("Destructuring detection working correctly!");
  }

  @Test
  public void detectsInternalDeclarationsAtAnyNestingDepth(@TempDir Path root) throws IOException {
    assertTrue(
        parseKotlin(
                root.resolve("primary"),
                "package example\npublic class Foo internal constructor(val x: Int)")
            .hasInternalDeclarations,
        "Expected internal primary constructor to set hasInternalDeclarations");
    assertTrue(
        parseKotlin(
                root.resolve("secondary"),
                "package example\npublic class Foo { internal constructor(x: Int) {} }")
            .hasInternalDeclarations,
        "Expected internal secondary constructor to set hasInternalDeclarations");
    assertTrue(
        parseKotlin(
                root.resolve("method"),
                "package example\npublic class Foo { internal fun helper() {} }")
            .hasInternalDeclarations,
        "Expected internal method to set hasInternalDeclarations");
    assertTrue(
        parseKotlin(
                root.resolve("objectProp"),
                "package example\npublic object Foo { internal val value: Int = 1 }")
            .hasInternalDeclarations,
        "Expected internal property on object to set hasInternalDeclarations");
    assertTrue(
        parseKotlin(
                root.resolve("setter"),
                "package example\npublic class Foo { var value: Int = 0\n  internal set }")
            .hasInternalDeclarations,
        "Expected internal property setter to set hasInternalDeclarations");
    assertTrue(
        parseKotlin(
                root.resolve("nested"),
                "package example\npublic class Foo { internal class Nested }")
            .hasInternalDeclarations,
        "Expected nested internal class to set hasInternalDeclarations");
    assertTrue(
        parseKotlin(root.resolve("topLevel"), "package example\ninternal class TopLevelInternal")
            .hasInternalDeclarations,
        "Expected top-level internal class to set hasInternalDeclarations");
    assertFalse(
        parseKotlin(
                root.resolve("publicOnly"),
                "package example\n"
                    + "public open class Foo(public val a: Int, private val b: Int) {\n"
                    + "  protected fun helper() {}\n"
                    + "  private class Hidden\n"
                    + "}")
            .hasInternalDeclarations,
        "Expected package with only public, private, and protected declarations to have"
            + " hasInternalDeclarations=false");
  }
}
