# Gazelle Java extension

This provides a  [Gazelle][] extension to generate build files for Java projects.

## Usage
In the `WORKSPACE` file set up the rules_jvm correctly:
```starlark
load("@contrib_rules_jvm//:repositories.bzl", "contrib_rules_jvm_deps", "contrib_rules_jvm_gazelle_deps")

contrib_rules_jvm_deps()

contrib_rules_jvm_gazelle_deps()

load("@contrib_rules_jvm//:setup.bzl", "contrib_rules_jvm_setup")

contrib_rules_jvm_setup()

load("@contrib_rules_jvm//:gazelle_setup.bzl", "contrib_rules_jvm_gazelle_setup")

contrib_rules_jvm_gazelle_setup()
```

In the top level `BUILD.bazel` file, setup Gazelle to use gazelle-languages binary:

```starlark
load("@gazelle//:def.bzl", "DEFAULT_LANGUAGES", "gazelle", "gazelle_binary")

# gazelle:prefix github.com/your/project
gazelle(
    name = "gazelle",
    gazelle = ":gazelle_bin",
)

gazelle_binary(
    name = "gazelle_bin",
    languages = DEFAULT_LANGUAGES + [
        "@contrib_rules_jvm//java/gazelle",
    ],
)
```

Make sure you have everything setup properly by building the gazelle binary:
`bazel build //:gazelle_bin`

To generate BUILD files:

```bash
# Run Gazelle with the java extension
bazel run //:gazelle
```

## Requirements

This gazelle plugin requires Go 1.18 or above.

## Configuration options

This Gazelle extension supports some configuration options, which are enabled by
adding comments to your root `BUILD.bazel` file. For example, to set
`java_maven_install_file`, you would add the following to your root
`BUILD.bazel` file:

```starlark
# gazelle:java_maven_install_file project/main_maven_install.json
```

### Several Maven installs

A subtree that builds against another Maven install sets both directives in
its own `BUILD.bazel`, and one Gazelle run resolves each directory against its
own install:

```starlark
# gazelle:java_maven_install_file subproject/maven_sub_install.json
# gazelle:java_maven_repository_name maven_sub
```

Each install's lock file is read once per run.

See [javaconfig/config.go](javaconfig/config.go) for a list of configuration
options and their documentation.

Additionally, some configuration can only be done by flag. See the
`RegisterFlags` function in [configure.go](configure.go) for a list of these
options.

## Parser cache

Java and Kotlin parsing results are cached between runs. The cache stores compressed
package metadata, keyed by source contents, the exact file selection and order,
the parser and its dependencies, the Java runtime and the Gazelle executable.
Identical inputs at the same relative paths can reuse entries across clones and
worktrees. The checkout's absolute path is not part of the cache key.
Changing BUILD directives or dependencies still reruns generation and resolution.
Errors are not cached, and unreadable or damaged cache data falls back to parsing.

The default disk budget is **32 MiB** across repositories and parser versions.
A packed snapshot uses at most half the budget, reserving the other half for atomic
replacement. Least recently used entries are evicted when saving the snapshot;
oversized entries are skipped. Concurrent writers use an OS lock, and a busy cache
does not block generation. Cached metadata stays local under the operating system's
user cache directory, in `gazelle-jvm`.

- `-java-parser-cache-size=N` sets the disk budget in MiB; `0` disables the cache.
- `-java-parser-cache-dir=PATH` selects a dedicated cache directory.

The first run populates the cache. Later runs still read and hash source files, but
only cache misses need parsing. Deleting the cache is safe.

## Source code restrictions and limitations

Currently, the gazelle plugin makes the following assumptions about the code it's generating BUILD files for:
1. All code lives in a non-empty package. Source files must have a `package` declaration, and classes depended on all themselves have a `package` declaration.
1. Packages only exist in one place. Two different directories or dependencies may not contain classes which belong in the same package. The exception to this is that for each package, there may be a single test directory which uses the same package as that package's non-test directory.
1. There are no circular dependencies that extend beyond a single package. If these are present, and can't easily be removed, you may want to set `# gazelle:java_module_granularity module` in the BUILD file containing the parent-most class in the dependency cycle, which may fix the problem, but will slow down your builds. Ideally, remove dependency cycles.
1. Non-test code doesn't depend on test code.
1. Non-test code used by one package of tests either lives in the same directory as those tests, or lives in a non-test-code directory. We also detect non-test code used from another test package, if that other package doesn't have a corresponding non-test code directory, but require you to manually set the visibility on the depended-on target, because this is an unexpected set-up.
1. Package names and class/interface names follow standard java conventions; that is: package names are all lower-case, and class and interface names start with Upper Case letters.
1. Code doesn't use types which it doesn't name _only_ through unnamed means, across multiple calls. For example, if some code calls `x.foo().bar()` where the return type of `foo` is defined in another target, and the calling code explicitly uses a type from that target somewhere else. In the case of `x.foo()`, we add exports so that the caller will have access to the return type of `foo()`, but do not track dependencies on the return types across _multiple_ calls.

   This limitation could be lifted, but would require us to export all _transitively_ used symbols from every function. This would serve to add direct dependencies between lots of targets, which can slow down compilation and reduce cache hits.

   In our experience, this kind of code is rare in Java - most code tends to either introduce intermediate variables (at which point the type gets used and we detect that a dependency needs to be added), or tends to already use the targets containing the intermediate types somewhere else (at which point the dependency will already exist), but we're open to discussion about this heuristic if it poses problems for a real-world codebase.

