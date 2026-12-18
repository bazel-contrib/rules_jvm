package com.github.bazel_contrib.contrib_rules_jvm.javaparser.generators;

import static java.nio.file.StandardCopyOption.ATOMIC_MOVE;

import com.gazelle.java.javaparser.v0.GetCacheIdentityRequest;
import com.gazelle.java.javaparser.v0.GetCacheIdentityResponse;
import com.gazelle.java.javaparser.v0.JavaParserGrpc;
import com.gazelle.java.javaparser.v0.Package;
import com.gazelle.java.javaparser.v0.Package.Builder;
import com.gazelle.java.javaparser.v0.ParseJavaPackagesRequest;
import com.gazelle.java.javaparser.v0.ParseJavaPackagesResponse;
import com.gazelle.java.javaparser.v0.ParsePackageRequest;
import com.gazelle.java.javaparser.v0.PerClassMetadata;
import com.gazelle.java.javaparser.v0.PerFieldMetadata;
import com.gazelle.java.javaparser.v0.PerMethodMetadata;
import com.google.common.base.Joiner;
import com.google.common.collect.ImmutableSet;
import com.google.common.collect.Iterables;
import io.grpc.Server;
import io.grpc.ServerBuilder;
import io.grpc.Status;
import io.grpc.StatusRuntimeException;
import io.grpc.protobuf.services.ProtoReflectionService;
import io.grpc.stub.StreamObserver;
import java.io.File;
import java.io.IOException;
import java.io.OutputStream;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.nio.file.Paths;
import java.security.DigestOutputStream;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.HashSet;
import java.util.LinkedHashSet;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.SortedSet;
import java.util.concurrent.TimeUnit;
import java.util.function.Supplier;
import java.util.jar.Attributes;
import java.util.jar.JarFile;
import java.util.stream.Collectors;
import javax.annotation.Nullable;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

public class GrpcServer {
  private static final Logger logger = LoggerFactory.getLogger(GrpcServer.class);

  private final Path serverPortFilePath;
  private final TimeoutHandler timeoutHandler;
  private final Server server;
  private final GrpcService service;

  /** Create a BuildFileGenerator server using serverBuilder as a base and features as data. */
  public GrpcServer(Path serverPortFilePath, Path workspace, TimeoutHandler timeoutHandler) {
    this.serverPortFilePath = serverPortFilePath;
    this.timeoutHandler = timeoutHandler;
    this.service = new GrpcService(workspace, timeoutHandler);
    ServerBuilder serverBuilder = ServerBuilder.forPort(0);
    this.server =
        serverBuilder
            .addService(service)
            .addService(new LifecycleService())
            .addService(ProtoReflectionService.newInstance())
            .build();
  }

  /** Start serving requests. */
  public void start() throws IOException {
    server.start();

    // Atomically write our server port to a file so that a reading process can't do a partial read.
    Path tmpPath = serverPortFilePath.resolveSibling(serverPortFilePath.getFileName() + ".tmp");
    Files.write(tmpPath, String.format("%d", server.getPort()).getBytes(StandardCharsets.UTF_8));
    Files.move(tmpPath, serverPortFilePath, ATOMIC_MOVE);

    logger.debug("Server started, listening on {}", server.getPort());
    Runtime.getRuntime()
        .addShutdownHook(
            new Thread() {
              @Override
              public void run() {
                timeoutHandler.cancelOutstandingAndStopScheduling();
                try {
                  GrpcServer.this.stop();
                } catch (InterruptedException e) {
                  e.printStackTrace(System.err);
                }
              }
            });
  }

  /** Stop serving requests and shutdown resources. */
  public void stop() throws InterruptedException {
    try {
      server.shutdownNow().awaitTermination(30, TimeUnit.SECONDS);
    } finally {
      service.close();
    }
  }

  /** Await termination on the main thread since the grpc library uses daemon threads. */
  public void blockUntilShutdown() throws InterruptedException {
    server.awaitTermination();
  }

