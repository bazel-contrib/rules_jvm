package com.github.bazel_contrib.contrib_rules_jvm.junit5;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertTrue;
import static org.junit.jupiter.api.Assertions.fail;
import static org.junit.platform.engine.discovery.DiscoverySelectors.selectClass;
import static org.junit.platform.launcher.LauncherConstants.STDERR_REPORT_ENTRY_KEY;
import static org.junit.platform.launcher.LauncherConstants.STDOUT_REPORT_ENTRY_KEY;
import static org.mockito.Mockito.when;

import edu.umd.cs.findbugs.annotations.SuppressFBWarnings;
import java.io.File;
import java.io.IOException;
import java.io.Reader;
import java.io.StringReader;
import java.io.StringWriter;
import java.io.Writer;
import java.net.InetAddress;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.ArrayList;
import java.util.Collection;
import java.util.List;
import java.util.Optional;
import java.util.Set;
import java.util.concurrent.CyclicBarrier;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import java.util.concurrent.atomic.AtomicBoolean;
import javax.xml.parsers.DocumentBuilder;
import javax.xml.parsers.DocumentBuilderFactory;
import javax.xml.parsers.ParserConfigurationException;
import javax.xml.stream.XMLOutputFactory;
import javax.xml.stream.XMLStreamException;
import javax.xml.stream.XMLStreamWriter;
import org.junit.jupiter.api.AfterAll;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.io.TempDir;
import org.junit.platform.engine.ConfigurationParameters;
import org.junit.platform.engine.TestDescriptor;
import org.junit.platform.engine.TestExecutionResult;
import org.junit.platform.engine.TestSource;
import org.junit.platform.engine.UniqueId;
import org.junit.platform.engine.reporting.ReportEntry;
import org.junit.platform.engine.support.descriptor.AbstractTestDescriptor;
import org.junit.platform.engine.support.descriptor.ClassSource;
import org.junit.platform.engine.support.descriptor.MethodSource;
import org.junit.platform.engine.support.descriptor.PackageSource;
import org.junit.platform.launcher.Launcher;
import org.junit.platform.launcher.TestIdentifier;
import org.junit.platform.launcher.TestPlan;
import org.junit.platform.launcher.core.LauncherConfig;
import org.junit.platform.launcher.core.LauncherDiscoveryRequestBuilder;
import org.junit.platform.launcher.core.LauncherFactory;
import org.junit.platform.testkit.engine.EngineTestKit;
import org.mockito.Mockito;
import org.opentest4j.TestAbortedException;
import org.w3c.dom.Document;
import org.w3c.dom.Element;
import org.w3c.dom.Node;
import org.w3c.dom.NodeList;
import org.xml.sax.InputSource;
import org.xml.sax.SAXException;

public class BazelJUnitOutputListenerTest {

  private TestDescriptor testDescriptor = new StubbedTestDescriptor(createId("descriptors"));
  private TestIdentifier identifier = TestIdentifier.from(testDescriptor);

  /** This latch is used in TestAfterAllErrors for testAfterAllFailuresAreReported */
  private static final AtomicBoolean causeError = new AtomicBoolean(false);

  static final class TestAfterAllErrors {

    @SuppressFBWarnings(value = "THROWS_METHOD_THROWS_RUNTIMEEXCEPTION")
    @AfterAll
    static void afterAll() {
      if (causeError.get()) {
        throw new RuntimeException("I always error.");
      }
    }

    @Test
    void test() {}
  }

