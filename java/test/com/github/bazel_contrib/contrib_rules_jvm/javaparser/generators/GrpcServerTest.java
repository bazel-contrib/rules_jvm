package com.github.bazel_contrib.contrib_rules_jvm.javaparser.generators;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotEquals;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;
import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.never;
import static org.mockito.Mockito.times;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.when;

import com.gazelle.java.javaparser.v0.GetCacheIdentityRequest;
import com.gazelle.java.javaparser.v0.GetCacheIdentityResponse;
import com.gazelle.java.javaparser.v0.Package;
import com.gazelle.java.javaparser.v0.ParseJavaPackagesRequest;
import com.gazelle.java.javaparser.v0.ParseJavaPackagesResponse;
import com.gazelle.java.javaparser.v0.ParsePackageRequest;
import io.grpc.stub.StreamObserver;
import java.io.File;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.nio.file.attribute.FileTime;
import java.time.Instant;
import java.util.List;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.Executors;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.TimeoutException;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.jar.Attributes;
import java.util.jar.JarEntry;
import java.util.jar.JarFile;
import java.util.jar.JarOutputStream;
import java.util.jar.Manifest;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.io.TempDir;

class GrpcServerTest {
  @Test
  void preservesWildcardImportsInParserResponses(@TempDir Path workspace) throws Exception {
    Files.writeString(
        workspace.resolve("Example.java"), "package example; import shared.*; class Example {}");
    TimeoutHandler timeout = new TimeoutHandler(0);
    try (var service = new GrpcServer.GrpcService(workspace, timeout)) {
      var result = new RecordingObserver<Package>();
      service.parsePackage(
          ParsePackageRequest.newBuilder().addFiles("Example.java").build(), result);
      assertTrue(result.completed);
      assertEquals(List.of("shared.*"), result.value.getWildcardImportsList());
    } finally {
      timeout.cancelOutstandingAndStopScheduling();
    }
  }

  @Test
  void combinesJavaAndKotlinMetadataRegardlessOfFileOrder(@TempDir Path workspace)
      throws Exception {
    Files.writeString(
        workspace.resolve("JavaExample.java"),
        "package sample; @external.Marker class JavaExample {"
            + " public external.JavaResult result() { return null; } }");
    Files.writeString(
        workspace.resolve("KotlinExample.kt"),
        "package sample\nclass KotlinExample(val value: external.KotlinResult)");
    TimeoutHandler timeout = new TimeoutHandler(0);
    try (var service = new GrpcServer.GrpcService(workspace, timeout)) {
      Package previous = null;
      for (List<String> files :
          List.of(
              List.of("JavaExample.java", "KotlinExample.kt"),
              List.of("KotlinExample.kt", "JavaExample.java"))) {
        var result = new RecordingObserver<Package>();
        service.parsePackage(ParsePackageRequest.newBuilder().addAllFiles(files).build(), result);
        assertTrue(result.completed);
        assertEquals(
            List.of("sample.JavaExample", "sample.KotlinExample"),
            result.value.getDeclaredClassesList());
        assertEquals(
            List.of("external.JavaResult", "external.KotlinResult", "external.Marker"),
            result.value.getImportedClassesList());
        assertEquals(
            List.of("external.JavaResult", "external.KotlinResult"),
            result.value.getExportedClassesList());
        assertEquals(
            List.of("external.Marker"),
            result
                .value
                .getPerClassMetadataOrThrow("sample.JavaExample")
                .getAnnotationClassNamesList());
        if (previous != null) {
          assertEquals(previous, result.value);
        }
        previous = result.value;
      }
    } finally {
      timeout.cancelOutstandingAndStopScheduling();
    }
  }