  static String parserIdentity(List<Path> classpath, String runtime) throws IOException {
    try {
      MessageDigest identity = MessageDigest.getInstance("SHA-256");
      identity.update(runtime.getBytes(StandardCharsets.UTF_8));
      for (Path file : classpath) {
        if (!Files.isRegularFile(file)) {
          throw new IOException("Cannot fingerprint parser classpath entry: " + file);
        }
        MessageDigest contents = MessageDigest.getInstance("SHA-256");
        try (var input = Files.newInputStream(file)) {
          input.transferTo(new DigestOutputStream(OutputStream.nullOutputStream(), contents));
        }
        identity.update(contents.digest());
      }
      return formatHex(identity.digest());
    } catch (NoSuchAlgorithmException ex) {
      throw new IllegalStateException(ex);
    }
  }

  private static String formatHex(byte[] bytes) {
    char[] hexDigits = "0123456789abcdef".toCharArray();
    char[] out = new char[bytes.length * 2];
    for (int i = 0; i < bytes.length; i++) {
      int value = bytes[i] & 0xff;
      out[i * 2] = hexDigits[value >>> 4];
      out[i * 2 + 1] = hexDigits[value & 0x0f];
    }
    return new String(out);
  }

  static List<Path> resolveClasspathFiles(String classPath) throws IOException {
    Set<Path> visited = new HashSet<>();
    Set<Path> files = new LinkedHashSet<>();
    for (String entry : classPath.split(File.pathSeparator)) {
      if (!entry.isEmpty()) {
        addClasspathFile(Path.of(entry), visited, files);
      }
    }
    return new ArrayList<>(files);
  }

  private static void addClasspathFile(Path path, Set<Path> visited, Set<Path> files)
      throws IOException {
    Path file = path.toAbsolutePath().normalize();
    // JAR manifests can name optional dependencies that the JVM skips when absent.
    if (!Files.exists(file) || !visited.add(file)) {
      return;
    }
    if (!Files.isRegularFile(file)) {
      files.add(file);
      return;
    }
    // Java launchers can hide dependencies behind a transient manifest-only classpath JAR.
    List<Path> dependencies;
    boolean manifestOnlyClasspathJar;
    try (var jar = new JarFile(file.toFile())) {
      dependencies = manifestClassPathEntries(jar, file);
      manifestOnlyClasspathJar = !dependencies.isEmpty() && isManifestOnlyJar(jar);
    }
    if (!manifestOnlyClasspathJar) {
      files.add(file);
    }
    for (Path dependency : dependencies) {
      addClasspathFile(dependency, visited, files);
    }
  }

  private static List<Path> manifestClassPathEntries(JarFile jar, Path jarFile) throws IOException {
    var manifest = jar.getManifest();
    if (manifest == null) {
      return List.of();
    }
    String classPath = manifest.getMainAttributes().getValue(Attributes.Name.CLASS_PATH);
    if (classPath == null || classPath.trim().isEmpty()) {
      return List.of();
    }
    List<Path> dependencies = new ArrayList<>();
    for (String dependency : classPath.trim().split("\\s+")) {
      dependencies.add(Path.of(jarFile.toUri().resolve(dependency)));
    }
    return dependencies;
  }

  private static boolean isManifestOnlyJar(JarFile jar) {
    var entries = jar.entries();
    while (entries.hasMoreElements()) {
      var entry = entries.nextElement();
      if (!entry.isDirectory() && !JarFile.MANIFEST_NAME.equals(entry.getName())) {
        return false;
      }
    }
    return true;
  }

  static class GrpcService extends JavaParserGrpc.JavaParserImplBase implements AutoCloseable {

    private final Path workspace;
    private final TimeoutHandler timeoutHandler;
    private final ClasspathParser javaParser = new ClasspathParser();
    private final Supplier<KtParser> kotlinParserFactory;
    private KtParser kotlinParser;
    private boolean closed;

    GrpcService(Path workspace, TimeoutHandler timeoutHandler) {
      this(workspace, timeoutHandler, KtParser::new);
    }