  @Test
  public void testAfterAllFailuresAreReported() throws IOException {
    causeError.set(true);

    // First let's do a sanity test that we have the expected failures for the @AfterAll
    EngineTestKit.engine("junit-jupiter")
        .selectors(selectClass(TestAfterAllErrors.class))
        .execute()
        .containerEvents()
        .assertStatistics(stats -> stats.skipped(0).started(2).succeeded(1).aborted(0).failed(1));

    // Now let's run the same test. Unfortunately we cannot use EngineTestKit since it has no way
    // to register a listener.
    File xmlFile = File.createTempFile("junit-report", "xml");
    BazelJUnitOutputListener listener = new BazelJUnitOutputListener(xmlFile.toPath());
    LauncherConfig config = LauncherConfig.builder().addTestExecutionListeners(listener).build();

    Launcher launcher = LauncherFactory.create(config);

    LauncherDiscoveryRequestBuilder request =
        LauncherDiscoveryRequestBuilder.request().selectors(selectClass(TestAfterAllErrors.class));

    launcher.discover(request.build());

    launcher.execute(request.build());
    listener.close();

    // now write an assertion to validate the XML file has an error
    String[] expectedStrings = {
      "<error message=\"I always error.\" type=\"java.lang.RuntimeException\">", "errors=\"1\"",
    };

    // Useful for debugging the expected output
    // System.out.println(Files.readString(xmlFile.toPath()));

    for (String expected : expectedStrings) {
      assertTrue(
          Files.lines(xmlFile.toPath()).anyMatch(line -> line.contains(expected)),
          "Expected to find " + expected + " in " + xmlFile);
    }

    causeError.set(false);
  }

  @Test
  public void testResultCanBeDisabled() {
    // Note: we do not call `markFinished` so the TestResult is null. This is what happens when
    // run by JUnit5.
    TestData result = new TestData(identifier);

    assertTrue(result.isDisabled());
  }

  @Test
  public void disabledTestsAreNotSkipped() {
    // Note: we do not call `markFinished` so the TestResult is null. This is what happens when
    // run by JUnit5.
    TestData result = new TestData(identifier);

    assertFalse(result.isSkipped());
  }

  @Test
  public void skippedTestsAreMarkedAsSkipped() {
    TestData result =
        new TestData(identifier)
            .mark(TestExecutionResult.aborted(new TestAbortedException("skipping is fun")));

    assertTrue(result.isSkipped());
  }

  @Test
  public void skippedTestsAreNotDisabled() {
    TestData result =
        new TestData(identifier)
            .mark(TestExecutionResult.aborted(new TestAbortedException("skipping is fun")));

    assertFalse(result.isDisabled());
    assertTrue(result.isSkipped());
  }

  @Test
  public void skippedTestsAreNotFailures() {
    TestData result =
        new TestData(identifier)
            .mark(TestExecutionResult.aborted(new TestAbortedException("skipping is fun")));

    assertTrue(result.isSkipped());
    assertFalse(result.isFailure());
    assertFalse(result.isError());
    assertFalse(result.isDisabled());
  }

  @Test
  public void skippedTestsContainMessages() {
    TestData result =
        new TestData(identifier)
            .mark(TestExecutionResult.aborted(new TestAbortedException("skipping is fun")));

    TestPlan testPlan = Mockito.mock(TestPlan.class);
    var root = generateTestXml(testPlan, result).getDocumentElement();
    assertNotNull(root);
    assertEquals("testcase", root.getTagName());

    var skipped = root.getElementsByTagName("skipped");
    assertEquals(1, skipped.getLength());

    var failures = root.getElementsByTagName("failure");
    assertEquals(0, failures.getLength());

    var message = skipped.item(0).getFirstChild();
    assertNotNull(message);
    assertEquals("skipping is fun", message.getTextContent());
  }

  @Test
  public void disabledTestsAreMarkedAsSkipped() {
    TestData suite = new TestData(identifier).skipReason("Not today");

    TestIdentifier childId = TestIdentifier.from(new StubbedTestDescriptor(createId("child")));
    TestPlan testPlan = Mockito.mock(TestPlan.class);

    TestData childResult =
        new TestData(childId)
            .mark(TestExecutionResult.aborted(new TestAbortedException("skipping is fun")));

    Document xml = generateTestXml(testPlan, suite, List.of(childResult));

    // Because of the way we generated the XML, the root element is the `testsuite` one
    Element root = xml.getDocumentElement();
    assertEquals("testsuite", root.getTagName());
    assertEquals("1", root.getAttribute("tests"));
    assertEquals("0", root.getAttribute("disabled"));

    NodeList allTestCases = root.getElementsByTagName("testcase");
    assertEquals(1, allTestCases.getLength());
    Node testCase = allTestCases.item(0);

    Node skipped = getChild("skipped", testCase);

    assertNotNull(skipped);
  }