  @Test
  void getCacheIdentityFingerprintsTheRuntimeClasspath(@TempDir Path workspace) {
    TimeoutHandler timeout = new TimeoutHandler(0);
    try (var service = new GrpcServer.GrpcService(workspace, timeout)) {
      var first = new RecordingObserver<GetCacheIdentityResponse>();
      var second = new RecordingObserver<GetCacheIdentityResponse>();
      service.getCacheIdentity(GetCacheIdentityRequest.getDefaultInstance(), first);
      service.getCacheIdentity(GetCacheIdentityRequest.getDefaultInstance(), second);
      assertTrue(first.completed);
      assertEquals(64, first.value.getIdentity().length());
      assertEquals(first.value, second.value);
    } finally {
      timeout.cancelOutstandingAndStopScheduling();
    }
  }

  @Test
  void cacheIdentityChangesWithParserDependenciesAndRuntime(@TempDir Path workspace)
      throws Exception {
    Path parser = workspace.resolve("parser.jar");
    Path dependency = workspace.resolve("dependency.jar");
    Files.writeString(parser, "parser implementation");
    Files.writeString(dependency, "dependency v1");
    var files = List.of(parser, dependency);
    String initial = GrpcServer.parserIdentity(files, "runtime-v1");
    assertEquals(initial, GrpcServer.parserIdentity(files, "runtime-v1"));
    assertNotEquals(initial, GrpcServer.parserIdentity(files, "runtime-v2"));
    Files.writeString(dependency, "dependency v2");
    assertNotEquals(initial, GrpcServer.parserIdentity(files, "runtime-v1"));
    Files.writeString(dependency, "dependency v1");
    Files.writeString(parser, "changed parser");
    assertNotEquals(initial, GrpcServer.parserIdentity(files, "runtime-v1"));
    assertThrows(
        java.io.IOException.class,
        () -> GrpcServer.parserIdentity(List.of(workspace), "runtime-v1"));
  }

  @Test
  void manifestOnlyLauncherJarsAreExcludedFromCacheIdentity(@TempDir Path workspace)
      throws Exception {
    Path depA = workspace.resolve("a.jar");
    Path depB = workspace.resolve("b.jar");
    writeClassJar(depA, null, "A.class");
    writeClassJar(depB, null, "B.class");

    Path launcher1 = workspace.resolve("launcher-1.jar");
    Path launcher2 = workspace.resolve("launcher-2.jar");
    writeLauncherJar(launcher1, "a.jar b.jar", Instant.ofEpochSecond(1_700_000_000L));
    writeLauncherJar(launcher2, "a.jar b.jar", Instant.ofEpochSecond(1_800_000_000L));

    List<Path> first = GrpcServer.resolveClasspathFiles(launcher1.toString());
    List<Path> second = GrpcServer.resolveClasspathFiles(launcher2.toString());
    assertEquals(
        List.of(depA.toAbsolutePath().normalize(), depB.toAbsolutePath().normalize()), first);
    assertEquals(first, second);
    assertEquals(
        GrpcServer.parserIdentity(first, "runtime-v1"),
        GrpcServer.parserIdentity(second, "runtime-v1"));

    Path reordered = workspace.resolve("launcher-reordered.jar");
    writeLauncherJar(reordered, "b.jar a.jar", Instant.ofEpochSecond(1_900_000_000L));
    List<Path> reorderedFiles = GrpcServer.resolveClasspathFiles(reordered.toString());
    assertEquals(
        List.of(depB.toAbsolutePath().normalize(), depA.toAbsolutePath().normalize()),
        reorderedFiles);
    assertNotEquals(
        GrpcServer.parserIdentity(first, "runtime-v1"),
        GrpcServer.parserIdentity(reorderedFiles, "runtime-v1"));

    Path withClasses = workspace.resolve("with-classes.jar");
    writeClassJar(withClasses, "b.jar", "Main.class");
    assertEquals(
        List.of(withClasses.toAbsolutePath().normalize(), depB.toAbsolutePath().normalize()),
        GrpcServer.resolveClasspathFiles(withClasses.toString()));

    Path cycle1 = workspace.resolve("cycle1.jar");
    Path cycle2 = workspace.resolve("cycle2.jar");
    writeLauncherJar(cycle1, "cycle2.jar a.jar", Instant.EPOCH);
    writeLauncherJar(cycle2, "cycle1.jar", Instant.EPOCH);
    assertEquals(
        List.of(depA.toAbsolutePath().normalize()),
        GrpcServer.resolveClasspathFiles(cycle1 + File.pathSeparator + cycle2));
  }