    GrpcService(
        Path workspace, TimeoutHandler timeoutHandler, Supplier<KtParser> kotlinParserFactory) {
      this.workspace = workspace;
      this.timeoutHandler = timeoutHandler;
      this.kotlinParserFactory = kotlinParserFactory;
    }

    // Kotlin's PSI environment is shared between requests, but is not thread-safe.
    private synchronized ParsedPackageData parseKotlin(List<Path> files) {
      if (closed) {
        throw new IllegalStateException("Kotlin parser service is closed");
      }
      if (kotlinParser == null) {
        kotlinParser = kotlinParserFactory.get();
      }
      return kotlinParser.parseClasses(files);
    }

    @Override
    public synchronized void close() {
      if (!closed) {
        closed = true;
        if (kotlinParser != null) {
          kotlinParser.close();
        }
      }
    }

    @Override
    public void getCacheIdentity(
        GetCacheIdentityRequest request,
        StreamObserver<GetCacheIdentityResponse> responseObserver) {
      timeoutHandler.startedRequest();
      try {
        List<Path> classpath = resolveClasspathFiles(System.getProperty("java.class.path", ""));
        String runtime =
            Arrays.stream(
                    new String[] {
                      "java.runtime.version",
                      "java.vendor",
                      "java.vm.name",
                      "os.arch",
                      "file.encoding",
                      "user.language",
                      "user.country"
                    })
                .map(name -> name + "=" + System.getProperty(name, ""))
                .collect(Collectors.joining("\n"));
        responseObserver.onNext(
            GetCacheIdentityResponse.newBuilder()
                .setIdentity(parserIdentity(classpath, runtime))
                .build());
        responseObserver.onCompleted();
      } catch (Exception ex) {
        responseObserver.onError(
            Status.UNAVAILABLE.withCause(ex).withDescription(ex.toString()).asRuntimeException());
      } finally {
        timeoutHandler.finishedRequest();
      }
    }

    @Override
    public void parsePackage(
        ParsePackageRequest request, StreamObserver<Package> responseObserver) {
      timeoutHandler.startedRequest();

      try {
        responseObserver.onNext(getImports(request));
        responseObserver.onCompleted();
      } catch (IOException ex) {
        responseObserver.onError(
            Status.INVALID_ARGUMENT
                .withDescription(ex.getMessage())
                .withCause(ex)
                .asRuntimeException());
      } catch (Exception ex) {
        responseObserver.onError(ex);
      } finally {
        timeoutHandler.finishedRequest();
      }
    }

    @Override
    public void parseJavaPackages(
        ParseJavaPackagesRequest request,
        StreamObserver<ParseJavaPackagesResponse> responseObserver) {
      timeoutHandler.startedRequest();
      try (ClasspathParser.Batch batch = javaParser.openBatch()) {
        var response = ParseJavaPackagesResponse.newBuilder();
        for (ParsePackageRequest pkg : request.getPackagesList()) {
          try {
            if (pkg.getFilesList().stream().anyMatch(file -> !file.endsWith(".java"))) {
              throw new IOException("Batch parsing only supports Java sources");
            }
            response.putPackages(pkg.getRel(), getImports(pkg, batch));
          } catch (Exception ex) {
            // An excluded source may be malformed; ordinary parsing reports errors for selected
            // files.
            response.putErrors(pkg.getRel(), ex.toString());
          }
        }
        responseObserver.onNext(response.build());
        responseObserver.onCompleted();
      } catch (IOException ex) {
        responseObserver.onError(
            Status.INTERNAL.withDescription(ex.getMessage()).withCause(ex).asRuntimeException());
      } finally {
        timeoutHandler.finishedRequest();
      }
    }

    private Package getImports(ParsePackageRequest request) throws IOException {
      return getImports(request, null);
    }