  @Test
  public void interruptedTestsAreMarkedAsFailed() {
    TestData suite = new TestData(identifier);

    TestPlan testPlan = Mockito.mock(TestPlan.class);

    TestIdentifier completedChild =
        TestIdentifier.from(new StubbedTestDescriptor(createId("complete-child")));
    TestData completedChildResult = new TestData(completedChild).started();
    completedChildResult.mark(TestExecutionResult.successful());

    TestIdentifier interruptedChild =
        TestIdentifier.from(new StubbedTestDescriptor(createId("interrupted-child")));
    TestData interruptedChildResult = new TestData(interruptedChild).started();

    Document xml =
        generateTestXml(testPlan, suite, List.of(completedChildResult, interruptedChildResult));

    // Because of the way we generated the XML, the root element is the `testsuite` one
    Element root = xml.getDocumentElement();
    assertEquals("testsuite", root.getTagName());
    assertEquals("2", root.getAttribute("tests"));
    assertEquals("0", root.getAttribute("disabled"));
    assertEquals("0", root.getAttribute("errors"));
    assertEquals("0", root.getAttribute("skipped"));
    assertEquals("1", root.getAttribute("failures"));

    NodeList allTestCases = root.getElementsByTagName("testcase");
    assertEquals(2, allTestCases.getLength());
    Node testCaseZero = allTestCases.item(0);
    Node testCaseOne = allTestCases.item(1);

    Node failureZero = getChild("failure", testCaseZero);
    Node failureOne = getChild("failure", testCaseOne);

    if (!(failureZero == null ^ failureOne == null)) {
      fail(
          String.format("Expected exactly one failure but got %s and %s", failureZero, failureOne));
    }

    Node failure = failureZero == null ? failureOne : failureZero;

    assertEquals("Test timed out and was interrupted", failure.getTextContent());
  }

  @Test
  void testSuiteError(@TempDir Path tempDir)
      throws ParserConfigurationException, IOException, SAXException {
    TestIdentifier root =
        TestIdentifier.from(new StubbedTestDescriptor(UniqueId.parse("[engine:mocked]")));
    TestDescriptor suiteDescriptor =
        new StubbedTestDescriptor(
            UniqueId.parse("[engine:mocked]/[class:ExampleTest]"),
            TestDescriptor.Type.CONTAINER,
            ClassSource.from("ExampleTest.class"));
    TestIdentifier suiteIdentifier = TestIdentifier.from(suiteDescriptor);
    TestData suite =
        new TestData(suiteIdentifier)
            .started()
            .mark(TestExecutionResult.failed(new RuntimeException("test suite error")));
    TestPlan testPlan = Mockito.mock(TestPlan.class);

    TestIdentifier classChild =
        TestIdentifier.from(
            new StubbedTestDescriptor(
                createId("classChild"),
                TestDescriptor.Type.TEST,
                ClassSource.from("ExampleTest"),
                suiteDescriptor));
    TestIdentifier methodChild =
        TestIdentifier.from(
            new StubbedTestDescriptor(
                createId("methodChild"),
                TestDescriptor.Type.TEST,
                MethodSource.from("ExampleTest", "methodChild"),
                suiteDescriptor));
    TestIdentifier noSourceChild =
        TestIdentifier.from(
            new StubbedTestDescriptor(
                createId("noSourceChild"), TestDescriptor.Type.TEST, null, suiteDescriptor));
    TestIdentifier packageChild =
        TestIdentifier.from(
            new StubbedTestDescriptor(
                createId("packageChild"),
                TestDescriptor.Type.TEST,
                PackageSource.from("package"),
                suiteDescriptor));

    when(testPlan.getChildren(suite.getId()))
        .thenReturn(Set.of(classChild, methodChild, noSourceChild, packageChild));
    when(testPlan.getRoots()).thenReturn(Set.of(root));

    Path xmlPath = tempDir.resolve("test.xml");
    try (BazelJUnitOutputListener listener = new BazelJUnitOutputListener(xmlPath)) {
      listener.testPlanExecutionStarted(testPlan);
      listener.executionStarted(root);
      listener.executionStarted(suiteIdentifier);
      listener.executionStarted(classChild);
      listener.executionFinished(classChild, TestExecutionResult.successful());
      listener.executionStarted(methodChild);
      listener.executionFinished(methodChild, TestExecutionResult.successful());
      listener.executionStarted(noSourceChild);
      listener.executionFinished(noSourceChild, TestExecutionResult.successful());
      listener.executionStarted(packageChild);
      listener.executionFinished(packageChild, TestExecutionResult.successful());
      listener.executionFinished(
          suiteIdentifier, TestExecutionResult.failed(new RuntimeException("test suite error")));
      listener.executionFinished(root, TestExecutionResult.successful());
    }

    Document document =
        DocumentBuilderFactory.newInstance().newDocumentBuilder().parse(xmlPath.toFile());
    document.getDocumentElement().normalize();

    NodeList testsuiteList = document.getDocumentElement().getElementsByTagName("testsuite");
    assertEquals(1, testsuiteList.getLength());
    Element testsuite = (Element) testsuiteList.item(0);
    assertEquals("4", testsuite.getAttribute("tests"));
    assertEquals("4", testsuite.getAttribute("errors"));

    NodeList testcaseList = testsuite.getElementsByTagName("testcase");
    assertEquals(4, testcaseList.getLength());

    for (int i = 0; i < testcaseList.getLength(); i++) {
      Element testcase = (Element) testcaseList.item(i);
      assertNotNull(getChild("error", testcase));
    }
  }