If these assumptions are violated, the rest of the generation should still function properly, but the specific files which violate the assumptions (or depend on files which violate the assumptions) will not get complete results. We strive to emit warnings when this happens.

Test-only support outside recognised test directories, such as `testFixtures`, must
set `# gazelle:java_testonly true` in its source-set root BUILD file. Alternatively,
preserve an existing flag with `testonly = True, # keep`. In module and SCC modes,
Gazelle may clear an unkept flag when the source plan identifies a production
library. Imports resolve later, so dependencies on test-only providers do not
automatically preserve that flag. Explicit configuration is required even when
the provider is selected by a resolve directive or another Gazelle extension.

A `java_export` or `kt_jvm_export` whose name matches the configured library name
owns its JVM source subtree, stopping at nested exports. Ownership includes whole
strongly connected components, regardless of compilation granularity; an SCC
crossing export boundaries is an error. Gazelle maintains `srcs`, `deps` and
`exports`, including packages that nothing else imports. Nested exports are
referenced only through actual source dependencies. Use a different target name
or `# keep` for a manually maintained export.

Local sources compile in a separate `<export-name>-sources` library, which the
export aggregates. This lets descendants depend on those classes without creating
a cycle through the aggregate. Explicit runtime dependencies are preserved.

Publications containing Kotlin code declare stdlib as a runtime dependency, even
when there are no source imports. Stdlib types in their public API promote it to
an export, giving Maven consumers compile scope. Generated runtime entries carry
`# gazelle:generated kotlin_stdlib` so source and Maven repository changes can
remove them without discarding explicit runtime dependencies.

Dependency resolution prefers a publication for declarations bundled into its
`project_jar`. This includes unpublished transitive `deps`, `exports` and
`runtime_deps`, even outside its source tree. Separately published dependencies,
Maven-tagged libraries, compile-only libraries and deployment exclusions keep
their own providers. For example, exporting JUnit from a library does not redirect
unrelated JUnit imports through that library. Shared bundled libraries retain
their original provider when more than one publication includes them, unless one
of those publications owns the library's subtree.

Gazelle infers jar contents from the indexed BUILD rules and fresh source imports;
it does not run Bazel analysis. Unknown external providers and publications with
non-literal `deploy_env` exclusions do not acquire automatic ownership.

To forward an API through its implementation, add a directive in the
implementation's BUILD file:

```starlark
# gazelle:java_forward_api implementation //foo/api
java_export(name = "implementation", maven_coordinates = "example:implementation:1")
```

The first argument names a JVM export in this BUILD file. The second is a provider
label, resolved relative to this package. Repeat the directive for additional
APIs. Gazelle adds each provider to the publication's generated `exports` and
prefers the publication for that provider's own declarations, including source
and generated libraries bundled in the API's jar. Separately published API
dependencies keep their own providers. Internal API edges
and implementation dependencies retain their original providers to avoid cycles.
Conflicting preferences for the same declarations are errors. The directive is
local to its BUILD file and works with mapped JVM export kinds.

Use `# gazelle:java_export_additional_kinds custom_jvm_library` to include JVM
libraries produced by other extensions, even when no sources import them. The
space-separated list is inherited; a child directive replaces it, and an empty
value clears it. These extensions must precede Java in the Gazelle language list
so their newly generated rules are available for aggregation. They retain control
of generation and dependency resolution; Java assigns ownership by Bazel package
and projects cross-resolver results through the owning export.

We are also aware of the following limitations. This list is not exhaustive, and is not intentional (i.e. if we can fix these limitations, we would like to):
1. Runtime dependencies are not detected (e.g. loading classes by reflection).