    private Package getImports(
        ParsePackageRequest request, @Nullable ClasspathParser.Batch javaBatch) throws IOException {
      List<String> files = new ArrayList<>();
      for (int i = 0; i < request.getFilesCount(); i++) {
        files.add(request.getFiles(i));
      }
      logger.debug("Working relative directory: {}", request.getRel());
      logger.debug("processing files: {}", files);

      Path directory = workspace.resolve(request.getRel());
      // TODO: Make this tidier.
      List<Path> kotlinFiles =
          files.stream()
              .filter(file -> file.endsWith(".kt"))
              .map(directory::resolve)
              .collect(Collectors.toList());
      List<String> javaFiles =
          files.stream().filter(file -> file.endsWith(".java")).collect(Collectors.toList());

      ParsedPackageData data = new ParsedPackageData();
      if (!kotlinFiles.isEmpty()) {
        try {
          ParsedPackageData kotlinData = parseKotlin(kotlinFiles);
          data.merge(kotlinData);
        } catch (Exception ex) {
          logger.error("Error parsing Kotlin files", ex);
          throw ex;
        }
      }

      if (!javaFiles.isEmpty()) {
        ParsedPackageData javaData =
            javaBatch != null
                ? javaBatch.parseClasses(directory, javaFiles)
                : javaParser.parseClasses(directory, javaFiles);
        data.merge(javaData);
      } else {
        logger.debug("No Java files to process, skipping Java parser");
      }

      // If we have no files to process, return empty package early
      if (kotlinFiles.isEmpty() && javaFiles.isEmpty()) {
        logger.debug("No files to process, returning empty package");
        return Package.newBuilder().setName("").build();
      }

      Set<String> packages = data.packages;
      if (packages.size() > 1) {
        throw new StatusRuntimeException(
            Status.INVALID_ARGUMENT.withDescription(
                String.format(
                    "Expected exactly one java package, but saw %d: %s",
                    packages.size(), Joiner.on(", ").join(packages))));
      } else if (packages.isEmpty()) {
        logger.info(
            "Set of classes in {} has no package", Paths.get(request.getRel()).toAbsolutePath());
        packages = ImmutableSet.of("");
      }
      logger.debug("Got package: {}", Iterables.getOnlyElement(packages));
      logger.debug("Got used types: {}", data.usedTypes);
      logger.debug(
          "Got used packages without specific types: {}", data.usedPackagesWithoutSpecificTypes);

      Builder packageBuilder =
          Package.newBuilder()
              .setName(Iterables.getOnlyElement(packages))
              .addAllImportedClasses(data.usedTypes)
              .addAllExportedClasses(data.exportedTypes)
              .addAllInternalClasses(data.internalTypes)
              .addAllAmbiguousInternalClasses(data.ambiguousInternalTypes)
              .setHasInternalDeclarations(data.hasInternalDeclarations)
              .addAllDeclaredClasses(data.declaredTypes)
              .addAllImportedPackagesWithoutSpecificClasses(data.usedPackagesWithoutSpecificTypes)
              .addAllWildcardImports(data.wildcardImports)
              .addAllMains(data.mainClasses);
      for (Map.Entry<String, PerClassData> classEntry : data.perClassData.entrySet()) {
        PerClassMetadata.Builder perClassMetadata =
            PerClassMetadata.newBuilder()
                .addAllAnnotationClassNames(classEntry.getValue().annotations);
        for (Map.Entry<String, SortedSet<String>> methodEntry :
            classEntry.getValue().perMethodAnnotations.entrySet()) {
          perClassMetadata.putPerMethodMetadata(
              methodEntry.getKey(),
              PerMethodMetadata.newBuilder()
                  .addAllAnnotationClassNames(methodEntry.getValue())
                  .build());
        }
        for (Map.Entry<String, SortedSet<String>> fieldEntry :
            classEntry.getValue().perFieldAnnotations.entrySet()) {
          perClassMetadata.putPerFieldMetadata(
              fieldEntry.getKey(),
              PerFieldMetadata.newBuilder()
                  .addAllAnnotationClassNames(fieldEntry.getValue())
                  .build());
        }
        packageBuilder.putPerClassMetadata(classEntry.getKey(), perClassMetadata.build());
      }

      return packageBuilder.build();
    }
  }
}