  @Test
  void throwablesWithNullMessageAreSerialized() {
    var test = new TestData(identifier).mark(TestExecutionResult.failed(new Throwable()));

    var root = generateTestXml(Mockito.mock(TestPlan.class), test).getDocumentElement();
    assertNotNull(root);
    assertEquals("testcase", root.getTagName());

    var errors = root.getElementsByTagName("error");
    assertEquals(1, errors.getLength());

    var message = errors.item(0).getAttributes().getNamedItem("message");
    assertNotNull(message);
    assertEquals("null", message.getTextContent());
  }

  @Test
  void throwablesWithIllegalXmlCharactersInMessageAreSerialized() {
    var test =
        new TestData(identifier)
            .mark(
                TestExecutionResult.failed(
                    new Throwable(
                        "legal: \u0009"
                            + " | \n" // #xA
                            + " | \r" // #xD
                            + " | [\u0020-\uD7FF]"
                            + " | [\uE000-\uFFFD]"
                            + ", illegal: [\0-\u0008]"
                            + " | [\u000B-\u000C]"
                            + " | [\u000E-\u0019]"
                            + " | [\uD800-\uDFFF]"
                            + " | [\uFFFE-\uFFFF]")));

    var root = generateTestXml(Mockito.mock(TestPlan.class), test).getDocumentElement();
    assertNotNull(root);
    assertEquals("testcase", root.getTagName());

    var errors = root.getElementsByTagName("error");
    assertEquals(1, errors.getLength());

    var message = errors.item(0).getAttributes().getNamedItem("message");
    assertNotNull(message);
    assertEquals(
        "legal:   |   |   | [ -\uD7FF] | [\uE000-�]"
            + ", illegal: [&#0;-&#8;]"
            + " | [&#11;-&#12;]"
            + " | [&#14;-&#25;]"
            + " | [&#55296;-&#57343;]"
            + " | [&#65534;-&#65535;]",
        message.getTextContent());
  }

  @Test
  public void ensureOutputsAreProperlyEscaped() {
    var test = new TestData(identifier);
    test.addReportEntry(ReportEntry.from(STDOUT_REPORT_ENTRY_KEY, "\u001B[31moh noes!\u001B[0m"));
    test.addReportEntry(ReportEntry.from(STDERR_REPORT_ENTRY_KEY, "\u001B[31mAlso bad!\u001B[0m"));
    test.mark(TestExecutionResult.successful());

    Document xml = generateTestXml(Mockito.mock(TestPlan.class), test);

    Node item = xml.getElementsByTagName("system-out").item(0);
    Node cdata = item.getFirstChild();
    assertEquals(Node.CDATA_SECTION_NODE, cdata.getNodeType());
    String text = cdata.getTextContent();
    // The escape characters should have been (uh) escaped.
    assertEquals("&#27;[31moh noes!&#27;[0m", text);

    item = xml.getElementsByTagName("system-err").item(0);
    cdata = item.getFirstChild();
    assertEquals(Node.CDATA_SECTION_NODE, cdata.getNodeType());
    text = cdata.getTextContent();
    // The escape characters should have been (uh) escaped.
    assertEquals("&#27;[31mAlso bad!&#27;[0m", text);
  }

