package com.github.bazel_contrib.contrib_rules_jvm.javaparser.generators;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertTrue;

import java.io.IOException;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.List;
import java.util.Map;
import java.util.Set;
import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.io.TempDir;

/** Unit tests for Kotlin parser scoping, imports, mains, annotations, and export accuracy. */
public class KtParserAccuracyTest {
  private KtParser parser;

  @BeforeEach
  public void setUp() {
    parser = new KtParser();
  }

  @AfterEach
  public void tearDown() {
    parser.close();
  }

  private ParsedPackageData parseKotlin(Path root, String source) throws IOException {
    Files.createDirectories(root);
    Path file = root.resolve("Example.kt");
    Files.writeString(file, source);
    return parser.parseClasses(List.of(file));
  }

  @Test
  public void defaultImportShadowedBySameBatchDeclarationResolvesToSamePackage(@TempDir Path root)
      throws IOException {
    Path resultFile = root.resolve("Result.kt");
    Path echoFile = root.resolve("Echo.kt");
    Files.writeString(resultFile, "package p\nclass Result(val ok: Boolean)\n");
    Files.writeString(echoFile, "package p\nfun echo(r: Result): Result = r\n");

    ParsedPackageData sameBatch = parser.parseClasses(List.of(resultFile, echoFile));
    assertTrue(
        sameBatch.usedTypes.contains("p.Result"),
        "Expected same-batch p.Result in usedTypes: " + sameBatch.usedTypes);
    assertTrue(
        sameBatch.exportedTypes.contains("p.Result"),
        "Expected same-batch p.Result in exportedTypes: " + sameBatch.exportedTypes);
  }

  @Test
  public void privateTopLevelTypeDoesNotShadowDefaultImportInOtherFiles(@TempDir Path root)
      throws IOException {
    Path privateResultFile = root.resolve("PrivateResult.kt");
    Path consumerFile = root.resolve("Consumer.kt");
    Files.writeString(
        privateResultFile,
        "package p\n"
            + "private class Result(val ok: Boolean)\n"
            + "private fun own(): Result = Result(true)\n");
    Files.writeString(
        consumerFile, "package p\nfun consume(r: Result<String>): Result<String> = r\n");

    ParsedPackageData data = parser.parseClasses(List.of(privateResultFile, consumerFile));
    assertFalse(
        data.usedTypes.contains("p.Result"),
        "Private top-level Result must not shadow kotlin.Result in other files: " + data.usedTypes);
    assertFalse(
        data.exportedTypes.contains("p.Result"),
        "Private top-level Result must not leak into exportedTypes from other files: "
            + data.exportedTypes);
  }

  @Test
  public void explicitImportOutranksFileLevelDeclarationWhileInnerScopeShadows(@TempDir Path root)
      throws IOException {
    ParsedPackageData data =
        parseKotlin(
            root,
            "package p\n"
                + "import other.Foo\n"
                + "import other.Bar\n"
                + "class Foo\n"
                + "class Outer {\n"
                + "  class Bar\n"
                + "  fun innerUse(): Bar = Bar()\n"
                + "}\n"
                + "fun topUse(x: Foo): Foo = x\n");

    assertTrue(
        data.usedTypes.contains("other.Foo") && data.exportedTypes.contains("other.Foo"),
        "Explicit import should win over file-level class Foo");
    assertFalse(
        data.usedTypes.contains("p.Foo"),
        "File-level Foo should not shadow explicit import other.Foo: " + data.usedTypes);
    assertFalse(
        data.exportedTypes.contains("other.Bar"),
        "Inner nested class Bar must still shadow explicit import other.Bar in exportedTypes: "
            + data.exportedTypes);
  }

  @Test
  public void nestedJvmStaticMainUsesJvmBinaryNames(@TempDir Path root) throws IOException {
    ParsedPackageData data =
        parseKotlin(
            root,
            "package p\n"
                + "class Outer {\n"
                + "  object Runner {\n"
                + "    @JvmStatic fun main(args: Array<String>) {}\n"
                + "  }\n"
                + "  class Inner {\n"
                + "    companion object {\n"
                + "      @JvmStatic fun main(args: Array<String>) {}\n"
                + "    }\n"
                + "  }\n"
                + "}\n");

    assertEquals(Set.of("Outer$Runner", "Outer$Inner"), data.mainClasses);
  }

  @Test
  public void qualifiedTopLevelFunctionCallsAcrossDifferentPackageRoots(@TempDir Path root)
      throws IOException {
    Path vendorFile = root.resolve("Vendor.kt");
    Path callerFile = root.resolve("Caller.kt");
    Files.writeString(vendorFile, "package vendor\nfun configure() {}\n");
    Files.writeString(
        callerFile,
        "package org.example.app\n"
            + "fun run(builder: Any, lineItems: Any) {\n"
            + "  com.vendor.tools.configure()\n"
            + "  vendor.configure()\n"
            + "  builder.data.build()\n"
            + "  lineItems.discountList()\n"
            + "}\n");

    ParsedPackageData data = parser.parseClasses(List.of(vendorFile, callerFile));
    assertTrue(
        data.usedTypes.containsAll(Set.of("com.vendor.tools.configure", "vendor.configure")),
        "Expected cross-root and single-segment package function calls: " + data.usedTypes);
    assertFalse(
        data.usedTypes.contains("builder.data.build"),
        "Value chain must not be treated as a package call: " + data.usedTypes);
    assertFalse(
        data.usedTypes.contains("lineItems.discountList"),
        "CamelCase receiver must not be treated as a package call: " + data.usedTypes);
  }