## Resources

A sourceset's `resources` directory (e.g. `src/main/resources` or `src/test/resources`, next to its `java` or `kotlin` directory) gets a `pkg_files` target named `resources` covering every file beneath it, except files hidden by `# gazelle:exclude` or `.bazelignore`. Directories with no remaining files get no target, and Gazelle removes existing references to them from `runtime_deps` and `resources`. Other entries in those attributes are kept. Generated libraries depend on the resources of their own sourceset, and tests (`java_test` and `java_test_suite`) depend on the resources of theirs:

- With `package` granularity, the resources directory also gets a `resources_lib` `java_library` wrapping the `pkg_files`, which each library or test adds to its `runtime_deps`.
- With `module` or `scc` granularity, the module's library and tests reference the `pkg_files` directly in their `resources` attribute: the library gets the resources of the module's production sourcesets, and the tests get those of its test sourcesets.

Set `# gazelle:java_generate_resources false` to turn this off, and `# gazelle:java_sourceset_root` to mark a sourceset that isn't detected automatically.

## Flags

The Java plugin for Gazelle adds the following flags to the command line options for Gazelle:

| **Name**                                      | **Default value**                                          |
|-----------------------------------------------|------------------------------------------------------------|
| java-annotation-to-attribute                  | none                                                       |
| Mapping of annotations (on test classes) to attributes which should be set for that test rule  Examples: com.example.annotations.FlakyTest=flaky=True com.example.annotations.SlowTest=timeout=\"long\"") |
| java-annotation-to-wrapper                    | none                                                       |
| Mapping of annotations (on test classes) to wrapper rules which should be used around the test rule.  
  Example: com.example.annotations.RequiresNetwork=@some//wrapper:file.bzl=requires_network")                |
| java-maven-install-file                       | "maven_install.json"                                       |
| Path of the maven_install.json file.                                                                       |
| maven-index-file                              | "maven_index.json"                                         |
| Path of the maven_index.json file generated by `rules_jvm_external`.                                       |
| java-batch-size                               | 512                                                        |
| Maximum Java packages per parser request; set to 0 to disable prefetch. |
| java-parser-workers                           | 0                                                          |
| Maximum concurrent parser requests. The default uses available logical CPUs, respecting affinity and inherited Linux container quotas. In-memory prefetch results live only for the current run; rule generation and export finalisation keep their existing ordering. |

