package gazelle

import (
	"context"
	"maps"
	"os"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/javaconfig"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/compilation"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/java_export_index"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/javaparser"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/logconfig"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/maven"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/sorted_multiset"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/bazelbuild/bazel-gazelle/config"
	"github.com/bazelbuild/bazel-gazelle/language"
	"github.com/bazelbuild/bazel-gazelle/merger"
	"github.com/bazelbuild/bazel-gazelle/rule"
	bzl "github.com/bazelbuild/buildtools/build"
	"github.com/rs/zerolog"
)

// javaLang is a language.Language implementation for Java.
type javaLang struct {
	*Configurer
	language.BaseLifecycleManager
	*Resolver

	parser        *javaparser.Runner
	logger        zerolog.Logger
	javaLogLevel  string
	mavenResolver maven.Resolver

	// Gazelle visits children before aggregate roots, which select their own facts.
	sourceFacts map[string]compilation.SourceFacts

	// BUILD files retain package boundaries even when their JVM libraries move.
	buildFiles map[string]*rule.File

	// javaExportIndex holds information about java_export targets and which symbols they make available.
	javaExportIndex *java_export_index.JavaExportIndex

	// classExportCache maps rule labels to their exported classes and testonly status.
	// Used for class-level resolution when package resolution is ambiguous.
	// Key is the stringified label (e.g., "//pkg:name").
	classExportCache map[string]classExportInfo

	// kotlinLibraries holds the stringified label ("//pkg:name") of every generated
	// kt_jvm_library. The resolver reads it to move a target's same-module deps into
	// `associates` (Kotlin friends), so module-wide `internal` survives the fine-grained split.
	kotlinLibraries map[string]bool

	// hasHadErrors triggers the extension to fail at destroy time.
	//
	// this is used to return != 0 when some errors during the generation were
	// raised that will create invalid build files.
	hasHadErrors bool

	// fatalHook overrides fatal exit in tests without relying on zerolog globals.
	fatalHook func()
}

// classExportInfo holds the exported classes and testonly status for a rule.
type classExportInfo struct {
	classes  []types.ClassName
	testonly bool
}

func (l *javaLang) fatalMsg(msg string) {
	if l.fatalHook != nil {
		l.logger.Error().Msg(msg)
		l.fatalHook()
		return
	}
	l.logger.Fatal().Msg(msg)
}

func NewLanguage() language.Language {
	goLevel, javaLevel := logconfig.LogLevel()

	var logger zerolog.Logger
	if os.Getenv("GAZELLE_JAVA_LOG_FORMAT") == "json" {
		logger = zerolog.New(os.Stderr)
	} else {
		logger = zerolog.New(zerolog.ConsoleWriter{Out: os.Stderr})
	}

	if os.Getenv("GAZELLE_JAVA_LOG_TIMESTAMP") != "false" {
		logger = logger.With().Timestamp().Logger()
	}

	if os.Getenv("GAZELLE_JAVA_LOG_CALLER") != "false" {
		logger = logger.With().Caller().Logger()
	}

	logger = logger.Level(goLevel)

	logger.Debug().Msg("creating java language")

	l := javaLang{
		logger:           logger,
		javaLogLevel:     javaLevel,
		sourceFacts:      make(map[string]compilation.SourceFacts),
		buildFiles:       make(map[string]*rule.File),
		javaExportIndex:  java_export_index.NewJavaExportIndex(languageName, logger),
		classExportCache: make(map[string]classExportInfo),
		kotlinLibraries:  make(map[string]bool),
	}

	l.logger = l.logger.Hook(shutdownServerOnFatalLogHook{
		l: &l,
	})

	l.Configurer = NewConfigurer(&l)
	l.Resolver = NewResolver(&l)

	return &l
}

// kindAttrs lists what a JVM kind manages beyond the attributes every kind shares.
type kindAttrs struct{ nonEmpty, mergeable, resolve []string }