  @Test
  public void lexicalValueShadowingScopesDotReceiversAndBareCalls(@TempDir Path root)
      throws IOException {
    ParsedPackageData data =
        parseKotlin(
            root,
            "package p\n"
                + "fun shadowed(com: Any, Factory: () -> Unit) {\n"
                + "  val Handler = {}\n"
                + "  Handler()\n"
                + "  Factory()\n"
                + "  com.vendor.tools.configure()\n"
                + "}\n"
                + "fun unshadowed() {\n"
                + "  Handler()\n"
                + "  UnboundType()\n"
                + "  com.vendor.tools.other()\n"
                + "}\n");

    assertFalse(
        data.usedTypes.contains("p.Factory"),
        "Parameter Factory should shadow bare Factory() call: " + data.usedTypes);
    assertFalse(
        data.usedTypes.contains("com.vendor.tools.configure"),
        "Parameter com should shadow com.vendor.tools.configure() in shadowed(): "
            + data.usedTypes);
    assertTrue(
        data.usedTypes.containsAll(Set.of("p.Handler", "p.UnboundType", "com.vendor.tools.other")),
        "Unshadowed calls should still resolve in sibling function: " + data.usedTypes);
  }

  @Test
  public void lexicalValueShadowingSuppressesEnclosingPropertyAndLocalReceivers(@TempDir Path root)
      throws IOException {
    ParsedPackageData data =
        parseKotlin(
            root,
            "package p\n"
                + "fun String.ExtHandler() {}\n"
                + "class Holder(val helper: Any) {\n"
                + "  fun run() {\n"
                + "    val Handler = {}\n"
                + "    Handler()\n"
                + "    ExtHandler()\n"
                + "    helper.work()\n"
                + "  }\n"
                + "}\n");
    assertFalse(
        data.usedTypes.contains("p.Handler"),
        "Local val Handler must shadow Handler() call: " + data.usedTypes);
    assertTrue(
        data.usedTypes.contains("p.ExtHandler"),
        "Extension function must not shadow bare ExtHandler() constructor call: " + data.usedTypes);
    assertFalse(
        data.usedTypes.contains("helper.work"),
        "Enclosing property helper must shadow helper.work(): " + data.usedTypes);
  }

  @Test
  public void primaryConstructorDefaultValueSeesEarlierParamsOnlyAndNotInMemberFunctions(
      @TempDir Path root) throws IOException {
    ParsedPackageData data =
        parseKotlin(
            root,
            "package p\n"
                + "class Example(\n"
                + "  com: Any,\n"
                + "  first: Unit = com.tools.configure(),\n"
                + "  second: Unit = org.tools.later(),\n"
                + "  org: Any = Unit,\n"
                + ") {\n"
                + "  fun member() {\n"
                + "    com.tools.fromMember()\n"
                + "  }\n"
                + "}\n");

    assertFalse(
        data.usedTypes.contains("com.tools.configure"),
        "Earlier primary-constructor param com must shadow com.tools.configure() in default value: "
            + data.usedTypes);
    assertTrue(
        data.usedTypes.contains("org.tools.later"),
        "Later primary-constructor param org must not shadow earlier default value: "
            + data.usedTypes);
    assertTrue(
        data.usedTypes.contains("com.tools.fromMember"),
        "Non-property primary-constructor param com must not shadow member function body: "
            + data.usedTypes);
  }

  @Test
  public void primaryConstructorDefaultValueExcludesBodyPropertiesButKeepsCompanionScope(
      @TempDir Path root) throws IOException {
    ParsedPackageData data =
        parseKotlin(
            root,
            "package p\n"
                + "class Example(\n"
                + "  first: Unit = com.tools.setup(),\n"
                + "  second: Unit = net.tools.fromCompanion(),\n"
                + ") {\n"
                + "  val com: Any = Unit\n"
                + "  fun member() {\n"
                + "    com.tools.inBody()\n"
                + "  }\n"
                + "  companion object {\n"
                + "    val net: Any = Unit\n"
                + "  }\n"
                + "}\n");

    assertTrue(
        data.usedTypes.contains("com.tools.setup"),
        "Class-body property com must not shadow primary-constructor default value: "
            + data.usedTypes);
    assertFalse(
        data.usedTypes.contains("net.tools.fromCompanion"),
        "Companion-object property net must still shadow primary-constructor default value: "
            + data.usedTypes);
    assertFalse(
        data.usedTypes.contains("com.tools.inBody"),
        "Class-body property com must still shadow member function body: " + data.usedTypes);
  }