  @Test
  void reusedKotlinParserReflectsEditedSourceFiles(@TempDir Path workspace) throws Exception {
    Path kotlinFile = workspace.resolve("Example.kt");
    Files.writeString(
        kotlinFile, "package example\nimport external.First\nclass Example(val value: First)");
    TimeoutHandler timeout = new TimeoutHandler(0);
    try (var service = new GrpcServer.GrpcService(workspace, timeout)) {
      var request = ParsePackageRequest.newBuilder().addFiles("Example.kt").build();
      var first = new RecordingObserver<Package>();
      service.parsePackage(request, first);
      assertTrue(first.completed);
      assertEquals(List.of("external.First"), first.value.getImportedClassesList());

      Files.writeString(
          kotlinFile, "package example\nimport external.Second\nclass Example(val value: Second)");
      var second = new RecordingObserver<Package>();
      service.parsePackage(request, second);
      assertTrue(second.completed);
      assertEquals(List.of("external.Second"), second.value.getImportedClassesList());
    } finally {
      timeout.cancelOutstandingAndStopScheduling();
    }
  }

  private static void writeLauncherJar(Path jarPath, String classPathAttr, Instant timestamp)
      throws IOException {
    Manifest manifest = manifestWithClassPath(classPathAttr);
    try (var out = new JarOutputStream(Files.newOutputStream(jarPath))) {
      writeManifestEntry(out, manifest, timestamp);
    }
  }

  private static void writeClassJar(Path jarPath, String classPathAttr, String entryName)
      throws IOException {
    Manifest manifest = manifestWithClassPath(classPathAttr);
    try (var out = new JarOutputStream(Files.newOutputStream(jarPath))) {
      writeManifestEntry(out, manifest, Instant.EPOCH);
      JarEntry entry = new JarEntry(entryName);
      entry.setLastModifiedTime(FileTime.from(Instant.EPOCH));
      out.putNextEntry(entry);
      out.write(entryName.getBytes(StandardCharsets.UTF_8));
      out.closeEntry();
    }
  }

  private static Manifest manifestWithClassPath(String classPathAttr) {
    Manifest manifest = new Manifest();
    manifest.getMainAttributes().put(Attributes.Name.MANIFEST_VERSION, "1.0");
    if (classPathAttr != null) {
      manifest.getMainAttributes().put(Attributes.Name.CLASS_PATH, classPathAttr);
    }
    return manifest;
  }

  private static void writeManifestEntry(JarOutputStream out, Manifest manifest, Instant timestamp)
      throws IOException {
    JarEntry manifestEntry = new JarEntry(JarFile.MANIFEST_NAME);
    manifestEntry.setLastModifiedTime(FileTime.from(timestamp));
    out.putNextEntry(manifestEntry);
    manifest.write(out);
    out.closeEntry();
  }

  @Test
  void kotlinParserIsLazyReusedAndClosed(@TempDir Path workspace) {
    var parser = mock(KtParser.class);
    var creations = new AtomicInteger();
    var files = List.of(workspace.resolve("Example.kt"));
    when(parser.parseClasses(files)).thenReturn(new ParsedPackageData());
    TimeoutHandler timeout = new TimeoutHandler(0);
    try (var service =
        new GrpcServer.GrpcService(
            workspace,
            timeout,
            () -> {
              creations.incrementAndGet();
              return parser;
            })) {
      service.parsePackage(ParsePackageRequest.getDefaultInstance(), new RecordingObserver<>());
      assertEquals(0, creations.get());
      var request = ParsePackageRequest.newBuilder().addFiles("Example.kt").build();
      service.parsePackage(request, new RecordingObserver<>());
      service.parsePackage(request, new RecordingObserver<>());
      assertEquals(1, creations.get());
      verify(parser, times(2)).parseClasses(files);
    } finally {
      timeout.cancelOutstandingAndStopScheduling();
    }
    verify(parser).close();
  }