// jvmKindInfo gives every JVM kind the same baseline, so an attribute such as plugins
// can't be managed for some kinds and silently preserved as stale on others.
func jvmKindInfo(extra kindAttrs) rule.KindInfo {
	return rule.KindInfo{
		NonEmptyAttrs:  attrSet(extra.nonEmpty, "deps", "srcs"),
		MergeableAttrs: attrSet(extra.mergeable, "srcs"),
		ResolveAttrs:   attrSet(extra.resolve, "deps", "plugins"),
	}
}

func attrSet(extra []string, shared ...string) map[string]bool {
	attrs := make(map[string]bool)
	for _, group := range [][]string{extra, shared} {
		for _, attr := range group {
			attrs[attr] = true
		}
	}
	return attrs
}

var kindWithRuntimeDeps = jvmKindInfo(kindAttrs{
	nonEmpty: []string{"runtime_deps"},
	resolve:  []string{"runtime_deps"},
})

// associates and module_name are populated while resolving a generated
// java_test_suite, and must be managed together because rules_kotlin rejects
// both. Keep them suite-specific: java_binary and the concrete Java test kinds
// do not accept these attributes.
var javaTestSuiteKind = jvmKindInfo(kindAttrs{
	resolve: []string{"associates", "module_name", "runtime_deps"},
})

var kindWithoutRuntimeDeps = jvmKindInfo(kindAttrs{})

var javaLibraryKind = jvmKindInfo(kindAttrs{
	nonEmpty: []string{"exports"},
	resolve:  []string{"exports", "runtime_deps"},
})

var javaExportKind = jvmKindInfo(kindAttrs{
	nonEmpty: []string{"exports", "runtime_deps"},
	resolve:  []string{"exports", "runtime_deps"},
})

var kotlinLibraryKind = jvmKindInfo(kindAttrs{
	nonEmpty: []string{"exports"},
	// associates and module_name are populated in the resolve phase
	// (populateProductionAssociatesAttr); manage them so re-runs keep them in sync instead
	// of preserving a stale value.
	mergeable: []string{"associates", "module_name"},
	resolve:   []string{"associates", "exports", "module_name", "runtime_deps"},
})

var pkgFilesKind = rule.KindInfo{
	NonEmptyAttrs:  map[string]bool{"srcs": true},
	MergeableAttrs: map[string]bool{"srcs": true},
}

var kindSpecs = map[string]kindSpec{
	"alias": {info: rule.KindInfo{
		NonEmptyAttrs:  map[string]bool{"actual": true},
		MergeableAttrs: map[string]bool{"actual": true, "deprecation": true, "testonly": true, "visibility": true},
	}},
	"java_binary":        {info: kindWithRuntimeDeps},
	"java_junit5_test":   {info: kindWithRuntimeDeps},
	"java_library":       {info: javaLibraryKind, roles: roleJvmLibrary | roleSourceLibrary},
	"java_export":        {info: javaExportKind, roles: roleJvmLibrary | roleExport},
	"java_test":          {info: kindWithRuntimeDeps},
	"java_test_suite":    {info: javaTestSuiteKind, roles: roleTestSuite},
	"java_proto_library": {info: kindWithoutRuntimeDeps, roles: roleJvmLibrary | roleProto},
	"java_grpc_library":  {info: kindWithoutRuntimeDeps, roles: roleJvmLibrary | roleProto},
	"kt_jvm_library":     {info: kotlinLibraryKind, roles: roleJvmLibrary | roleSourceLibrary | roleKotlin},
	"kt_jvm_export":      {info: kotlinLibraryKind, roles: roleJvmLibrary | roleExport | roleKotlin},
	"pkg_files":          {info: pkgFilesKind},
}

func configFor(c *config.Config, pkg string) *javaconfig.Config {
	if c == nil {
		return nil
	}
	cfgs, _ := c.Exts[languageName].(javaconfig.Configs)
	return cfgs[pkg]
}