  @Test
  public void fileJvmNameParsedFromPsiSupportsPositionalNamedAndGroupedForms(@TempDir Path root)
      throws IOException {
    assertFileMainClass(
        root.resolve("positional"),
        "@file:JvmName(\"CustomFacade\")\npackage p\nfun main() {}\n",
        "CustomFacade");
    assertFileMainClass(
        root.resolve("named"),
        "@file:JvmName(name = \"NamedFacade\")\npackage p\nfun main() {}\n",
        "NamedFacade");
    assertFileMainClass(
        root.resolve("fqn"),
        "@file:kotlin.jvm.JvmName(name = \"FqFacade\")\npackage p\nfun main() {}\n",
        "FqFacade");
    assertFileMainClass(
        root.resolve("grouped"),
        "@file:[JvmName(\"GroupedFacade\")]\npackage p\nfun main() {}\n",
        "GroupedFacade");
    assertFileMainClass(
        root.resolve("commented"),
        "// @file:JvmName(\"FakeFacade\")\npackage p\nfun main() {}\n",
        "ExampleKt");
  }

  private void assertFileMainClass(Path dir, String source, String expectedMain)
      throws IOException {
    ParsedPackageData data = parseKotlin(dir, source);
    assertEquals(Set.of(expectedMain), data.mainClasses);
  }

  @Test
  public void propertyUseSiteTargetAndAccessorAnnotationsRouteToJvmMethods(@TempDir Path root)
      throws IOException {
    ParsedPackageData data =
        parseKotlin(
            root,
            "package p\n"
                + "import ann.AnnA\n"
                + "import ann.AnnB\n"
                + "import ann.AnnC\n"
                + "import ann.AnnD\n"
                + "import ann.AnnE\n"
                + "import ann.AnnF\n"
                + "class Bean(@param:AnnA @get:AnnB val ctorProp: Int, @param:AnnC rawParam: Int)"
                + " {\n"
                + "  @get:AnnA @set:AnnB var count: Int = 0\n"
                + "  @get:[AnnA AnnB] @setparam:AnnC var isReady: Boolean = false\n"
                + "  @AnnD val plainField: Int = 1\n"
                + "  var explicit: Int = 0\n"
                + "    @AnnE get() = field\n"
                + "    @AnnF set(value) { field = value }\n"
                + "}\n");

    PerClassData bean = data.perClassData.get("p.Bean");
    assertNotNull(bean, "Expected perClassData for p.Bean");

    Map<String, Set<String>> expectedMethodAnnotations =
        Map.of(
            "<init>", Set.of("ann.AnnA", "ann.AnnC"),
            "getCtorProp", Set.of("ann.AnnB"),
            "getCount", Set.of("ann.AnnA"),
            "setCount", Set.of("ann.AnnB"),
            "isReady", Set.of("ann.AnnA", "ann.AnnB"),
            "setReady", Set.of("ann.AnnC"),
            "getExplicit", Set.of("ann.AnnE"),
            "setExplicit", Set.of("ann.AnnF"));
    assertEquals(expectedMethodAnnotations, bean.perMethodAnnotations);
    assertEquals(Map.of("plainField", Set.of("ann.AnnD")), bean.perFieldAnnotations);
  }

  @Test
  public void localAndAnonymousClassMembersAreNotExported(@TempDir Path root) throws IOException {
    ParsedPackageData data =
        parseKotlin(
            root,
            "package p\n"
                + "import ext.PublicDep\n"
                + "import ext.LocalCtorDep\n"
                + "import ext.LocalInnerCtorDep\n"
                + "import ext.LocalPropDep\n"
                + "import ext.LocalRetDep\n"
                + "import ext.AnonPropDep\n"
                + "import ext.AnonParamDep\n"
                + "import ext.AnonRetDep\n"
                + "class PublicApi(val pub: PublicDep) {\n"
                + "  fun work() {\n"
                + "    class Local(val ctorProp: LocalCtorDep) {\n"
                + "      inner class Inner(param: LocalInnerCtorDep)\n"
                + "      val memberProp: LocalPropDep = TODO()\n"
                + "      fun helper(): LocalRetDep = TODO()\n"
                + "    }\n"
                + "    val anon = object {\n"
                + "      val anonProp: AnonPropDep = TODO()\n"
                + "      fun helper(param: AnonParamDep): AnonRetDep = TODO()\n"
                + "    }\n"
                + "  }\n"
                + "}\n");

    assertTrue(
        data.exportedTypes.contains("ext.PublicDep"),
        "Public class primary-constructor property should still be exported: "
            + data.exportedTypes);
    for (String localDep :
        List.of(
            "ext.LocalCtorDep",
            "ext.LocalInnerCtorDep",
            "ext.LocalPropDep",
            "ext.LocalRetDep",
            "ext.AnonPropDep",
            "ext.AnonParamDep",
            "ext.AnonRetDep")) {
      assertTrue(
          data.usedTypes.contains(localDep),
          "Expected " + localDep + " in usedTypes: " + data.usedTypes);
      assertFalse(
          data.exportedTypes.contains(localDep),
          "Local/anonymous member type "
              + localDep
              + " must not leak into exportedTypes: "
              + data.exportedTypes);
    }
  }
}