  @Test
  public void ensureTestCaseNamesAreProperlyEscaped() {
    var testDescriptor = new StubbedTestDescriptor(createId("Weird\bname"));
    var identifier = TestIdentifier.from(testDescriptor);

    var testCaseData = new TestData(identifier);
    testCaseData.mark(TestExecutionResult.successful());

    Document xml = generateTestXml(Mockito.mock(TestPlan.class), testCaseData);

    Node item = xml.getElementsByTagName("testcase").item(0);
    String testName = item.getAttributes().getNamedItem("name").getNodeValue();

    assertEquals("[engine:mocked]/[class:ExampleTest]/[method:Weird&#8;name()]", testName);
  }

  @Test
  public void ensureTestSuiteNamesAreProperlyEscaped() {
    var testDescriptor = new StubbedTestDescriptor(createId("Weird\bname"));
    var identifier = TestIdentifier.from(testDescriptor);

    var testSuiteData = new TestData(identifier);
    testSuiteData.mark(TestExecutionResult.successful());

    Document xml = generateTestXml(Mockito.mock(TestPlan.class), testSuiteData, List.of());

    Node item = xml.getElementsByTagName("testsuite").item(0);
    String testName = item.getAttributes().getNamedItem("name").getNodeValue();

    assertEquals("[engine:mocked]/[class:ExampleTest]/[method:Weird&#8;name()]", testName);
  }

  @Test
  public void testSuiteReportsTheResolvedHostname() throws Exception {
    String envHostname = System.getenv("HOSTNAME");
    String expected =
        envHostname == null || envHostname.isEmpty()
            ? InetAddress.getLocalHost().getHostName()
            : envHostname;

    var testSuiteData =
        new TestData(TestIdentifier.from(new StubbedTestDescriptor(createId("Suite"))));
    testSuiteData.mark(TestExecutionResult.successful());

    Document xml = generateTestXml(Mockito.mock(TestPlan.class), testSuiteData, List.of());

    Node item = xml.getElementsByTagName("testsuite").item(0);
    assertEquals(expected, item.getAttributes().getNamedItem("hostname").getNodeValue());
  }

  @Test
  public void closeForInterruptConcurrentWithTestPlanExecutionFinished(@TempDir Path tempDir)
      throws Exception {
    ExecutorService executor = Executors.newFixedThreadPool(2);
    try {
      for (int iteration = 0; iteration < 50; iteration++) {
        Path xmlOut = tempDir.resolve("finish-" + iteration + ".xml");
        TestFixture fixture = createFixture();
        CyclicBarrier barrier = new CyclicBarrier(2);

        try (BazelJUnitOutputListener listener = new BazelJUnitOutputListener(xmlOut)) {
          listener.testPlanExecutionStarted(fixture.plan);
          listener.executionStarted(fixture.engineId);
          listener.executionStarted(fixture.suiteId);
          listener.executionStarted(fixture.testId);
          listener.executionFinished(fixture.testId, TestExecutionResult.successful());
          listener.executionFinished(fixture.suiteId, TestExecutionResult.successful());
          listener.executionFinished(fixture.engineId, TestExecutionResult.successful());

          Future<?> finishTask =
              executor.submit(
                  () -> {
                    barrier.await();
                    listener.testPlanExecutionFinished(fixture.plan);
                    return null;
                  });
          Future<?> interruptTask =
              executor.submit(
                  () -> {
                    barrier.await();
                    listener.closeForInterrupt();
                    return null;
                  });

          finishTask.get();
          interruptTask.get();
        }

        Document document =
            DocumentBuilderFactory.newInstance().newDocumentBuilder().parse(xmlOut.toFile());
        assertEquals("testsuites", document.getDocumentElement().getTagName());
      }
    } finally {
      executor.shutdownNow();
    }
  }