  @Test
  void closingWaitsForAnActiveKotlinRequest(@TempDir Path workspace) throws Exception {
    var parser = mock(KtParser.class);
    var entered = new CountDownLatch(1);
    var release = new CountDownLatch(1);
    var files = List.of(workspace.resolve("Example.kt"));
    when(parser.parseClasses(files))
        .thenAnswer(
            invocation -> {
              entered.countDown();
              assertTrue(release.await(10, TimeUnit.SECONDS));
              return new ParsedPackageData();
            });
    TimeoutHandler timeout = new TimeoutHandler(0);
    var executor = Executors.newFixedThreadPool(2);
    try (var service = new GrpcServer.GrpcService(workspace, timeout, () -> parser)) {
      var request = ParsePackageRequest.newBuilder().addFiles("Example.kt").build();
      var parsing = executor.submit(() -> service.parsePackage(request, new RecordingObserver<>()));
      try {
        assertTrue(entered.await(10, TimeUnit.SECONDS));
        var closing = executor.submit(service::close);
        assertThrows(TimeoutException.class, () -> closing.get(100, TimeUnit.MILLISECONDS));
        verify(parser, never()).close();
        release.countDown();
        closing.get(10, TimeUnit.SECONDS);
        parsing.get(10, TimeUnit.SECONDS);
      } finally {
        release.countDown();
      }
    } finally {
      timeout.cancelOutstandingAndStopScheduling();
      executor.shutdownNow();
    }
    verify(parser).close();
  }

  @Test
  void batchPreservesMetadataAndIsolatesParseFailures(@TempDir Path workspace) throws Exception {
    Files.createDirectories(workspace.resolve("good"));
    Files.createDirectories(workspace.resolve("bad"));
    Files.writeString(
        workspace.resolve("good/Example.java"),
        "package sample;\n"
            + "@Deprecated\n"
            + "class Example {\n"
            + "  @Deprecated public example.Result result() { return new example.Result(); }\n"
            + "  public static void main(String[] args) {}\n"
            + "}\n");
    Files.writeString(workspace.resolve("bad/Broken.java"), "class Broken { void method( }");
    ParsePackageRequest good =
        ParsePackageRequest.newBuilder().setRel("good").addFiles("Example.java").build();
    ParsePackageRequest bad =
        ParsePackageRequest.newBuilder().setRel("bad").addFiles("Broken.java").build();
    TimeoutHandler timeout = new TimeoutHandler(0);
    try {
      var service = new GrpcServer.GrpcService(workspace, timeout);
      var ordinary = new RecordingObserver<Package>();
      service.parsePackage(good, ordinary);
      var batch = new RecordingObserver<ParseJavaPackagesResponse>();
      service.parseJavaPackages(
          ParseJavaPackagesRequest.newBuilder().addPackages(good).addPackages(bad).build(), batch);

      assertTrue(batch.completed);
      assertEquals(ordinary.value, batch.value.getPackagesOrThrow("good"));
      assertEquals(1, batch.value.getPackagesCount());
      assertTrue(batch.value.containsErrors("bad"));
    } finally {
      timeout.cancelOutstandingAndStopScheduling();
    }
  }

  private static final class RecordingObserver<T> implements StreamObserver<T> {
    T value;
    boolean completed;

    @Override
    public void onNext(T value) {
      this.value = value;
    }

    @Override
    public void onError(Throwable error) {
      throw new AssertionError(error);
    }

    @Override
    public void onCompleted() {
      completed = true;
    }
  }
}