Java sources are parsed directly with `javac` (`JavacTask`) from the parser's JDK.
In-memory prefetched results live only for the current run and are reused only when Gazelle
selects exactly the same Java files. Mixed-language packages can reuse completed Java results
when both languages report the same non-empty package; otherwise they use the combined parser.
Kotlin requests reuse one compiler environment per parser server and are serialised, parsing
current file contents into fresh metadata for each request. Neither the in-memory prefetch map
nor the Kotlin compiler environment retains state between runs; parsed package metadata is
persisted across runs by the [parser cache](#parser-cache) when enabled.

## Directives

Gazelle can be configured with directives, which are written as top-level comments in build files. Most options that can be set on the command line can also be set using directives. Some options can only be set with directives.

Directives apply in the directory where they are set and in subdirectories. This means, for example, if you set # gazelle:prefix in the build file in your project's root directory, it affects your whole project. If you set it in a subdirectory, it only affects rules in that subtree.

The following directives specific to the Java extension are recognized:

| **Directive**                                     | **Default value**                        |
|---------------------------------------------------|------------------------------------------|
| java_annotation_processor_plugin                  | none                                     |
| Maps an annotation class to its processor class: `# gazelle:java_annotation_processor_plugin com.example.Annotation com.example.Processor`. Annotations on Java and Kotlin sources are both considered, so a Kotlin KSP processor can be selected this way. A processor-class `# gazelle:resolve java com.example.Processor //tools:plugin` selects that plugin label directly and takes precedence over package resolution. Without a class override, package resolution supplies a base target and Gazelle appends the rules_jvm_external plugin suffix. |
| java_annotation_processor_extra_imports           | none                                     |
| Tells the code generator about extra imports to add when specific annotations are detected. Useful when annotation processors generate code that imports classes not present in the source. Format: `# gazelle:java_annotation_processor_extra_imports com.example.Annotation com.example.ExtraImport` |
| java_exclude_artifact                             | none                                     |
| Tells the resolver to disregard a given maven artifact. Used to resolve duplicate artifacts  |
| java_export_additional_kinds                       | none                                     |
| Space-separated additional JVM library kinds eligible for subtree aggregation, such as `custom_jvm_library`. Inherited by subdirectories; a child directive replaces the list, and an empty value clears it. |
| java_extension                                    | enabled                                  |
| Controls if this Java extension is enabled or not. Sub-packages inherit this value. Can be either "enabled" or "disabled". Defaults to "enabled".                                |
| java_generate_binary                              | True                                     |
| Controls if the generator adds `java_binary` targets to the build file. If set False, no `java_binary` targets are generated for the directories, defaults to True. |
| java_generate_proto                               | True                                     |
| Tells the code generator to generate `java_proto_library` (and `java_library`) rules when a `proto_library` rule is present. Defaults to True. |
| java_generate_proto_services                      | True                                     |
| Tells the code generator to generate `java_grpc_library` rules when a `proto_library` rule with services is present. Defaults to True. |
| java_generate_resources                           | True                                     |
| Tells the code generator to generate `pkg_files` rules for the resources directories, and to attach them to the libraries and tests of the same sourceset (see [Resources](#resources)). Can be either "true" or "false". Defaults to "true". |
| java_library_naming_convention                    | "{dirname}"                              |
| Controls the naming of `java_library` and `kt_jvm_library` targets. The value is a template string where `{dirname}` is replaced with the leaf directory name. For example, `lib_{dirname}` would generate a target named `lib_hello` in a directory called `hello`. Defaults to `{dirname}` (the directory name). |
| java_maven_install_file                           | "maven_install.json"                     |
| Controls where the maven_install.json file is located, and named.                            |
| java_maven_repository_name                        | "maven"                                  |
| Tells the code generator what the repository name that contains all maven dependencies is. Defaults to "maven" |
| java_module_granularity                           | "package"                                |
| Controls whether this Java module has a module granularity or a package granularity Package granularity builds a `java_library` or `java_test_suite` for eash directory (bazel). Module graularity builds a `java_library` or `java_test_suite` for a directory and all subdirectories. This can be useful for resolving dependency loops in closely releated code. Can be either "package" or "module", defaults to "package". |
| java_resolve_to_java_exports                      | True                                     |
| Prefer the JVM publication that bundles a provider's declarations, or an explicit `java_forward_api`, when resolving dependencies. Can be either "true" or "false". Defaults to "true". Child packages inherit their parent's value and may override it once. This controls dependency labels in the consuming package. |
| java_forward_api                                  | none                                     |
| An export target name and a provider label whose own declarations should resolve through that export. Adds the provider to generated `exports`. Repeatable and local to the BUILD file; see the example above. |
| java_sourceset_root                               | none                                     |
| Sourceset root explicitly marks a directory as the root of a sourceset. This provides a clear override to the auto-detection algorithm. Example: `# gazelle:java_sourceset_root my/custom/src` |
| java_strip_resources_prefix                       | none                                     |
| Strip resources prefix overrides the path-stripping behavior for resources. This is a direct way to specify the resource_strip_prefix for all resources in a directory. Example: `# gazelle:java_strip_resources_prefix my/data/config` |
| java_test_file_suffixes                           | none                                     |
| Indicates within a test directory which files are test classes vs utility classes, based on their basename. It should be set up to match the value used for `java_test_suite`'s `test_suffixes` attribute. Accepted values are a comma-delimited list of strings.            |
| java_testonly                                     | False                                    |
| Marks generated libraries in this directory and its children as test-only. Required for test-only support outside recognised test directories, unless the existing `testonly` flag is kept with `# keep`. Example: `# gazelle:java_testonly true`. |
| java_test_suite_naming_convention                 | "{dirname}"                              |
| Controls the naming of `java_test_suite` targets. The value is a template string where `{dirname}` is replaced with the leaf directory name. For example, `{dirname}_tests` would generate a target named `hello_tests` in a directory called `hello`. When set, the template is the complete name (no automatic `-tests` suffix in module mode). Defaults to `{dirname}` (or `{dirname}-tests` in module mode). |
| java_test_mode                                    | "suite"                                  |
| Within a test directory, "suite" generates a single `java_test_suite` when sources match `java_test_file_suffixes`. "file" generates one `java_test` per matching source and a library for helpers. Both modes generate a test-only `java_library` or `kt_jvm_library` when no sources match. Helper-only packages in suite mode retain `<suite>-test-lib` as a deprecated alias. Defaults to "suite". |
| jvm_kotlin_enabled                                | True                                     |
| Tells the code generator whether to support `kt_jvm_library` rules for Kotlin sources. Can be either "true" or "false". Defaults to "true". This requires importing the `@rules_kotlin` repository into your workspace if there are any Kotlin sources in the repo. |
| maven_index_file                                  | "maven_index.json"                       |
| Controls where the index file generated by `rules_jvm_external` is located, and named. Required for resolving Maven dependencies when using `rules_jvm_external` v4 lock files (which omit package listings). |

## Kotlin overload visibility

Internal-only top-level names couple their importers into the same Kotlin compilation.
When the parsed directory also declares a public overload of the same name, Gazelle
keeps the ordinary dependency without forcing internal coupling across distinct
known `java_export` publications. Within a publication, or when ownership is unknown,
it retains coupling so calls to internal overloads still compile. This includes
extension overloads. Imports contain no parameter or receiver signature, so the
Kotlin compiler checks access to the selected overload. Overloads in separate files
in the same directory are considered together.

## Resolving classes provided by other Gazelle extensions

Some Java classes are generated by other Gazelle extensions rather than by this
one — for example a Wire or third-party protobuf extension that emits Java/Kotlin
from `.proto` files. These often produce a *split package*: some classes of a Java
package come from the external extension's target, while hand-written sources in
the same package are built by a `java_library`/`kt_jvm_library` this extension
generates.

An external extension can contribute these resolutions at **class granularity** by
implementing Gazelle's [`resolve.CrossResolver`][crossresolver] interface and
answering fully-qualified class-name imports for the `java` language:

```go
func (e *myExtension) CrossResolve(c *config.Config, ix *resolve.RuleIndex, imp resolve.ImportSpec, lang string) []resolve.FindResult {
    if imp.Lang != "java" {
        return nil
    }
    // imp.Imp is a dotted fully-qualified class name, e.g. "com.example.foo.MyMessage"
    // (inner classes included, e.g. "com.example.foo.Outer.Inner").
    if target, ok := e.classToTarget[imp.Imp]; ok {
        return []resolve.FindResult{{Label: target}}
    }
    return nil
}
```

Register the extension in the same Gazelle binary as this one. Because this
extension intentionally keeps classes out of Gazelle's global rule index, every
class-level lookup falls through to registered `CrossResolver`s — so an external
provider is consulted even when an in-repo `java_library` already owns the
enclosing package. A `# gazelle:resolve` directive still takes precedence, and an
in-repo target that declares the class wins over a cross-resolver.

[crossresolver]: https://pkg.go.dev/github.com/bazelbuild/bazel-gazelle/resolve#CrossResolver

## Troubleshooting

If a single `BUILD` file contains several `# gazelle:resolve` directives for the
same import, Gazelle silently uses the last one. The Java extension logs a
warning naming the ignored and the used label so such mistakes are noticeable.
Directives in a subdirectory still override those inherited from a parent
without a warning.

If one forgets to run `bazel fetch @maven//...`, the code will complain and tell
you to run this command.

If one forgets to "Update the Maven mapping", they use out of date data for the
rules resolution, and the hash check will fail. An error is printed and the
resolution does not happen.

### Log level

The extension (and the Java parser it launches) log to stderr. To see more or
less output, set the `GAZELLE_LANGUAGES_JAVA_LOG_LEVEL` environment variable
when running Gazelle:

```bash
GAZELLE_LANGUAGES_JAVA_LOG_LEVEL=debug bazel run //:gazelle
```

The variable is read from the environment of the Gazelle process. `bazel run`
passes your shell environment through to the binary, so the above is enough.
If Gazelle is run as part of a `bazel test` (for example a test checking that
the build files are up to date), forward it with `--test_env`:

```bash
bazel test --test_env=GAZELLE_LANGUAGES_JAVA_LOG_LEVEL=debug //...
```

Accepted values (case-insensitive) are `trace`, `debug`, `info`, `warn`,
`error`, `fatal`, `panic`, `off` and `disabled`. The default is `info`. The
Java parser has no `fatal` or `panic` level, so those map to `error` there, and
`disabled` maps to `off`. Any other value makes Gazelle exit with an error.

## Contibutors documentation

The following are the targets of interest:

- `//java/gazelle` implements a Gazelle extension
- `//java/gazelle/private/javaparser/cmd/javaparser-wrapper` wraps the java
  parser with an activity tracker (to stop the parser) and an adapter to prevent
  self imports.
- `//java/src/com/github/bazel_contrib/contrib_rules_jvm/javaparser/generators:Main`
  is the java parser side process

The maven integration relies on using `rules_jvm_external` at least as new as
https://github.com/bazelbuild/rules_jvm_external/pull/716

[gazelle]: https://github.com/bazelbuild/bazel-gazelle