func (l *javaLang) Kinds() map[string]rule.KindInfo {
	kinds := make(map[string]rule.KindInfo, len(kindSpecs))
	for kind, spec := range kindSpecs {
		info := spec.info
		if spec.roles&roleSourceLibrary != 0 {
			info.ResolveAttrs = maps.Clone(info.ResolveAttrs)
			info.ResolveAttrs["visibility"] = true
		}
		kinds[kind] = info
	}

	for _, wrapper := range l.Configurer.annotationToWrapper {
		kinds[wrapper.symbol] = kindWithRuntimeDeps
	}

	return kinds
}

var baseJavaLoads = []rule.LoadInfo{
	{
		Name: "@grpc-java//:java_grpc_library.bzl",
		Symbols: []string{
			"java_grpc_library",
		},
	},
	{
		Name: "@rules_java//java:defs.bzl",
		Symbols: []string{
			"java_binary",
			"java_library",
			"java_proto_library",
			"java_test",
		},
	},
	{
		Name: "@contrib_rules_jvm//java:defs.bzl",
		Symbols: []string{
			"java_junit5_test",
			"java_test_suite",
			"java_export",
		},
	},
	{
		Name: "@rules_pkg//pkg:mappings.bzl",
		Symbols: []string{
			"pkg_files",
		},
	},
	{
		Name: "@rules_kotlin//kotlin:jvm.bzl",
		Symbols: []string{
			"kt_jvm_library",
		},
	},
}

func (l *javaLang) Loads() []rule.LoadInfo {
	if len(l.Configurer.annotationToWrapper) == 0 {
		return baseJavaLoads
	}

	s := sorted_multiset.NewSortedMultiSet[string, string]()
	for _, li := range baseJavaLoads {
		for _, symbol := range li.Symbols {
			s.Add(li.Name, symbol)
		}
	}

	for _, wrapper := range l.Configurer.annotationToWrapper {
		s.Add(wrapper.from, wrapper.symbol)
	}

	var loads []rule.LoadInfo
	for _, name := range s.Keys() {
		loads = append(loads, rule.LoadInfo{
			Name:    name,
			Symbols: s.SortedValues(name),
		})
	}
	return loads
}

func (l *javaLang) Fix(c *config.Config, f *rule.File) {
	// We can't put this code in `GenerateRule`, because it doesn't parse the BUILD file at that point,
	// so we can't identify the `java_export`s already in the file.
	// And we can't do it at `Imports()` time, because we need to hook into `DoneGeneratingRules`
	// to know when to populate l.javaExportIndex.
	packageConfig := c.Exts[languageName].(javaconfig.Configs)[f.Pkg]
	if packageConfig != nil && packageConfig.ResolveToJavaExports() {
		for _, r := range f.Rules {
			if isJavaExportBoundary(c, r) {
				l.javaExportIndex.RecordJavaExport(r, f)
			}
		}
	}
}

func isJavaExportBoundary(c *config.Config, r *rule.Rule) bool {
	if isKindOrMappedKind(c, r.Kind(), "java_export") {
		return true
	}
	return hasNoSources(r) && isKindOrMappedKind(c, r.Kind(), "kt_jvm_export")
}

func hasNoSources(r *rule.Rule) bool {
	srcs := r.Attr("srcs")
	if srcs == nil {
		return true
	}
	list, ok := srcs.(*bzl.ListExpr)
	return ok && len(list.List) == 0
}

func isKindOrMappedKind(c *config.Config, kind, baseKind string) bool {
	mappedBaseKind := mappedKind(c, baseKind)
	return mappedBaseKind != "" && mappedKind(c, kind) == mappedBaseKind
}

func mappedKind(c *config.Config, kind string) string {
	seen := map[string]bool{kind: true}
	for {
		replacement, ok := c.KindMap[kind]
		if !ok || replacement.KindName == kind {
			return kind
		}
		if seen[replacement.KindName] {
			return ""
		}
		kind = replacement.KindName
		seen[kind] = true
	}
}

func (l *javaLang) DoneGeneratingRules() {
	if l.parser != nil {
		l.parser.WaitForPrefetch()
		l.parser.FlushCache()
		l.parser.ServerManager().Shutdown()
	}
	l.javaExportIndex.FinalizeIndex()
	if l.hasHadErrors {
		l.logger.Fatal().Msg("the java extension encountered errors that will create invalid build files")
	}
}