  @Test
  public void closeForInterruptConcurrentWithDynamicTestEvents(@TempDir Path tempDir)
      throws Exception {
    ExecutorService executor = Executors.newFixedThreadPool(2);
    try {
      for (int iteration = 0; iteration < 30; iteration++) {
        Path xmlOut = tempDir.resolve("dynamic-" + iteration + ".xml");
        TestFixture fixture = createFixture();
        List<TestIdentifier> dynamicIds = new ArrayList<>();
        for (int i = 0; i < 40; i++) {
          TestDescriptor dynamicDescriptor =
              new SimpleTestDescriptor(
                  fixture.suiteDescriptor.getUniqueId().append("dynamic", String.valueOf(i)),
                  "dynamic[" + i + "]",
                  TestDescriptor.Type.TEST,
                  null);
          fixture.suiteDescriptor.addChild(dynamicDescriptor);
          TestIdentifier dynamicId = TestIdentifier.from(dynamicDescriptor);
          fixture.plan.addInternal(dynamicId);
          dynamicIds.add(dynamicId);
        }

        CyclicBarrier barrier = new CyclicBarrier(2);
        try (BazelJUnitOutputListener listener = new BazelJUnitOutputListener(xmlOut)) {
          listener.testPlanExecutionStarted(fixture.plan);
          listener.executionStarted(fixture.engineId);
          listener.executionStarted(fixture.suiteId);

          Future<?> runnerTask =
              executor.submit(
                  () -> {
                    barrier.await();
                    for (TestIdentifier dynamicId : dynamicIds) {
                      listener.dynamicTestRegistered(dynamicId);
                      listener.executionStarted(dynamicId);
                      listener.reportingEntryPublished(
                          dynamicId, ReportEntry.from(STDOUT_REPORT_ENTRY_KEY, "out"));
                      listener.executionFinished(dynamicId, TestExecutionResult.successful());
                    }
                    listener.executionFinished(fixture.suiteId, TestExecutionResult.successful());
                    listener.executionFinished(fixture.engineId, TestExecutionResult.successful());
                    listener.testPlanExecutionFinished(fixture.plan);
                    return null;
                  });
          Future<?> interruptTask =
              executor.submit(
                  () -> {
                    barrier.await();
                    listener.closeForInterrupt();
                    return null;
                  });

          runnerTask.get();
          interruptTask.get();
        }

        if (Files.exists(xmlOut)) {
          Document document =
              DocumentBuilderFactory.newInstance().newDocumentBuilder().parse(xmlOut.toFile());
          assertEquals("testsuites", document.getDocumentElement().getTagName());
        }
      }
    } finally {
      executor.shutdownNow();
    }
  }

  @Test
  public void closeForInterruptBeforeTestPlanStarted(@TempDir Path tempDir) {
    Path xmlOut = tempDir.resolve("before-start.xml");
    TestFixture fixture = createFixture();

    try (BazelJUnitOutputListener listener = new BazelJUnitOutputListener(xmlOut)) {
      listener.closeForInterrupt();
      listener.testPlanExecutionStarted(fixture.plan);
      listener.executionStarted(fixture.engineId);
      listener.executionStarted(fixture.suiteId);
      listener.executionStarted(fixture.testId);
      listener.executionFinished(fixture.testId, TestExecutionResult.successful());
      listener.executionFinished(fixture.suiteId, TestExecutionResult.successful());
      listener.executionFinished(fixture.engineId, TestExecutionResult.successful());
      listener.testPlanExecutionFinished(fixture.plan);
    }
  }

  @Test
  public void closeForInterruptAfterTestPlanFinished(@TempDir Path tempDir) throws Exception {
    Path xmlOut = tempDir.resolve("after-finish.xml");
    TestFixture fixture = createFixture();

    try (BazelJUnitOutputListener listener = new BazelJUnitOutputListener(xmlOut)) {
      listener.testPlanExecutionStarted(fixture.plan);
      listener.executionStarted(fixture.engineId);
      listener.executionStarted(fixture.suiteId);
      listener.executionStarted(fixture.testId);
      listener.executionFinished(fixture.testId, TestExecutionResult.successful());
      listener.executionFinished(fixture.suiteId, TestExecutionResult.successful());
      listener.executionFinished(fixture.engineId, TestExecutionResult.successful());
      listener.testPlanExecutionFinished(fixture.plan);
      listener.closeForInterrupt();
    }

    Document document =
        DocumentBuilderFactory.newInstance().newDocumentBuilder().parse(xmlOut.toFile());
    assertEquals("testsuites", document.getDocumentElement().getTagName());
    assertEquals(1, document.getElementsByTagName("testcase").getLength());
  }