func (l *javaLang) AfterResolvingDeps(_ context.Context) {
	if l.hasHadErrors {
		l.logger.Fatal().Msg("the java extension encountered errors that will create invalid build files")
	}
	for path, file := range l.Resolver.obsoleteBuildFiles {
		if obsoleteBuildFileOnlyCommentsAndLoads(file) {
			merger.FixLoads(file, l.knownLoadsForConfig(l.Resolver.obsoleteBuildConfigs[path]))
		}
		if !obsoleteBuildFileIsEmpty(file) {
			continue
		}
		// In Gazelle versions where FixLoads and emit run after AfterResolvingDeps,
		// syncing file.Content prevents emit from re-creating the deleted file.
		file.Content = file.Format()
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			l.logger.Fatal().Err(err).Msg("could not delete obsolete build file")
		}
	}
}

func (l *javaLang) knownLoadsForConfig(c *config.Config) []rule.LoadInfo {
	if c == nil {
		return l.Loads()
	}
	return loadsWithKindMap(l.Loads(), c.KindMap)
}

func (l *javaLang) recordObsoleteBuildFile(file *rule.File, c *config.Config, empty []*rule.Rule) {
	jr := l.Resolver
	if jr.obsoleteBuildFiles == nil {
		jr.obsoleteBuildFiles = make(map[string]*rule.File)
	}
	if jr.obsoleteBuildConfigs == nil {
		jr.obsoleteBuildConfigs = make(map[string]*config.Config)
	}
	if jr.obsoleteBuildEmpty == nil {
		jr.obsoleteBuildEmpty = make(map[string][]*rule.Rule)
	}
	jr.obsoleteBuildFiles[file.Path] = file
	jr.obsoleteBuildConfigs[file.Path] = c
	// Snapshot kind/name pairs before Gazelle mutates empty rule kinds in place.
	cloned := make([]*rule.Rule, len(empty))
	for i, r := range empty {
		cloned[i] = rule.NewRule(r.Kind(), r.Name())
	}
	jr.obsoleteBuildEmpty[file.Path] = cloned
}

func obsoleteBuildFileOnlyCommentsAndLoads(file *rule.File) bool {
	file.Sync()
	for _, statement := range file.File.Stmt {
		switch statement.(type) {
		case *bzl.CommentBlock, *bzl.LoadStmt:
		default:
			return false
		}
	}
	return true
}

func loadsWithKindMap(base []rule.LoadInfo, kindMap map[string]config.MappedKind) []rule.LoadInfo {
	if len(kindMap) == 0 {
		return base
	}
	out := make([]rule.LoadInfo, len(base))
	for i, li := range base {
		out[i] = rule.LoadInfo{
			Name:    li.Name,
			Symbols: append([]string(nil), li.Symbols...),
		}
	}
	for _, mapped := range kindMap {
		if mapped.KindLoad == "" {
			continue
		}
		merged := false
		for i := range out {
			if out[i].Name == mapped.KindLoad {
				out[i].Symbols = append(out[i].Symbols, mapped.KindName)
				merged = true
				break
			}
		}
		if !merged {
			out = append(out, rule.LoadInfo{
				Name:    mapped.KindLoad,
				Symbols: []string{mapped.KindName},
			})
		}
	}
	return out
}

func obsoleteBuildFileIsEmpty(file *rule.File) bool {
	file.Sync()
	for _, statement := range file.File.Stmt {
		if _, comment := statement.(*bzl.CommentBlock); !comment {
			return false
		}
	}
	return true
}

type shutdownServerOnFatalLogHook struct {
	l *javaLang
}

func (s shutdownServerOnFatalLogHook) Run(e *zerolog.Event, level zerolog.Level, message string) {
	if s.l.parser == nil {
		return
	}
	if level != zerolog.FatalLevel {
		return
	}
	s.l.parser.ServerManager().Shutdown()
}