  private static final ConfigurationParameters EMPTY_CONFIG =
      new ConfigurationParameters() {
        @Override
        public Optional<String> get(String key) {
          return Optional.empty();
        }

        @Override
        public Optional<Boolean> getBoolean(String key) {
          return Optional.empty();
        }

        @Override
        public int size() {
          return 0;
        }
      };

  private static TestFixture createFixture() {
    UniqueId engineUniqueId = UniqueId.forEngine("junit-jupiter");
    TestDescriptor engineDescriptor =
        new SimpleTestDescriptor(
            engineUniqueId, "JUnit Jupiter", TestDescriptor.Type.CONTAINER, null);
    TestDescriptor suiteDescriptor =
        new SimpleTestDescriptor(
            engineUniqueId.append("class", BazelJUnitOutputListenerTest.class.getName()),
            BazelJUnitOutputListenerTest.class.getSimpleName(),
            TestDescriptor.Type.CONTAINER,
            ClassSource.from(BazelJUnitOutputListenerTest.class));
    TestDescriptor testDescriptor =
        new SimpleTestDescriptor(
            suiteDescriptor.getUniqueId().append("method", "sampleTest()"),
            "sampleTest()",
            TestDescriptor.Type.TEST,
            null);
    suiteDescriptor.addChild(testDescriptor);
    engineDescriptor.addChild(suiteDescriptor);

    TestPlan plan = TestPlan.from(List.of(engineDescriptor), EMPTY_CONFIG);
    return new TestFixture(
        plan,
        suiteDescriptor,
        TestIdentifier.from(engineDescriptor),
        TestIdentifier.from(suiteDescriptor),
        TestIdentifier.from(testDescriptor));
  }

  private static final class TestFixture {
    final TestPlan plan;
    final TestDescriptor suiteDescriptor;
    final TestIdentifier engineId;
    final TestIdentifier suiteId;
    final TestIdentifier testId;

    TestFixture(
        TestPlan plan,
        TestDescriptor suiteDescriptor,
        TestIdentifier engineId,
        TestIdentifier suiteId,
        TestIdentifier testId) {
      this.plan = plan;
      this.suiteDescriptor = suiteDescriptor;
      this.engineId = engineId;
      this.suiteId = suiteId;
      this.testId = testId;
    }
  }

  private static final class SimpleTestDescriptor extends AbstractTestDescriptor {
    private final Type type;

    SimpleTestDescriptor(UniqueId uniqueId, String displayName, Type type, TestSource source) {
      super(uniqueId, displayName, source);
      this.type = type;
    }

    @Override
    public Type getType() {
      return type;
    }
  }

  private Document generateTestXml(TestPlan testPlan, TestData testCase) {
    return generateDocument(xml -> new TestCaseXmlRenderer(testPlan).toXml(xml, testCase));
  }

  private Document generateTestXml(
      TestPlan testPlan, TestData suite, Collection<TestData> testCases) {
    return generateDocument(xml -> new TestSuiteXmlRenderer(testPlan).toXml(xml, suite, testCases));
  }

  private Document generateDocument(XmlGenerator renderer) {
    try {
      Writer writer = new StringWriter();
      XMLStreamWriter xsw = XMLOutputFactory.newDefaultFactory().createXMLStreamWriter(writer);

      renderer.accept(xsw);

      DocumentBuilderFactory factory = DocumentBuilderFactory.newInstance();
      DocumentBuilder builder;
      Reader reader = new StringReader(writer.toString());
      builder = factory.newDocumentBuilder();
      return builder.parse(new InputSource(reader));
    } catch (XMLStreamException | ParserConfigurationException | SAXException | IOException e) {
      fail(e.getMessage());
      return null; // We never get here
    }
  }

  private Node getChild(String childTagName, Node withinNode) {
    NodeList childNodes = withinNode.getChildNodes();
    for (int i = 0; i < childNodes.getLength(); i++) {
      Node node = childNodes.item(i);
      if (node.getNodeType() != Node.ELEMENT_NODE) {
        continue;
      }
      if (childTagName.equals(node.getNodeName())) {
        return node;
      }
    }
    return null;
  }

  private UniqueId createId(String testName) {
    return UniqueId.parse(
        String.format("[engine:mocked]/[class:ExampleTest]/[method:%s()]", testName));
  }

  private interface XmlGenerator {
    void accept(XMLStreamWriter xml) throws XMLStreamException;
  }
}
