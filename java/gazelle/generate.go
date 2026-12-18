package gazelle

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/javaconfig"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/compilation"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/java"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/javaparser"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/maven"
	privateproto "github.com/bazel-contrib/rules_jvm/java/gazelle/private/proto"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/provider"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/sorted_set"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/bazelbuild/bazel-gazelle/config"
	"github.com/bazelbuild/bazel-gazelle/label"
	"github.com/bazelbuild/bazel-gazelle/language"
	"github.com/bazelbuild/bazel-gazelle/language/proto"
	"github.com/bazelbuild/bazel-gazelle/merger"
	"github.com/bazelbuild/bazel-gazelle/rule"
	"github.com/bazelbuild/bazel-gazelle/walk"
	bzl "github.com/bazelbuild/buildtools/build"
	"github.com/rs/zerolog"
)

type javaFile struct {
	pathRelativeToBazelWorkspaceRoot string
	pkg                              types.PackageName
}

func (jf *javaFile) ClassName() *types.ClassName {
	name := filepath.Base(jf.pathRelativeToBazelWorkspaceRoot)
	if strings.HasSuffix(name, ".java") {
		name = strings.TrimSuffix(name, ".java")
	} else if strings.HasSuffix(name, ".kt") {
		name = strings.TrimSuffix(name, ".kt")
	}
	className := types.NewClassName(jf.pkg, name)
	return &className
}

func javaFileLess(l, r javaFile) bool {
	return l.pathRelativeToBazelWorkspaceRoot < r.pathRelativeToBazelWorkspaceRoot
}

func addAnnotationProcessorClassesAndExtraImports(
	cfg *javaconfig.Config,
	facts compilation.SourceFacts,
	annotationProcessorClasses *sorted_set.SortedSet[types.ClassName],
	targetJavaImports *sorted_set.SortedSet[types.PackageName],
	targetJavaImportedClasses *sorted_set.SortedSet[types.ClassName],
) {
	for _, annotationClass := range sourceFactAnnotations(facts).SortedSlice() {
		annotationProcessorClasses.AddAll(cfg.GetAnnotationProcessorPluginClasses(annotationClass))
		extraImports := cfg.GetAnnotationProcessorExtraImports(annotationClass)
		if extraImports == nil {
			continue
		}
		for _, extraImport := range extraImports.SortedSlice() {
			targetJavaImports.Add(extraImport.PackageName())
			targetJavaImportedClasses.Add(extraImport)
		}
	}
}

// isOwnedByModuleRoot reports whether candidateRel belongs to the aggregate
// rooted at moduleRootRel. A package-granularity subtree or a nested aggregate
// root owns its own sources and must not also be folded into the parent module.
func isOwnedByModuleRoot(cfgs javaconfig.Configs, candidateRel, moduleRootRel string) bool {
	if candidateRel != moduleRootRel && moduleRootRel != "" &&
		!(len(candidateRel) > len(moduleRootRel) && candidateRel[len(moduleRootRel)] == '/' && strings.HasPrefix(candidateRel, moduleRootRel)) {
		return false
	}

	for current := candidateRel; current != moduleRootRel; {
		cfg, ok := cfgs[current]
		if !ok || cfg.ModuleGranularity() == "package" || cfg.IsModuleRoot() {
			return false
		}

		parent := path.Dir(current)
		if parent == "." {
			parent = ""
		}
		if parent == current {
			return false
		}
		current = parent
	}

	return true
}

type separateJavaTestReasons struct {
	attributes map[string]bzl.Expr
	wrapper    string
}

// GenerateRules extracts build metadata from source files in a directory.
//
// See language.GenerateRules for more information.
func (l *javaLang) GenerateRules(args language.GenerateArgs) (res language.GenerateResult) {
	log := l.logger.With().Str("step", "GenerateRules").Str("rel", args.Rel).Logger()

	file := args.File
	if file == nil && len(args.OtherGen) > 0 {
		// Other languages can create package boundaries before their BUILD files exist.
		file = rule.EmptyFile(filepath.Join(args.Dir, args.Config.DefaultBuildFileName()), args.Rel)
		file.Rules = args.OtherGen
	}
	if file != nil {
		l.buildFiles[args.Rel] = file
	}

	cfgs := args.Config.Exts[languageName].(javaconfig.Configs)
	cfg := cfgs[args.Rel]

	if !cfg.ExtensionEnabled() {
		return res
	}
	defer func() {
		kinds := classifierFor(args.Config)
		for i, r := range res.Gen {
			r.SetPrivateAttr(providerImportsKey, res.Imports[i])
			if r.PrivateAttr(providerFactsKey) == nil {
				sourceSet := productionSourceSet
				if ruleIsTestOnly(r) {
					sourceSet = supportSourceSet
				}
				if isTestRuleKind(args.Config, cfg, r.Kind()) {
					sourceSet = testSourceSet
				}
				r.SetPrivateAttr(providerFactsKey, generatedProviderFacts{kind: r.Kind(), sourceSet: sourceSet})
			}
			facts := r.PrivateAttr(providerFactsKey).(generatedProviderFacts)
			facts.plannedDeps = slices.Clone(r.AttrStrings("deps"))
			r.SetPrivateAttr(providerFactsKey, facts)
			if kinds.hasRole(r.Kind(), roleSourceLibrary) {
				copyExistingVisibility(args.File, r)
			}
		}
	}()
	if len(cfg.AdditionalExportKinds()) > 0 {
		// Read existing files after merging so retained attributes participate in ownership.
		jr := l.Resolver
		if file == nil {
			file = rule.EmptyFile(filepath.Join(args.Dir, args.Config.DefaultBuildFileName()), args.Rel)
		}
		jr.additionalFiles = append(jr.additionalFiles, file)
		jr.configs[args.Rel] = args.Config
	}
	if existing := subtreeExport(args.Config, args.Rel, args.File); existing != nil {
		separateExportSources(args.File, existing)
		transitionExistingLibraryKind(args.File, existing.Name(), "java_export", classifierFor(args.Config))
		defer func() {
			for _, generated := range res.Gen {
				if generated.Name() == existing.Name() {
					return
				}
			}
			// Aggregates without local sources still participate in dependency resolution.
			aggregate := rule.NewRule("java_export", existing.Name())
			if cfg.TestOnly() {
				aggregate.SetAttr("testonly", true)
			}
			if runtime := existing.Attr("runtime_deps"); runtime != nil {
				aggregate.SetAttr("runtime_deps", runtime)
			}
			res.Gen = append(res.Gen, aggregate)
			res.Imports = append(res.Imports, types.ResolveInput{})
		}()
	}

	if cfg.GenerateProto() {
		generateProtoLibraries(l, args, log, &res, cfg)
	}

	var srcFilenamesRelativeToPackage []string
	hasKotlinFiles := false
	if cfg.KotlinEnabled() {
		srcFilenamesRelativeToPackage = slices.DeleteFunc(slices.Clone(args.RegularFiles), func(f string) bool {
			ext := filepath.Ext(f)
			if ext == ".kt" {
				hasKotlinFiles = true
				return false
			}
			return ext != ".java"
		})
	} else {
		srcFilenamesRelativeToPackage = slices.DeleteFunc(slices.Clone(args.RegularFiles), func(f string) bool {
			return filepath.Ext(f) != ".java"
		})
	}

	isResourcesRoot := cfg.SourcesetRoot() != "" && args.Rel == path.Join(cfg.SourcesetRoot(), "resources")
	isResourcesSubdir := strings.Contains(args.Rel, "/resources/") && !isResourcesRoot
	granularity := cfg.ModuleGranularity()
	// "module" emits one coarse library for the whole subtree; "scc" emits the minimal set
	// of fine-grained libraries, collapsing only import cycles and Kotlin internal coupling.
	// Both aggregate every sub-package at the module root (cache, delete intermediate BUILDs,
	// emit at the root); they differ only in how the production library/libraries are emitted.
	aggregateAtRoot := granularity == "module" || granularity == "scc"

	generateResources := cfg.GenerateResources()

	if !generateResources {
		// java_generate_resources == false: Disable resources logic
		isResourcesRoot = false
		isResourcesSubdir = false
	}

	var javaPkg *java.Package

	if len(srcFilenamesRelativeToPackage) == 0 {
		if isResourcesSubdir {
			// Skip subdirectories of resources roots - they shouldn't generate BUILD files
			return res
		}
		if !isResourcesRoot {
			if !aggregateAtRoot || !cfg.IsModuleRoot() {
				return res
			}
		}
		// For resources root directories, continue processing even without Java files
	}

	if len(srcFilenamesRelativeToPackage) == 0 && isResourcesRoot {
		// Skip Java parsing for resources-only directories
		javaPkg = &java.Package{
			Name: types.NewPackageName(""),
		}
	} else {
		sort.Strings(srcFilenamesRelativeToPackage)

		var err error
		javaPkg, err = l.parser.ParsePackage(context.Background(), &javaparser.ParsePackageRequest{
			Rel:   args.Rel,
			Files: srcFilenamesRelativeToPackage,
		})
		if err != nil {
			log.Error().Err(err).Str("package", args.Rel).Msg("Failed to parse package")
			l.hasHadErrors = true
			return res
		}
	}

	if len(srcFilenamesRelativeToPackage) > 0 {
		if err := l.recordSourceFacts(args.Config, args.Rel, cfg, javaPkg); err != nil {
			log.Error().Err(err).Msg("could not record source facts")
			l.hasHadErrors = true
			return res
		}
	}

	removeTestHelperAliases(args.File)
	if aggregateAtRoot {
		// Resources roots keep their own BUILD file: the module library references
		// their pkg_files target rather than aggregating the files.
		if !cfg.IsModuleRoot() && !isResourcesRoot {
			log.Debug().Msg("module // sub directory, returning early")
			if args.File != nil {
				markStaleLibrariesForDeletion(args.File, &res, args.Config.RepoName, classifierFor(args.Config), nil)
				// Retain bytes until provider validation and BUILD emission succeed.
				l.recordObsoleteBuildFile(args.File, args.Config, res.Empty)
			}
			return res
		}
	}

	plan, err := l.buildCompilationPlan(args.Config, args.Rel, granularity)
	if err != nil {
		log.Error().Err(err).Msg("could not build compilation plan")
		l.hasHadErrors = true
		return res
	}
	libraryNames := plannedLibraryNames(cfg, plan)
	if export := subtreeExport(args.Config, args.Rel, args.File); export != nil {
		for id, name := range libraryNames {
			if name == export.Name() {
				libraryNames[id] = name + "-sources"
			}
		}
	}
	localDependencies := plannedDependencies(args.Config, plan, libraryNames)

	allMains := sorted_set.NewSortedSetFn[types.ClassName]([]types.ClassName{}, types.ClassNameLess)

	// Per-file test helpers retain the aggregate's external API exports.
	testHelperExports := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
	testHelperExternalExportedClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)

	// Files and imports for actual test classes.
	testJavaFiles := sorted_set.NewSortedSetFn([]javaFile{}, javaFileLess)
	testJavaImports := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
	testJavaImportedClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
	testJavaDefaultImportSamePackageClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
	testHelperDefaultImportSamePackageExportedClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)

	// Java Test files which need to be generated separately from any others because they have explicit attribute overrides.
	separateTestJavaFiles := make(map[javaFile]separateJavaTestReasons)

	// Files which are used by non-test classes in test java packages.
	testHelperJavaFiles := sorted_set.NewSortedSetFn([]javaFile{}, javaFileLess)
	testHelperDeclaredClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
	testFileClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)

	// All java packages present in this bazel package.
	allPackageNames := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)

	annotationProcessorClasses := sorted_set.NewSortedSetFn(nil, types.ClassNameLess)

	for _, set := range plan.SourceSets() {
		for _, facts := range set.Facts() {
			packageName := facts.PackageName()
			declaredClasses := sorted_set.NewSortedSetFn(facts.DeclaredClasses(), types.ClassNameLess)
			allPackageNames.Add(packageName)
			if set.Name() == testSourceSet {
				helperClasses, err := l.testHelperClasses(cfg, facts)
				if err != nil {
					log.Error().Err(err).Str("package", facts.Directory()).Msg("Failed to parse test helpers")
					l.hasHadErrors = true
					return res
				}
				testHelperDeclaredClasses.AddAll(helperClasses)
				addNonLocalImportsAndExports(testJavaImports, testJavaImportedClasses, nil, nil,
					sorted_set.NewSortedSetFn(facts.ImportedClasses(), types.ClassNameLess),
					sorted_set.NewSortedSetFn(facts.ImportedPackages(), types.PackageNameLess), nil,
					packageName, declaredOuterClassNames(declaredClasses))
				addClassesFilteringOutOwnPackage(testJavaDefaultImportSamePackageClasses,
					facts.DefaultImportSamePackageClasses(), packageName, declaredOuterClassNames(declaredClasses))
				addAnnotationProcessorClassesAndExtraImports(cfg, facts, annotationProcessorClasses,
					testJavaImports, testJavaImportedClasses)
			} else {
				addFilteringOutOwnPackage(testHelperExports, testHelperExternalExportedClasses,
					sorted_set.NewSortedSetFn(facts.ExportedClasses(), types.ClassNameLess), packageName, declaredOuterClassNames(declaredClasses))
				addClassesFilteringOutOwnPackage(testHelperDefaultImportSamePackageExportedClasses,
					facts.DefaultImportSamePackageExportedClasses(), packageName, declaredOuterClassNames(declaredClasses))
				for _, annotation := range sourceFactAnnotations(facts).SortedSlice() {
					annotationProcessorClasses.AddAll(cfg.GetAnnotationProcessorPluginClasses(annotation))
				}
			}
			if set.Name() != testSourceSet || !aggregateAtRoot {
				allMains.AddAll(sorted_set.NewSortedSetFn(facts.MainClasses(), types.ClassNameLess))
			}
			for _, filename := range facts.Files() {
				if strings.HasSuffix(filename, ".kt") {
					hasKotlinFiles = true
				}
				file := javaFile{pathRelativeToBazelWorkspaceRoot: filename, pkg: packageName}
				if set.Name() == testSourceSet {
					accumulateJavaFile(cfg, testJavaFiles, testHelperJavaFiles, separateTestJavaFiles, file, facts.PerClassMetadata(), log)
					if cfg.IsJavaTestFile(filepath.Base(filename)) {
						testFileClasses.Add(*file.ClassName())
					}
				}
			}
		}
	}

	testHelperExports = testHelperExports.Filter(func(pkg types.PackageName) bool { return !allPackageNames.Contains(pkg) })

	javaLibraryKind := "java_library"
	if hasKotlinFiles {
		javaLibraryKind = "kt_jvm_library"
	}

	mainLibraryNames := make(map[string]string)
	var productionLibraries []*rule.Rule
	resourcesDirectRefs, resourcesRuntimeDep, err := l.sourceSetResources(args, cfgs, cfg, aggregateAtRoot, false)
	if err != nil {
		log.Error().Err(err).Msg("Failed to discover source-set resources")
		l.hasHadErrors = true
		return res
	}
	testResourcesDirectRefs, testResourcesRuntimeDep, err := l.sourceSetResources(args, cfgs, cfg, aggregateAtRoot, true)
	if err != nil {
		log.Error().Err(err).Msg("Failed to discover test source-set resources")
		l.hasHadErrors = true
		return res
	}
	removeStaleSourceSetResources(args.Config.RepoRoot, args.File, cfg, classifierFor(args.Config), resourcesDirectRefs, resourcesRuntimeDep, testResourcesDirectRefs, testResourcesRuntimeDep)
	// Check if this is a resources root directory and generate a pkg_files target
	if isResourcesRoot && len(srcFilenamesRelativeToPackage) == 0 {
		if hasUnmanagedResourceTarget(args.File) {
			return res
		}
		var allResourceFiles []string
		var owned bool
		if walkFiles, usedWalk := collectWalkResourceFiles(args.Rel, ""); usedWalk {
			sort.Strings(walkFiles)
			allResourceFiles = walkFiles
			owned = len(allResourceFiles) > 0
		} else {
			resourceFacts, hasOwned, err := compilation.DiscoverResourceFactsFromEntries(
				args.Config.RepoRoot,
				args.Rel,
				resourceSourceSet(cfg),
				args.RegularFiles,
				args.Subdirs,
			)
			if err != nil {
				log.Error().Err(err).Msg("Failed to discover resource files")
				l.hasHadErrors = true
				return res
			}
			allResourceFiles = resourceFacts.PackageRelativeFiles()
			owned = hasOwned
		}

		if owned {
			// Always generate a pkg_files target for resources
			r := rule.NewRule("pkg_files", "resources")
			r.SetAttr("srcs", allResourceFiles)

			// Use empty strip_prefix to preserve directory structure.
			// The default strip_prefix="." flattens all files, which breaks
			// resources in subdirectories like META-INF/services/.
			// Since the BUILD file is in the resources directory, the srcs are
			// already relative to that directory, so no stripping is needed.
			r.SetAttr("strip_prefix", "")
			r.SetAttr("visibility", []string{"//:__subpackages__"})

			res.Gen = append(res.Gen, r)
			res.Imports = append(res.Imports, types.ResolveInput{})

			// In package mode, also generate a java_library wrapper for the resources
			if !aggregateAtRoot {
				resourceLib := rule.NewRule(javaLibraryKind, "resources_lib")
				resourceLib.SetAttr("resources", []string{":resources"})
				resourceLib.SetAttr("visibility", []string{"//:__subpackages__"})
				res.Gen = append(res.Gen, resourceLib)
				res.Imports = append(res.Imports, types.ResolveInput{})
			}
		} else {
			res.Empty = append(res.Empty, rule.NewRule("pkg_files", "resources"))
			if !aggregateAtRoot {
				res.Empty = append(res.Empty, rule.NewRule(javaLibraryKind, "resources_lib"))
			}
		}
	} else if len(libraryNames) > 0 {
		mainLibraryNames, productionLibraries = l.emitPlannedSourceLibraries(args, cfg, plan, libraryNames, localDependencies, resourcesDirectRefs, resourcesRuntimeDep, &res)
	}

	allTestRelatedSrcs := testJavaFiles.Clone()
	allTestRelatedSrcs.AddAll(testHelperJavaFiles)
	binaryPosition := len(res.Gen)

	// We add special packages to point to testonly libraries which - this accumulates them,
	// as well as the existing java imports of tests.
	testJavaImportsWithHelpers := testJavaImports.Clone()
	testJavaImportedClassesWithHelpers := testJavaImportedClasses.Clone()
	testHelperDeclaredClasses = testHelperDeclaredClasses.Filter(func(c types.ClassName) bool {
		return !testFileClasses.Contains(c)
	})

	var testHelperRule *rule.Rule
	if testHelperJavaFiles.Len() > 0 {
		// Suites generate their own helper library.
		if cfg.TestMode() == "file" || testJavaFiles.Len() == 0 {
			srcs := make([]string, 0, testHelperJavaFiles.Len())
			packages := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)

			for _, tf := range testHelperJavaFiles.SortedSlice() {
				packages.Add(tf.pkg)
				testJavaImportsWithHelpers.Add(tf.pkg)
				testJavaImportedClassesWithHelpers.Add(*tf.ClassName())
				srcs = append(srcs, tf.pathRelativeToBazelWorkspaceRoot)
			}
			if testJavaFiles.Len() == 0 {
				for _, facts := range sourceSetPlan(plan, testSourceSet).Facts() {
					localOuter := declaredOuterClassNames(sorted_set.NewSortedSetFn(facts.DeclaredClasses(), types.ClassNameLess))
					addFilteringOutOwnPackage(testHelperExports, testHelperExternalExportedClasses,
						sorted_set.NewSortedSetFn(facts.ExportedClasses(), types.ClassNameLess), facts.PackageName(), localOuter)
					addClassesFilteringOutOwnPackage(testHelperDefaultImportSamePackageExportedClasses,
						facts.DefaultImportSamePackageExportedClasses(), facts.PackageName(), localOuter)
				}
			}
			name := cfg.MapLibraryName(filepath.Base(args.Rel))
			for _, generated := range res.Gen {
				if generated.Name() == name {
					name = testHelperLibname(cfg.MapTestSuiteName(filepath.Base(args.Rel), aggregateAtRoot))
					break
				}
			}
			l.generateJavaLibrary(generateJavaLibraryArgs{
				File:                                    args.File,
				Kinds:                                   classifierFor(args.Config),
				Rel:                                     args.Rel,
				LibraryKind:                             javaLibraryKind,
				Result:                                  &res,
				Config:                                  cfg,
				Name:                                    name,
				Srcs:                                    srcs,
				Packages:                                packages,
				Imports:                                 testJavaImports,
				ImportedClasses:                         testJavaImportedClasses,
				DefaultImportSamePackageClasses:         testJavaDefaultImportSamePackageClasses,
				Exports:                                 testHelperExports,
				ExportedClasses:                         testHelperDeclaredClasses,
				ExternalExportedClasses:                 testHelperExternalExportedClasses,
				DefaultImportSamePackageExportedClasses: testHelperDefaultImportSamePackageExportedClasses,
				AnnotationProcessors:                    annotationProcessorClasses,
				TestOnly:                                true,
				ResourcesDirectRefs:                     testResourcesDirectRefs,
				ResourcesRuntimeDep:                     testResourcesRuntimeDep,
			})
			testHelperRule = res.Gen[len(res.Gen)-1]
			if cfg.TestMode() == "suite" {
				copyExistingVisibility(args.File, testHelperRule)
				suiteName := cfg.MapTestSuiteName(filepath.Base(args.Rel), aggregateAtRoot)
				defer l.replaceTestCompilation(args.File, suiteName, "java_test_suite", testHelperRule, classifierFor(args.Config))
				if aliasName := testHelperLibname(suiteName); aliasName != testHelperRule.Name() {
					alias := rule.NewRule("alias", aliasName)
					actual := ":" + testHelperRule.Name()
					alias.SetAttr("actual", actual)
					alias.SetAttr("deprecation", fmt.Sprintf(testHelperAliasDeprecation, actual))
					alias.SetAttr("testonly", true)
					// Compatibility labels need stable visibility across resolution passes.
					alias.SetAttr("visibility", []string{"//:__subpackages__"})
					res.Gen = append(res.Gen, alias)
					res.Imports = append(res.Imports, types.ResolveInput{})
				}
			}
		}
	}

	if testJavaFiles.Len() > 0 {
		switch cfg.TestMode() {
		case "file":
			for _, tf := range testJavaFiles.SortedSlice() {
				separateJavaTestReasons := separateTestJavaFiles[tf]
				l.generateJavaTest(args.File, args.Rel, cfg.MavenRepositoryName(), tf, aggregateAtRoot, testJavaImportsWithHelpers, testJavaImportedClassesWithHelpers, annotationProcessorClasses, nil, separateJavaTestReasons.wrapper, separateJavaTestReasons.attributes, &res)
				attachDefaultImportSamePackageClasses(&res, testJavaDefaultImportSamePackageClasses)
			}

		case "suite":
			packageNames := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
			for _, tf := range allTestRelatedSrcs.SortedSlice() {
				packageNames.Add(tf.pkg)
			}

			srcs := make([]string, 0, allTestRelatedSrcs.Len())
			concreteTestTargetNames := make(map[string]struct{}, testJavaFiles.Len())
			for _, src := range allTestRelatedSrcs.SortedSlice() {
				if _, ok := separateTestJavaFiles[src]; !ok {
					relativeSrc := strings.TrimPrefix(filepath.ToSlash(src.pathRelativeToBazelWorkspaceRoot), args.Rel+"/")
					srcs = append(srcs, relativeSrc)
					if testJavaFiles.Contains(src) {
						concreteTestTargetNames[testTargetNameFromSource(relativeSrc)] = struct{}{}
					}
				}
			}
			for src := range separateTestJavaFiles {
				concreteTestTargetNames[javaTestTargetName(src, aggregateAtRoot)] = struct{}{}
			}

			dirname := filepath.Base(args.Rel)
			suiteName := collisionFreeTestSuiteName(cfg, dirname, aggregateAtRoot, concreteTestTargetNames)
			var suite *rule.Rule
			sort.Strings(srcs)
			if len(srcs) > 0 {
				l.generateJavaTestSuite(
					args.File,
					suiteName,
					srcs,
					packageNames,
					cfg.MavenRepositoryName(),
					testJavaImportsWithHelpers,
					testJavaImportedClassesWithHelpers,
					annotationProcessorClasses,
					cfg.GetCustomJavaTestFileSuffixes(),
					testHelperJavaFiles.Len() > 0,
					&res,
				)
				attachDefaultImportSamePackageClasses(&res, testJavaDefaultImportSamePackageClasses)
				suite = res.Gen[len(res.Gen)-1]
				// Record the helper classes on the suite rule so the provider graph can
				// register its "<suite>-test-lib" helper library. The resolver consults this
				// so it only depends on the helper lib for classes it actually declares; a
				// class the production provider doesn't declare may be a main top-level
				// function, not a test helper.
				if testHelperJavaFiles.Len() > 0 {
					helperClassSet := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
					for _, tf := range testHelperJavaFiles.SortedSlice() {
						if strings.HasSuffix(tf.pathRelativeToBazelWorkspaceRoot, ".java") {
							helperClassSet.Add(*tf.ClassName())
						}
					}
					helperClassSet.AddAll(testHelperDeclaredClasses)
					suite.SetPrivateAttr(testSuiteHelperClassesKey, helperClassSet.SortedSlice())
				}
			}
			for _, name := range []string{cfg.MapLibraryName(dirname), testHelperLibname(suiteName)} {
				if slices.ContainsFunc(res.Gen, func(r *rule.Rule) bool { return r != suite && r.Name() == name }) {
					continue
				}
				for _, kind := range []string{"java_library", "kt_jvm_library"} {
					defer l.replaceTestCompilation(args.File, name, kind, suite, classifierFor(args.Config))
				}
			}

			sortedSeparateTestJavaFiles := slices.Collect(maps.Keys(separateTestJavaFiles))
			slices.SortFunc(sortedSeparateTestJavaFiles, func(l, r javaFile) int {
				return cmp.Compare(l.pathRelativeToBazelWorkspaceRoot, r.pathRelativeToBazelWorkspaceRoot)
			})
			for _, src := range sortedSeparateTestJavaFiles {
				var testHelperDep *string
				if testHelperJavaFiles.Len() > 0 {
					helper := testHelperLibname(suiteName)
					testHelperDep = &helper
				}
				separateJavaTestReasons := separateTestJavaFiles[src]
				l.generateJavaTest(args.File, args.Rel, cfg.MavenRepositoryName(), src, aggregateAtRoot, testJavaImportsWithHelpers, testJavaImportedClassesWithHelpers, annotationProcessorClasses, testHelperDep, separateJavaTestReasons.wrapper, separateJavaTestReasons.attributes, &res)
				attachDefaultImportSamePackageClasses(&res, testJavaDefaultImportSamePackageClasses)
			}
		}
	}

	testDependencies := make(map[string]struct{})
	for _, unit := range sourceSetPlan(plan, testSourceSet).Units() {
		for _, dependency := range localDependencies[unit.ID()] {
			testDependencies[dependency] = struct{}{}
		}
	}
	for _, generated := range res.Gen {
		if isTestRuleKind(args.Config, cfg, generated.Kind()) {
			overrides, _ := generated.PrivateAttr("java_test_attributes").(map[string]bzl.Expr)
			setDirectSourceSetResources(generated, args.File, cfg, testResourcesDirectRefs)
			_, explicitRuntime := overrides["runtime_deps"]
			_, explicitResources := overrides["resources"]
			if testResourcesRuntimeDep != "" && !explicitRuntime {
				runtimeDep, err := label.Parse(testResourcesRuntimeDep)
				if err != nil {
					log.Error().Err(err).Str("label", testResourcesRuntimeDep).Msg("Failed to parse resources runtime dep label")
				} else if explicitResources {
					deps := slices.DeleteFunc(slices.Clone(generated.AttrStrings("runtime_deps")), func(dep string) bool {
						parsed, err := label.Parse(dep)
						return err == nil && parsed.Abs("", args.Rel) == runtimeDep
					})
					replaceStringListAttr(generated, "runtime_deps", deps)
				} else {
					if err := setLabelAttrIncludingExistingValues(generated, "runtime_deps", sorted_set.NewSortedSetFn([]label.Label{runtimeDep}, labelLess)); err != nil {
						log.Error().Err(err).Str("target", generated.Name()).Msg("invalid label in runtime_deps")
						l.hasHadErrors = true
					}
				}
			}
		}
		if isTestRuleKind(args.Config, cfg, generated.Kind()) || generated == testHelperRule {
			deps := make(map[string]struct{}, len(testDependencies))
			for _, dep := range generated.AttrStrings("deps") {
				deps[dep] = struct{}{}
			}
			maps.Copy(deps, testDependencies)
			if len(deps) > 0 {
				generated.SetAttr("deps", slices.Sorted(maps.Keys(deps)))
			}
		}
	}
	l.clearProductionLibraryTestOnly(args.File, &res, classifierFor(args.Config), productionLibraries)
	binaryStart := len(res.Gen)
	l.processJavaBinary(args.File, args.Rel, allMains, allTestRelatedSrcs, mainLibraryNames, &res, cfg)
	if len(res.Gen) > binaryStart {
		// Classify binaries after helpers, preserving their existing BUILD order.
		res.Gen = slices.Concat(res.Gen[:binaryPosition], res.Gen[binaryStart:], res.Gen[binaryPosition:binaryStart])
		res.Imports = slices.Concat(res.Imports[:binaryPosition], res.Imports[binaryStart:], res.Imports[binaryPosition:binaryStart])
	}

	if aggregateAtRoot {
		if granularity == "scc" {
			markStaleSCCLibrariesForDeletion(args.File, &res, args.Config.RepoName, classifierFor(args.Config))
		} else {
			name := cfg.MapLibraryName(filepath.Base(args.Rel))
			markStaleLibrariesForDeletion(args.File, &res, args.Config.RepoName, classifierFor(args.Config), func(r *rule.Rule) bool {
				return r.Name() == name || (subtreeExport(args.Config, args.Rel, args.File) != nil && r.Name() == name+"-sources") || (ruleIsTestOnly(r) && r.Name() == name+"-test-support")
			})
		}
	}

	for i := 0; i < len(res.Gen); i++ {
		r := res.Gen[i]
		if classifierFor(args.Config).hasRole(res.Gen[i].Kind(), roleKotlin) {
			copyExistingModuleName(args.File, res.Gen[i], cfg)
			if export := subtreeExport(args.Config, args.Rel, args.File); export != nil && r.Name() == export.Name()+"-sources" && r.Attr("module_name") == nil && r.Attr("associates") == nil {
				record := providerRule{rule: export, config: args.Config, facts: generatedProviderFacts{kind: semanticKind(args.Config, export)}}
				if seed := kotlinSeed(record, label.New("", args.Rel, r.Name())); seed.Name != "" {
					setGeneratedModuleName(r, args.File, seed.Name)
				}
			}
		}
		isTestRule := isTestRuleKind(args.Config, cfg, res.Gen[i].Kind())
		if isTestRule && ruleHasKotlinSources(res.Gen[i]) {
			copyExistingModuleName(args.File, res.Gen[i], cfg)
		}
		if classifierFor(args.Config).hasRole(res.Gen[i].Kind(), roleKotlin) || isTestRule || ruleIsTestOnly(res.Gen[i]) {
			copyExistingAssociates(args.File, res.Gen[i])
		}
		log.Debug().Fields(map[string]interface{}{
			"idx":     i,
			"rule":    fmt.Sprintf("%#v", res.Gen[i]),
			"imports": fmt.Sprintf("%#v", res.Imports[i]),
		}).Msg("generate return")
	}

	return res
}

// Source libraries inherit package defaults while retaining explicit rule grants.
func copyExistingVisibility(file *rule.File, generated *rule.Rule) {
	if file == nil {
		return
	}
	for _, declaration := range file.Rules {
		if declaration.Kind() == "package" && declaration.Attr("default_visibility") != nil {
			generated.DelAttr("visibility")
			break
		}
	}
	for _, existing := range file.Rules {
		if existing.Name() != generated.Name() || existing.Attr("visibility") == nil {
			continue
		}
		visibility := existing.Attr("visibility")
		if list, ok := visibility.(*bzl.ListExpr); ok {
			copied := *list
			// Manual grants must not look generated to Gazelle's keep-comment cleanup.
			copied.List = slices.DeleteFunc(slices.Clone(list.List), rule.ShouldKeep)
			visibility = &copied
		}
		generated.DelAttr("visibility")
		generated.SetAttr("visibility", visibility)
		*generated.AttrComments("visibility") = *existing.AttrComments("visibility")
		return
	}
}

func markStaleSCCLibrariesForDeletion(file *rule.File, res *language.GenerateResult, repoName string, kinds kindClassifier) {
	markStaleLibrariesForDeletion(file, res, repoName, kinds, nil)
}

func markStaleLibrariesForDeletion(file *rule.File, res *language.GenerateResult, repoName string, kinds kindClassifier, managed func(*rule.Rule) bool) {
	if file == nil {
		return
	}
	generatedNames := make(map[string]bool, len(res.Gen))
	deleted := make(map[label.Label]bool)
	for _, generated := range res.Gen {
		generatedNames[generated.Name()] = true
	}
	for _, existing := range file.Rules {
		if managed != nil && !managed(existing) {
			continue
		}
		// Empty stubs also run after resolution and would erase live dependencies.
		if generatedNames[existing.Name()] {
			continue
		}
		if existing.ShouldKeep() {
			continue
		}
		if !kinds.hasRole(existing.Kind(), roleSourceLibrary) {
			continue
		}
		if len(existing.AttrStrings("srcs")) == 0 {
			continue
		}
		kind, err := kinds.unalias(existing.Kind())
		if err != nil {
			kind = existing.Kind()
		}
		empty := rule.NewRule(kind, existing.Name())
		info := javaLibraryKind
		if kinds.hasRole(kind, roleKotlin) {
			info = kotlinLibraryKind
		}
		if kind != existing.Kind() {
			// Merge aliases directly: Gazelle's empty-rule matcher only resolves one hop.
			rule.MergeRules(empty, existing, info.MergeableAttrs, file.Path)
			rule.MergeRules(empty, existing, info.ResolveAttrs, file.Path)
			if existing.IsEmpty(info) {
				existing.Delete()
				deleted[label.New("", file.Pkg, existing.Name())] = true
			}
			continue
		}
		if libraryWillBeRemoved(empty, existing, info, file.Path) {
			deleted[label.New("", file.Pkg, existing.Name())] = true
		}
		res.Empty = append(res.Empty, empty)
	}
	file.Sync()
	removeDeletedBinaryRuntimeDependencies(file.Pkg, repoName, res, deleted)
	clearProductionBinaryTestOnly(file, res, kinds)
}

func clearProductionBinaryTestOnly(file *rule.File, res *language.GenerateResult, kinds kindClassifier) {
	production := knownProductionLibraries(file, res.Gen, kinds)
	for _, generated := range res.Gen {
		if generated.Kind() == "java_binary" && !ruleIsTestOnly(generated) && retainedInputsAreProduction(file, generated, production) {
			clearExistingTestOnly(file, generated.Name())
		}
	}
}

func knownProductionLibraries(file *rule.File, generated []*rule.Rule, kinds kindClassifier) map[label.Label]bool {
	production := make(map[label.Label]bool)
	if file == nil {
		return production
	}
	for _, r := range append(append([]*rule.Rule{}, generated...), file.Rules...) {
		if !kinds.hasRole(r.Kind(), roleJvmLibrary) {
			continue
		}
		testonly, known := ruleTestOnlyValue(r)
		knownProduction := known && !testonly
		key := label.New("", file.Pkg, r.Name())
		previous, seen := production[key]
		production[key] = knownProduction && (!seen || previous)
	}
	return production
}

// Retained dependencies can propagate testonly through libraries emitted later.
// Late-resolved imports cannot establish testonly here; support must use
// java_testonly or keep its flag.
func (l *javaLang) clearProductionLibraryTestOnly(file *rule.File, res *language.GenerateResult, kinds kindClassifier, candidates []*rule.Rule) {
	if file == nil {
		return
	}
	production := knownProductionLibraries(file, res.Gen, kinds)
	for _, generated := range candidates {
		for _, existing := range file.Rules {
			if existing.Name() == generated.Name() && canClearTestOnly(existing) {
				production[label.New("", file.Pkg, generated.Name())] = true
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for _, generated := range candidates {
			key := label.New("", file.Pkg, generated.Name())
			if production[key] && !retainedInputsAreProduction(file, generated, production) {
				production[key] = false
				changed = true
			}
		}
	}
	for _, generated := range candidates {
		key := label.New("", file.Pkg, generated.Name())
		if !production[key] {
			continue
		}
		clearExistingTestOnly(file, generated.Name())
		generated.DelAttr("testonly")
		packages := generated.PrivateAttr(packagesKey).([]types.ResolvableJavaPackage)
		for i := range packages {
			packages[i] = *types.NewResolvableJavaPackage(packages[i].PackageName(), false, false)
		}
		generated.SetPrivateAttr(packagesKey, packages)
	}
}

// Kept inputs survive the merge even when the new source plan is production-only.
func retainedInputsAreProduction(file *rule.File, generated *rule.Rule, production map[label.Label]bool) bool {
	if file == nil {
		return true
	}
	info := kindSpecs[generated.Kind()].info
	attrs := make(map[string]bool)
	for _, attr := range []string{"srcs", "deps", "exports", "runtime_deps", "associates", "data", "resources", "resource_jars", "plugins", "exported_plugins"} {
		attrs[attr] = info.MergeableAttrs[attr] || info.ResolveAttrs[attr]
	}
	remaining := rule.NewRule(generated.Kind(), generated.Name())
	for _, existing := range file.Rules {
		if existing.Name() != generated.Name() {
			continue
		}
		if existing.ShouldKeep() {
			return false
		}
		for attr := range attrs {
			if value := existing.Attr(attr); value != nil {
				remaining.SetAttr(attr, value)
				*remaining.AttrComments(attr) = *existing.AttrComments(attr)
			}
		}
	}
	rule.MergeRules(generated, remaining, attrs, file.Path)
	plannedSources := make(map[string]bool)
	for _, src := range generated.AttrStrings("srcs") {
		plannedSources[src] = true
	}
	for attr := range attrs {
		if remaining.Attr(attr) == nil {
			continue
		}
		list, literal := remaining.Attr(attr).(*bzl.ListExpr)
		if !literal || len(list.List) != len(remaining.AttrStrings(attr)) {
			return false
		}
		for _, value := range remaining.AttrStrings(attr) {
			if attr == "srcs" {
				if !plannedSources[value] {
					return false
				}
			} else {
				parsed, err := label.Parse(value)
				if err != nil || !production[parsed.Abs("", file.Pkg)] {
					return false
				}
			}
		}
	}
	return true
}

// Empty stubs can retain a library through kept attributes or expressions Gazelle cannot merge.
func libraryWillBeRemoved(empty, existing *rule.Rule, info rule.KindInfo, filename string) bool {
	remaining := rule.NewRule(empty.Kind(), existing.Name())
	for attr := range info.NonEmptyAttrs {
		if value := existing.Attr(attr); value != nil {
			remaining.SetAttr(attr, value)
			*remaining.AttrComments(attr) = *existing.AttrComments(attr)
		}
	}
	rule.MergeRules(empty, remaining, info.MergeableAttrs, filename)
	rule.MergeRules(empty, remaining, info.ResolveAttrs, filename)
	return remaining.IsEmpty(info)
}

func removeDeletedBinaryRuntimeDependencies(pkg, repoName string, res *language.GenerateResult, deleted map[label.Label]bool) {
	for _, generated := range res.Gen {
		if generated.Kind() != "java_binary" {
			continue
		}
		deps := slices.DeleteFunc(slices.Clone(generated.AttrStrings("runtime_deps")), func(dep string) bool {
			parsed, err := label.Parse(dep)
			return err == nil && deleted[normalizeLabelPreference(parsed, repoName, label.New("", pkg, generated.Name()))]
		})
		replaceStringListAttr(generated, "runtime_deps", deps)
	}
}

// emitPlannedSourceLibraries leaves compilation topology to the immutable plan.
func (l *javaLang) emitPlannedSourceLibraries(args language.GenerateArgs, cfg *javaconfig.Config, plan compilation.CompilationPlan, names map[string]string, dependencies map[string][]string, resourcesDirectRefs []string, resourcesRuntimeDep string, res *language.GenerateResult) (map[string]string, []*rule.Rule) {
	mainLibraryNames := make(map[string]string)
	var productionLibraries []*rule.Rule
	coarseFiles := []string{}
	coarseAnnotationProcessors := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
	if cfg.ModuleGranularity() != "scc" {
		for _, unit := range plan.Units() {
			coarseFiles = append(coarseFiles, unit.Files()...)
			for _, facts := range unit.Facts() {
				for _, annotation := range sourceFactAnnotations(facts).SortedSlice() {
					coarseAnnotationProcessors.AddAll(cfg.GetAnnotationProcessorPluginClasses(annotation))
				}
			}
		}
	}
	for _, unit := range plan.Units() {
		name, emitted := names[unit.ID()]
		if !emitted {
			continue
		}
		imports := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
		importedClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
		defaultImportSamePackageClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
		exports := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
		externalExportedClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
		defaultImportSamePackageExportedClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
		ownClasses := sorted_set.NewSortedSetFn(unit.DeclaredClasses(), types.ClassNameLess)
		annotationProcessors := coarseAnnotationProcessors.Clone()
		for _, facts := range unit.Facts() {
			declared := sorted_set.NewSortedSetFn(facts.DeclaredClasses(), types.ClassNameLess)
			localOuter := declaredOuterClassNames(declared)
			addNonLocalImportsAndExports(imports, importedClasses, exports, externalExportedClasses,
				sorted_set.NewSortedSetFn(facts.ImportedClasses(), types.ClassNameLess),
				sorted_set.NewSortedSetFn(facts.ImportedPackages(), types.PackageNameLess),
				sorted_set.NewSortedSetFn(facts.ExportedClasses(), types.ClassNameLess),
				facts.PackageName(), localOuter)
			addClassesFilteringOutOwnPackage(defaultImportSamePackageClasses,
				facts.DefaultImportSamePackageClasses(), facts.PackageName(), localOuter)
			addClassesFilteringOutOwnPackage(defaultImportSamePackageExportedClasses,
				facts.DefaultImportSamePackageExportedClasses(), facts.PackageName(), localOuter)
			for _, filename := range facts.Files() {
				if strings.HasSuffix(filename, ".java") {
					file := javaFile{pathRelativeToBazelWorkspaceRoot: filename, pkg: facts.PackageName()}
					ownClasses.Add(*file.ClassName())
				}
			}
			for className := range facts.PerClassMetadata() {
				ownClasses.Add(types.NewClassName(facts.PackageName(), strings.TrimPrefix(className, facts.PackageName().Name+".")))
			}
			addAnnotationProcessorClassesAndExtraImports(cfg, facts, annotationProcessors, imports, importedClasses)
		}
		packages := sorted_set.NewSortedSetFn(unit.Packages(), types.PackageNameLess)
		imports, importedClasses = filterImportsInModule(imports, importedClasses, packages, ownClasses)
		exports, externalExportedClasses = filterNamespaceClassesInModule(exports, externalExportedClasses, packages, ownClasses)
		_, defaultImportSamePackageClasses = filterNamespaceClassesInModule(
			sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess), defaultImportSamePackageClasses, packages, ownClasses)
		_, defaultImportSamePackageExportedClasses = filterNamespaceClassesInModule(
			sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess), defaultImportSamePackageExportedClasses, packages, ownClasses)
		if cfg.ModuleGranularity() != "scc" {
			exports = exports.Filter(func(pkg types.PackageName) bool { return !packages.Contains(pkg) })
		}
		filesForKind := unit.Files()
		if cfg.ModuleGranularity() != "scc" {
			filesForKind = coarseFiles
		}
		kind := libraryKindForSources(filesForKind)
		for _, main := range unit.MainClasses() {
			mainLibraryNames[main.FullyQualifiedClassName()] = name
		}
		// Preserve the existing resource attachment to every aggregate library.
		l.generateJavaLibrary(generateJavaLibraryArgs{
			File:                                    args.File,
			Kinds:                                   classifierFor(args.Config),
			Rel:                                     args.Rel,
			LibraryKind:                             kind,
			Result:                                  res,
			Config:                                  cfg,
			Name:                                    name,
			Srcs:                                    unit.Files(),
			SourceSet:                               unit.SourceSet(),
			ComponentID:                             provider.ComponentID(plan.Root() + ":" + string(unit.SourceSet())),
			SourceFacts:                             unit.Facts(),
			ResourcesDirectRefs:                     resourcesDirectRefs,
			ResourcesRuntimeDep:                     resourcesRuntimeDep,
			Packages:                                packages,
			Imports:                                 imports,
			ImportedClasses:                         importedClasses,
			DefaultImportSamePackageClasses:         defaultImportSamePackageClasses,
			Exports:                                 exports,
			ExportedClasses:                         ownClasses,
			ExternalExportedClasses:                 externalExportedClasses,
			DefaultImportSamePackageExportedClasses: defaultImportSamePackageExportedClasses,
			AnnotationProcessors:                    annotationProcessors,
			TestOnly:                                cfg.TestOnly() || unit.SourceSet() == supportSourceSet,
			Dependencies:                            dependencies[unit.ID()],
		})
		if !cfg.TestOnly() && unit.SourceSet() == productionSourceSet && cfg.ModuleGranularity() != "package" {
			productionLibraries = append(productionLibraries, res.Gen[len(res.Gen)-1])
		}
	}
	return mainLibraryNames, productionLibraries
}

func libraryKindForSources(files []string) string {
	for _, file := range files {
		if strings.HasSuffix(file, ".kt") {
			return "kt_jvm_library"
		}
	}
	return "java_library"
}

func sourceFactAnnotations(facts compilation.SourceFacts) *sorted_set.SortedSet[types.ClassName] {
	annotations := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
	for _, metadata := range facts.PerClassMetadata() {
		for _, annotation := range metadata.AnnotationClassNames() {
			annotations.Add(annotation)
		}
		for _, methods := range []map[string][]types.ClassName{metadata.MethodAnnotationClassNames(), metadata.FieldAnnotationClassNames()} {
			for _, values := range methods {
				for _, annotation := range values {
					annotations.Add(annotation)
				}
			}
		}
	}
	return annotations
}

func (l *javaLang) collectRuntimeDeps(kind, name string, file *rule.File) *sorted_set.SortedSet[label.Label] {
	if file != nil && kindSpecs[kind].roles&roleExport != 0 {
		for _, existing := range file.Rules {
			if existing.Name() == name {
				clearGeneratedKotlinRuntime(existing)
			}
		}
	}
	return l.collectExistingLabelAttr(name, "runtime_deps", file)
}

func (l *javaLang) collectExistingLabelAttr(name, attrName string, file *rule.File) *sorted_set.SortedSet[label.Label] {
	labels := sorted_set.NewSortedSetFn([]label.Label{}, labelLess)
	if file == nil {
		return labels
	}

	for _, r := range file.Rules {
		if r.Name() != name {
			continue
		}

		// This does not support non-string list values.
		// Currently, that means if a target has a runtime_deps of a different
		// kind (e.g. a select), we will remove it. Hopefully in the future we
		// can be less destructive.
		for _, value := range r.AttrStrings(attrName) {
			parsedLabel, err := label.Parse(value)
			if err != nil {
				l.logger.Error().
					Str("file.Pkg", file.Pkg).
					Str("name", name).
					Str("attr", attrName).
					Str("value", value).
					Err(err).
					Msg("label parse error")
				l.hasHadErrors = true
				continue
			}
			labels.Add(parsedLabel)
		}
		break
	}

	return labels
}

func generateProtoLibraries(l *javaLang, args language.GenerateArgs, log zerolog.Logger, res *language.GenerateResult, cfg *javaconfig.Config) {
	var protoRuleNames []string
	protoPackages := make(map[string]proto.Package)
	protoFileInfo := make(map[string]proto.FileInfo)
	for _, r := range args.OtherGen {
		if r.Kind() != "proto_library" {
			continue
		}
		pkg := r.PrivateAttr(proto.PackageKey).(proto.Package)
		protoPackages[r.Name()] = pkg
		for name, info := range pkg.Files {
			protoFileInfo[name] = info
		}
		protoRuleNames = append(protoRuleNames, r.Name())
	}
	sort.Strings(protoRuleNames)

	// Remove Java companions when the proto language removes their proto_library.
	for _, r := range args.OtherEmpty {
		if r.Kind() != "proto_library" {
			continue
		}
		jplName, jglName, jlName := privateproto.RuleNames(r.Name())
		res.Empty = append(res.Empty,
			rule.NewRule("java_proto_library", jplName),
			rule.NewRule("java_grpc_library", jglName),
			rule.NewRule("java_library", jlName),
		)
	}

	for _, protoRuleName := range protoRuleNames {
		protoPackage := protoPackages[protoRuleName]

		jplName, jglName, jlName := privateproto.RuleNames(protoRuleName)

		rjpl := rule.NewRule("java_proto_library", jplName)
		rjpl.SetAttr("deps", []string{":" + protoRuleName})
		res.Gen = append(res.Gen, rjpl)
		res.Imports = append(res.Imports, types.ResolveInput{})

		generateServices := protoPackage.HasServices && cfg.GenerateProtoServices()
		if generateServices {
			r := rule.NewRule("java_grpc_library", jglName)
			r.SetAttr("srcs", []string{":" + protoRuleName})
			r.SetAttr("deps", []string{":" + jplName})
			res.Gen = append(res.Gen, r)
			res.Imports = append(res.Imports, types.ResolveInput{})
		}

		rjl := rule.NewRule("java_library", jlName)
		rjl.SetAttr("visibility", []string{"//:__subpackages__"})
		var exports []string
		if generateServices {
			exports = append(exports, ":"+jglName)
		}
		rjl.SetAttr("exports", append(exports, ":"+jplName))
		packageName := types.NewPackageName(protoPackage.Options["java_package"])
		log.Debug().Str("pkg", packageName.Name).Msg("adding the proto import statement")
		rjl.SetPrivateAttr(packagesKey, []types.ResolvableJavaPackage{*types.NewResolvableJavaPackage(packageName, false, false)})

		// Extract class names from proto files for class-level resolution.
		// Proto compilation always generates an outer class and gRPC service stubs.
		// With java_multiple_files it also generates top-level messages, enums, and
		// an OrBuilder interface for each top-level message.
		protoClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
		for _, fileInfo := range protoPackage.Files {
			layout := privateproto.InspectJavaLayout(fileInfo)
			protoClasses.AddAll(privateproto.GeneratedClasses(fileInfo, layout, packageName))
		}
		if protoClasses.Len() > 0 {
			classes := protoClasses.SortedSlice()
			rjl.SetPrivateAttr(classesKey, classes)
			ruleLabel := label.New("", args.Rel, jlName)
			classNames := make([]string, 0, len(classes))
			for _, c := range classes {
				classNames = append(classNames, c.BareOuterClassName())
			}
			log.Debug().
				Str("rule", jlName).
				Str("label", ruleLabel.String()).
				Strs("classes", classNames).
				Msg("registered proto classes for class-level resolution")
		}

		res.Gen = append(res.Gen, rjl)
		res.Imports = append(res.Imports, types.ResolveInput{
			PackageNames: sorted_set.NewSortedSetFn([]types.PackageName{packageName}, types.PackageNameLess),
		})
	}
}

// We exclude intra-target imports because otherwise we'd get self-dependencies come resolve time.
// toExports is optional and may be nil. All other parameters are required and must be non-nil.
func addNonLocalImportsAndExports(toImports *sorted_set.SortedSet[types.PackageName], toImportedClasses *sorted_set.SortedSet[types.ClassName], toExports *sorted_set.SortedSet[types.PackageName], toExportedClasses *sorted_set.SortedSet[types.ClassName], fromImportedClasses *sorted_set.SortedSet[types.ClassName], fromPackages *sorted_set.SortedSet[types.PackageName], fromExportedClasses *sorted_set.SortedSet[types.ClassName], pkg types.PackageName, localClasses map[string]struct{}) {
	toImports.AddAll(fromPackages)
	addFilteringOutOwnPackage(toImports, toImportedClasses, fromImportedClasses, pkg, localClasses)
	if toExports != nil {
		addFilteringOutOwnPackage(toExports, toExportedClasses, fromExportedClasses, pkg, localClasses)
	}
}

// filterImportsInModule drops package-level imports satisfied by the same
// module, but preserves class-level imports unless the module declares them.
// The resolver needs those remaining classes to find a different workspace
// target that supplies an undeclared class in a split package.
func filterImportsInModule(packages *sorted_set.SortedSet[types.PackageName], classes *sorted_set.SortedSet[types.ClassName], modulePackages *sorted_set.SortedSet[types.PackageName], declaredClasses *sorted_set.SortedSet[types.ClassName]) (*sorted_set.SortedSet[types.PackageName], *sorted_set.SortedSet[types.ClassName]) {
	packages, classes =
		filterNamespaceClassesInModule(packages, classes, modulePackages, declaredClasses)
	return packages.Filter(func(p types.PackageName) bool {
		return !modulePackages.Contains(p)
	}), classes
}

// filterNamespaceClassesInModule removes parser-produced classes that are
// actually owned package namespaces or locally declared classes. Declaration
// matching keeps undeclared external split-package classes visible.
func filterNamespaceClassesInModule(packages *sorted_set.SortedSet[types.PackageName], classes *sorted_set.SortedSet[types.ClassName], modulePackages *sorted_set.SortedSet[types.PackageName], declaredClasses *sorted_set.SortedSet[types.ClassName]) (*sorted_set.SortedSet[types.PackageName], *sorted_set.SortedSet[types.ClassName]) {
	ownedPackageNames := make(map[string]struct{}, modulePackages.Len())
	for _, modulePackage := range modulePackages.SortedSlice() {
		ownedPackageNames[modulePackage.Name] = struct{}{}
	}
	declaredClassNames := make(map[string]struct{}, declaredClasses.Len())
	for _, declaredClass := range declaredClasses.SortedSlice() {
		declaredClassNames[declaredClass.FullyQualifiedClassName()] = struct{}{}
	}
	falseClassPackages := make(map[types.PackageName]struct{})
	filteredClasses := classes.Filter(func(class types.ClassName) bool {
		className := class.FullyQualifiedClassName()
		_, owned := ownedPackageNames[className]
		for candidate := className; !owned && candidate != ""; {
			if _, declared := declaredClassNames[candidate]; declared {
				owned = true
				break
			}
			lastDot := strings.LastIndexByte(candidate, '.')
			if lastDot < 0 {
				break
			}
			candidate = candidate[:lastDot]
		}
		if owned {
			falseClassPackages[class.PackageName()] = struct{}{}
		}
		return !owned
	})
	filteredPackages := packages.Filter(func(pkg types.PackageName) bool {
		_, excluded := falseClassPackages[pkg]
		return !excluded
	})
	return filteredPackages, filteredClasses
}

func declaredOuterClassNames(classes *sorted_set.SortedSet[types.ClassName]) map[string]struct{} {
	names := make(map[string]struct{}, classes.Len())
	for _, class := range classes.SortedSlice() {
		names[class.BareOuterClassName()] = struct{}{}
	}
	return names
}

func addClassesFilteringOutOwnPackage(toClasses *sorted_set.SortedSet[types.ClassName], from []types.ClassName, ownPackage types.PackageName, localOuterClassNames map[string]struct{}) {
	for _, candidate := range from {
		if ownPackage == candidate.PackageName() {
			if _, ok := localOuterClassNames[candidate.BareOuterClassName()]; ok {
				continue
			}
		}
		if candidate.PackageName().Name == "" {
			continue
		}
		toClasses.Add(candidate)
	}
}

func attachDefaultImportSamePackageClasses(res *language.GenerateResult, candidates *sorted_set.SortedSet[types.ClassName]) {
	if candidates == nil || candidates.Len() == 0 {
		return
	}
	if len(res.Imports) == 0 {
		return
	}
	if input, ok := res.Imports[len(res.Imports)-1].(types.ResolveInput); ok {
		input.DefaultImportSamePackageClasses = candidates
		res.Imports[len(res.Imports)-1] = input
	}
}

func addFilteringOutOwnPackage(to *sorted_set.SortedSet[types.PackageName], toClasses *sorted_set.SortedSet[types.ClassName], from *sorted_set.SortedSet[types.ClassName], ownPackage types.PackageName, localOuterClassNames map[string]struct{}) {
	for _, fromPackage := range from.SortedSlice() {
		if ownPackage == fromPackage.PackageName() {
			if _, ok := localOuterClassNames[fromPackage.BareOuterClassName()]; ok {
				continue
			}
		}
		// A lowercase top-level Java class is parsed as another package segment.
		// Filter it only when that exact first suffix segment is a class declared
		// by this source set; unrelated subpackages must remain dependencies.
		ownPackagePrefix := ownPackage.Name + "."
		fullClassName := fromPackage.FullyQualifiedClassName()
		if ownPackage.Name != "" && strings.HasPrefix(fullClassName, ownPackagePrefix) {
			firstSuffixSegment := strings.SplitN(strings.TrimPrefix(fullClassName, ownPackagePrefix), ".", 2)[0]
			if _, ok := localOuterClassNames[firstSuffixSegment]; ok {
				continue
			}
		}

		if fromPackage.PackageName().Name == "" {
			continue
		}

		to.Add(fromPackage.PackageName())
		if toClasses != nil {
			toClasses.Add(fromPackage)
		}
	}
}
func (l *javaLang) testHelperClasses(cfg *javaconfig.Config, facts compilation.SourceFacts) (*sorted_set.SortedSet[types.ClassName], error) {
	classes := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
	files := facts.Files()
	helperFiles := []string{}
	hasKotlin := false
	for _, filename := range files {
		hasKotlin = hasKotlin || strings.HasSuffix(filename, ".kt")
		if !cfg.IsJavaTestFile(filepath.Base(filename)) {
			helperFiles = append(helperFiles, filepath.Base(filename))
		}
	}
	if len(helperFiles) == 0 {
		return classes, nil
	}
	// Package facts do not distinguish declarations in test files from helper sources.
	if hasKotlin && len(helperFiles) != len(files) {
		pkg, err := l.parser.ParsePackage(context.Background(), &javaparser.ParsePackageRequest{
			Rel: facts.Directory(), Files: helperFiles,
		})
		if err != nil {
			return nil, err
		}
		facts, err = javaparser.SourceFactsFromPackage(facts.Directory(), testSourceSet, pkg)
		if err != nil {
			return nil, err
		}
	}
	for _, cls := range facts.DeclaredClasses() {
		classes.Add(cls)
	}
	if hasKotlin {
		for className := range facts.PerClassMetadata() {
			classes.Add(types.NewClassName(facts.PackageName(), strings.TrimPrefix(className, facts.PackageName().Name+".")))
		}
	}
	return classes, nil
}

func accumulateJavaFile(cfg *javaconfig.Config, testJavaFiles, testHelperJavaFiles *sorted_set.SortedSet[javaFile], separateTestJavaFiles map[javaFile]separateJavaTestReasons, file javaFile, perClassMetadata map[string]compilation.PerClassMetadata, log zerolog.Logger) {
	if cfg.IsJavaTestFile(filepath.Base(file.pathRelativeToBazelWorkspaceRoot)) {
		annotationClassNames := make(map[string]struct{})
		// We attribute annotations on inner classes as if they apply to the outer class, so we need to strip inner class names when comparing.
		for class, metadataForClass := range perClassMetadata {
			className, err := types.ParseClassNameInPackage(class, file.ClassName().PackageName())
			if err != nil {
				log.Warn().Err(err).Str("class-name", class).Msg("Failed to parse class name which was seen to have an annotation")
				continue
			}
			if className.FullyQualifiedOuterClassName() == file.ClassName().FullyQualifiedOuterClassName() {
				for _, annotation := range metadataForClass.AnnotationClassNames() {
					annotationClassNames[annotation.FullyQualifiedClassName()] = struct{}{}
				}
				for _, annotations := range metadataForClass.MethodAnnotationClassNames() {
					for _, annotation := range annotations {
						annotationClassNames[annotation.FullyQualifiedClassName()] = struct{}{}
					}
				}
			}
		}

		perFileAttrs := make(map[string]bzl.Expr)
		wrapper := ""
		for _, annotationClassName := range slices.Sorted(maps.Keys(annotationClassNames)) {
			if attrs, ok := cfg.AttributesForAnnotation(annotationClassName); ok {
				for k, v := range attrs {
					if old, ok := perFileAttrs[k]; ok {
						log.Error().Str("file", file.pathRelativeToBazelWorkspaceRoot).Msgf("Saw conflicting attr overrides from annotations for attribute %v: %v and %v. Picking one at random.", k, old, v)
					}
					perFileAttrs[k] = v
				}
			}
			newWrapper, ok := cfg.WrapperForAnnotation(annotationClassName)
			if ok {
				if wrapper != "" {
					log.Error().Str("file", file.pathRelativeToBazelWorkspaceRoot).Msgf("Saw conflicting wrappers from annotations: %v and %v. Picking one at random.", wrapper, newWrapper)
				}
				wrapper = newWrapper
			}
		}
		testJavaFiles.Add(file)
		if len(perFileAttrs) > 0 || wrapper != "" {
			separateTestJavaFiles[file] = separateJavaTestReasons{
				attributes: perFileAttrs,
				wrapper:    wrapper,
			}
		}
	} else {
		testHelperJavaFiles.Add(file)
	}
}

func (l *javaLang) replaceTestCompilation(file *rule.File, name, kind string, replacement *rule.Rule, kinds kindClassifier) {
	if file == nil {
		return
	}
	info := l.Kinds()[kind]
	for _, existing := range file.Rules {
		if existing.Name() != name || !kinds.matches(existing.Kind(), kind) || existing.ShouldKeep() {
			continue
		}
		if kind != "java_test_suite" && !ruleIsTestOnly(existing) {
			continue
		}
		if replacement != nil && existing.Attr("tags") != nil {
			replacement.SetAttr("tags", existing.Attr("tags"))
			*replacement.AttrComments("tags") = *existing.AttrComments("tags")
		}
		// Gazelle cannot merge a replacement of a different kind with the same name.
		empty := rule.NewRule(existing.Kind(), name)
		rule.MergeRules(empty, existing, info.MergeableAttrs, file.Path)
		rule.MergeRules(empty, existing, info.ResolveAttrs, file.Path)
		if existing.IsEmpty(info) {
			existing.Delete()
		} else if replacement != nil {
			// Retained inputs belong to the replacement, not a macro without srcs.
			replacementInfo := l.Kinds()[replacement.Kind()]
			for _, attr := range existing.AttrKeys() {
				if attr != "name" && attr != "tags" && !replacementInfo.MergeableAttrs[attr] && !replacementInfo.ResolveAttrs[attr] {
					existing.DelAttr(attr)
				}
			}
			if mappedKind, err := kinds.mappedName(replacement.Kind()); err == nil {
				existing.SetKind(mappedKind)
				existing.SetName(replacement.Name())
			}
		}
	}
	file.Sync()
}

// transitionExistingLibraryKind lets Gazelle merge a library while its generated kind
// changes within the same family: Java to Kotlin or Kotlin to Java, for both libraries
// and source-bearing exports. Gazelle otherwise rejects a same-name/different-kind match,
// leaves the stale parsed rule in the index, and loses the generated rule's private package
// and class ownership metadata for the resolve phase.
//
// desiredKind is always an unmapped kind, because generation names the kinds it wants and
// Gazelle applies map_kind afterwards. The kind on the existing rule comes from the BUILD
// file, so it may already be mapped or aliased. The classifier compares both forms and
// rewrites same-family rules to the final mapped kind so the later merge still matches.
func transitionExistingLibraryKind(file *rule.File, name, desiredKind string, kinds kindClassifier) {
	if file == nil {
		return
	}
	for _, existing := range file.Rules {
		if existing.Name() != name || existing.ShouldKeep() {
			continue
		}
		if kinds.matches(existing.Kind(), desiredKind) {
			// Already the kind Gazelle is about to generate.
			return
		}
		sameFamily := (kinds.hasRole(desiredKind, roleSourceLibrary) && kinds.hasRole(existing.Kind(), roleSourceLibrary)) ||
			(kinds.hasRole(desiredKind, roleExport) && kinds.hasRole(existing.Kind(), roleExport))
		if sameFamily {
			if mapped, err := kinds.mappedName(desiredKind); err == nil {
				existing.SetKind(mapped)
			}
		}
		return
	}
}

func generatedLibraryKind(file *rule.File, name, desiredKind string, kinds kindClassifier) string {
	if file == nil {
		return desiredKind
	}
	exportKind := ""
	switch desiredKind {
	case "java_library":
		exportKind = "java_export"
	case "kt_jvm_library":
		exportKind = "kt_jvm_export"
	default:
		return desiredKind
	}
	for _, existing := range file.Rules {
		if existing.Name() == name && kinds.hasRole(existing.Kind(), roleExport) {
			return exportKind
		}
	}
	return desiredKind
}

func subtreeExport(c *config.Config, rel string, file *rule.File) *rule.Rule {
	cfg := configFor(c, rel)
	if file != nil && cfg != nil && cfg.ExtensionEnabled() {
		for _, r := range file.Rules {
			if r.Name() == cfg.MapLibraryName(filepath.Base(rel)) && classifierFor(c).hasRole(r.Kind(), roleExport) && !r.ShouldKeep() {
				return r
			}
		}
	}
	return nil
}

// Gazelle passes unmapped rule copies to resolvers, so compare their target names.
func isSubtreeExport(c *config.Config, file *rule.File, r *rule.Rule) bool {
	export := subtreeExport(c, file.Pkg, file)
	return export != nil && export.Name() == r.Name()
}

// Publication membership must not become a dependency of its own source compiler.
func separateExportSources(file *rule.File, export *rule.Rule) {
	if len(export.AttrStrings("srcs")) == 0 {
		return
	}
	compiler := rule.NewRule(libraryKindForSources(export.AttrStrings("srcs")), export.Name()+"-sources")
	for _, attr := range export.AttrKeys() {
		switch attr {
		case "name", "maven_coordinates", "manifest_entries", "deploy_env", "excluded_workspaces", "exclusions", "pom_template", "allowed_duplicate_names", "classifier_artifacts", "publish_maven_metadata", "javadocopts":
			continue
		}
		compiler.SetAttr(attr, export.Attr(attr))
		*compiler.AttrComments(attr) = *export.AttrComments(attr)
		switch attr {
		case "visibility", "testonly", "tags", "runtime_deps":
		default:
			export.DelAttr(attr)
		}
	}
	compiler.Insert(file)
	file.Sync()
}

func additionalExportKind(c *config.Config, pkg, kind string) bool {
	cfg := configFor(c, pkg)
	return cfg != nil && cfg.ExtensionEnabled() && classifierFor(c).matches(kind, cfg.AdditionalExportKinds()...)
}

// generateJavaLibraryArgs describes a single java_library target to generate. It groups
// the many per-library attributes that would otherwise be positional arguments,
// several of which share a type and so are easy to transpose by mistake.
type generateJavaLibraryArgs struct {
	File        *rule.File
	Kinds       kindClassifier
	Rel         string
	LibraryKind string
	Result      *language.GenerateResult
	Config      *javaconfig.Config
	Name        string
	// Srcs are workspace-relative paths, projected to labels in their owning
	// Bazel packages during generation.
	Srcs []string
	// ResourcesDirectRefs reference pkg_files targets as the resources attr (module mode).
	ResourcesDirectRefs []string
	// ResourcesRuntimeDep references a resources_lib target added to runtime_deps (package mode).
	ResourcesRuntimeDep             string
	Packages                        *sorted_set.SortedSet[types.PackageName]
	Imports                         *sorted_set.SortedSet[types.PackageName]
	ImportedClasses                 *sorted_set.SortedSet[types.ClassName]
	DefaultImportSamePackageClasses *sorted_set.SortedSet[types.ClassName]
	Exports                         *sorted_set.SortedSet[types.PackageName]
	ExportedClasses                 *sorted_set.SortedSet[types.ClassName]
	// ExternalExportedClasses are classes from outside this rule named in its public
	// API. They are advertised in the exports attr but deliberately not cached as
	// classes this rule provides.
	ExternalExportedClasses                 *sorted_set.SortedSet[types.ClassName]
	DefaultImportSamePackageExportedClasses *sorted_set.SortedSet[types.ClassName]
	AnnotationProcessors                    *sorted_set.SortedSet[types.ClassName]
	TestOnly                                bool
	Dependencies                            []string
	SourceSet                               compilation.SourceSet
	ComponentID                             provider.ComponentID
	SourceFacts                             []compilation.SourceFacts
}

func (l *javaLang) obsoleteBuildFileWillBeEmpty(file *rule.File) bool {
	// Gazelle removes ResolveAttrs in PostResolve and unused managed loads when
	// emitting each BUILD file; simulate both on a copy so parent source labels
	// match final cleanup in AfterResolvingDeps.
	preview, err := rule.LoadData(file.Path, file.Pkg, file.Format())
	if err != nil {
		return false
	}
	c := l.Resolver.obsoleteBuildConfigs[file.Path]
	if empty := l.Resolver.obsoleteBuildEmpty[file.Path]; len(empty) > 0 {
		previewEmpty, kinds, aliasMap := l.previewEmptyMergeInputs(empty, c)
		merger.MergeFile(preview, previewEmpty, nil, merger.PreResolve, kinds, aliasMap)
		merger.MergeFile(preview, previewEmpty, nil, merger.PostResolve, kinds, aliasMap)
	}
	if obsoleteBuildFileOnlyCommentsAndLoads(preview) {
		merger.FixLoads(preview, l.knownLoadsForConfig(c))
	}
	return obsoleteBuildFileIsEmpty(preview)
}

func (l *javaLang) previewEmptyMergeInputs(empty []*rule.Rule, c *config.Config) ([]*rule.Rule, map[string]rule.KindInfo, map[string]string) {
	kinds := l.Kinds()
	previewEmpty := make([]*rule.Rule, 0, len(empty))
	var aliasMap map[string]string
	var kindMap map[string]config.MappedKind
	if c != nil {
		aliasMap = c.AliasMap
		kindMap = c.KindMap
	}
	for _, r := range empty {
		kind := r.Kind()
		if repl, ok := kindMap[kind]; ok && repl.KindName != "" {
			if baseInfo, ok := kinds[kind]; ok {
				kinds[repl.KindName] = baseInfo
			}
			kind = repl.KindName
		}
		previewEmpty = append(previewEmpty, rule.NewRule(kind, r.Name()))
	}
	return previewEmpty, kinds, aliasMap
}

func (l *javaLang) sourceFileLabel(pkg, src string) string {
	for directory := path.Dir(src); directory != pkg && directory != "."; directory = path.Dir(directory) {
		file := l.buildFiles[directory]
		if file == nil {
			continue
		}
		if l.Resolver.obsoleteBuildFiles[file.Path] != nil && l.obsoleteBuildFileWillBeEmpty(file) {
			continue
		}
		return label.New("", directory, strings.TrimPrefix(src, directory+"/")).String()
	}
	return strings.TrimPrefix(src, pkg+"/")
}

func (l *javaLang) generateJavaLibrary(args generateJavaLibraryArgs) {
	kinds := args.Kinds
	args.LibraryKind = generatedLibraryKind(args.File, args.Name, args.LibraryKind, kinds)
	transitionExistingLibraryKind(args.File, args.Name, args.LibraryKind, kinds)
	r := rule.NewRule(args.LibraryKind, args.Name)
	sourceSet := args.SourceSet
	if sourceSet == "" {
		sourceSet = productionSourceSet
		if args.TestOnly {
			sourceSet = supportSourceSet
		}
	}
	facts := generatedProviderFacts{kind: args.LibraryKind, sourceSet: sourceSet, component: args.ComponentID, sources: args.SourceFacts, plannedDeps: slices.Clone(args.Dependencies)}
	if args.ExternalExportedClasses != nil {
		facts.publicAPI = args.ExternalExportedClasses.SortedSlice()
	}
	r.SetPrivateAttr(providerFactsKey, facts)

	if plugins := l.collectExistingLabelAttr(args.Name, "plugins", args.File); plugins.Len() > 0 {
		r.SetAttr("plugins", labelsToStrings(plugins.SortedSlice()))
	}

	if kinds.hasRole(args.LibraryKind, roleKotlin) {
		// Record this Kotlin library so the resolver can turn a depender's same-module dep
		// on it into an `associates` (friend) edge, preserving module-wide `internal`.
		lbl := label.New("", args.Rel, args.Name)
		l.kotlinLibraries[lbl.String()] = true

	}

	srcs := make([]string, 0, len(args.Srcs))
	for _, src := range args.Srcs {
		srcs = append(srcs, l.sourceFileLabel(args.Rel, filepath.ToSlash(src)))
	}
	sort.Strings(srcs)

	setDirectSourceSetResources(r, args.File, args.Config, args.ResourcesDirectRefs)

	// This is so we would default ALL runtime_deps to "keep" mode
	runtimeDeps := l.collectRuntimeDeps(args.LibraryKind, args.Name, args.File)

	// Package mode: add resources_lib as runtime_deps
	if args.ResourcesRuntimeDep != "" {
		parsedLabel, err := label.Parse(args.ResourcesRuntimeDep)
		if err != nil {
			l.logger.Error().Err(err).Str("label", args.ResourcesRuntimeDep).Msg("Failed to parse resources runtime dep label")
		} else {
			runtimeDeps.Add(parsedLabel)
		}
	}

	if runtimeDeps.Len() > 0 {
		r.SetAttr("runtime_deps", labelsToStrings(runtimeDeps.SortedSlice()))
	}
	if kinds.hasRole(args.LibraryKind, roleExport) && args.File != nil {
		for _, existing := range args.File.Rules {
			if existing.Name() != args.Name || existing.Attr("runtime_deps") == nil || keepsAttribute(existing, "runtime_deps") {
				continue
			}
			// Resolution must retain conditional dependencies when adding stdlib.
			runtime := existing.Attr("runtime_deps")
			for _, dependency := range runtimeDeps.SortedSlice() {
				if !hasUnconditionalLabel(runtime, dependency.String()) {
					runtime = appendUnconditionalLabel(runtime, &bzl.StringExpr{Value: dependency.String()})
				}
			}
			r.SetAttr("runtime_deps", runtime)
			break
		}
	}

	r.SetAttr("srcs", srcs)
	if len(args.Dependencies) > 0 {
		r.SetAttr("deps", args.Dependencies)
	}
	if !args.TestOnly && args.Config.ModuleGranularity() != "package" {
		args.TestOnly = libraryIsTestOnly(nil, args.File, args.Name)
	}
	if args.TestOnly {
		r.SetAttr("testonly", true)
	}
	// Visibility is independent of testonly: a testonly library still needs to be visible to its
	// (testonly) consumers in other packages -- e.g. a testFixtures source set depended on by tests.
	r.SetAttr("visibility", []string{"//:__subpackages__"})

	resolvablePackages := make([]types.ResolvableJavaPackage, 0, args.Packages.Len())
	for _, pkg := range args.Packages.SortedSlice() {
		resolvablePackages = append(resolvablePackages, *types.NewResolvableJavaPackage(pkg, args.TestOnly, false))
	}
	r.SetPrivateAttr(packagesKey, resolvablePackages)
	if args.ExportedClasses != nil {
		classes := args.ExportedClasses.SortedSlice()
		r.SetPrivateAttr(classesKey, classes)
	}
	args.Result.Gen = append(args.Result.Gen, r)

	// ExportedClassNames additionally carries external classes named in this rule's
	// public API (e.g. extension-function signatures) so the exports attr can be
	// resolved at class granularity for split Maven packages. These are deliberately
	// NOT in classesKey above: this rule does not define them, so it
	// must not advertise itself as their provider.
	exportedClassNames := args.ExportedClasses
	if args.ExternalExportedClasses != nil && args.ExternalExportedClasses.Len() > 0 {
		if exportedClassNames == nil {
			exportedClassNames = args.ExternalExportedClasses
		} else {
			exportedClassNames = args.ExportedClasses.Clone()
			exportedClassNames.AddAll(args.ExternalExportedClasses)
		}
	}

	resolveInput := types.ResolveInput{
		PackageNames:                            args.Packages,
		ImportedPackageNames:                    args.Imports,
		ImportedClasses:                         args.ImportedClasses,
		ExportedPackageNames:                    args.Exports,
		ExportedClassNames:                      exportedClassNames,
		DefaultImportSamePackageClasses:         args.DefaultImportSamePackageClasses,
		DefaultImportSamePackageExportedClasses: args.DefaultImportSamePackageExportedClasses,
		AnnotationProcessors:                    args.AnnotationProcessors,
	}
	args.Result.Imports = append(args.Result.Imports, resolveInput)
}

func clearExistingTestOnly(file *rule.File, name string) {
	if file == nil {
		return
	}
	for _, existing := range file.Rules {
		if existing.Name() == name && canClearTestOnly(existing) {
			existing.DelAttr("testonly")
		}
	}
}

func canClearTestOnly(r *rule.Rule) bool {
	if _, known := ruleTestOnlyValue(r); !known || r.ShouldKeep() {
		return false
	}
	if r.Attr("testonly") == nil {
		return true
	}
	attribute := &bzl.AssignExpr{Comments: *r.AttrComments("testonly")}
	return !rule.ShouldKeep(attribute) && !rule.ShouldKeep(r.Attr("testonly"))
}

func javaFileClassNames(file javaFile) []types.ClassName {
	class := *file.ClassName()
	classes := []types.ClassName{class}
	if strings.HasSuffix(file.pathRelativeToBazelWorkspaceRoot, ".kt") {
		classes = append(classes, types.NewClassName(file.pkg, class.BareOuterClassName()+"Kt"))
	}
	return classes
}

func indexJavaFileClasses(javaFiles *sorted_set.SortedSet[javaFile]) map[string]struct{} {
	classes := make(map[string]struct{})
	if javaFiles == nil {
		return classes
	}
	for _, file := range javaFiles.SortedSlice() {
		for _, class := range javaFileClassNames(file) {
			classes[class.FullyQualifiedClassName()] = struct{}{}
		}
	}
	return classes
}

// javaFileClassesOwnMain reports whether main is compiled from one of the indexed
// source files. Parser mains are package-relative strings passed to NewClassName,
// so a nested main may be stored as the apparent outer name "Outer.Inner" rather
// than ClassName.innerClassNames. Walk dotted prefixes down to the source owner
// instead of relying on FullyQualifiedOuterClassName to normalize that shape.
func javaFileClassesOwnMain(classes map[string]struct{}, main types.ClassName) bool {
	candidate := main.FullyQualifiedClassName()
	packageName := main.PackageName().Name
	for {
		if _, ok := classes[candidate]; ok {
			return true
		}
		lastSep := strings.LastIndexAny(candidate, ".$")
		if lastSep < 0 || (packageName != "" && lastSep <= len(packageName)) {
			return false
		}
		candidate = candidate[:lastSep]
	}
}

func (l *javaLang) processJavaBinary(file *rule.File, rel string, allMains *sorted_set.SortedSet[types.ClassName], testOwnedJavaFiles *sorted_set.SortedSet[javaFile], mainLibraryNames map[string]string, res *language.GenerateResult, cfg *javaconfig.Config) {
	defaultLibraryName := cfg.MapLibraryName(filepath.Base(rel))
	var testOwnedJavaClasses map[string]struct{}
	for _, m := range allMains.SortedSlice() {
		// Lazily populate because java_binaries are pretty rare
		if testOwnedJavaClasses == nil {
			testOwnedJavaClasses = indexJavaFileClasses(testOwnedJavaFiles)
		}
		if javaFileClassesOwnMain(testOwnedJavaClasses, m) {
			// Gazelle only removes an obsolete existing rule when the generator emits
			// an Empty stub. Match the default generated name so custom-named,
			// intentionally hand-owned binaries for the same main remain untouched.
			res.Empty = append(res.Empty, rule.NewRule("java_binary", m.BareOuterClassName()))
			continue
		}
		if !cfg.GenerateBinary() {
			continue
		}
		libraryName := defaultLibraryName
		if owner, ok := mainLibraryNames[m.FullyQualifiedClassName()]; ok {
			libraryName = owner
		}
		testonly := libraryIsTestOnly(res.Gen, file, libraryName)
		l.generateJavaBinary(file, m, libraryName, defaultLibraryName, testonly, res)
	}
}

func libraryIsTestOnly(generated []*rule.Rule, file *rule.File, name string) bool {
	var existing []*rule.Rule
	if file != nil {
		existing = file.Rules
	}
	for _, rules := range [][]*rule.Rule{generated, existing} {
		for _, r := range rules {
			if r.Name() == name && ruleIsTestOnly(r) {
				return true
			}
		}
	}
	return false
}

func (l *javaLang) generateJavaBinary(file *rule.File, m types.ClassName, libName, defaultLibName string, testonly bool, res *language.GenerateResult) {
	const ruleKind = "java_binary"
	name := m.BareOuterClassName()
	r := rule.NewRule("java_binary", name) // FIXME check collision on name
	r.SetAttr("main_class", m.FullyQualifiedClassName())

	if testonly {
		r.SetAttr("testonly", true)
	}

	runtimeDeps := l.collectRuntimeDeps(ruleKind, name, file)
	if libName != defaultLibName {
		// A previous run may have generated the coarse default before SCC ownership was
		// available. Remove only that relative label; preserve every reviewed runtime dep.
		runtimeDeps = runtimeDeps.Filter(func(dep label.Label) bool {
			return !dep.Relative || dep.Name != defaultLibName
		})
	}
	runtimeDeps.Add(label.Label{Name: libName, Relative: true})
	r.SetAttr("runtime_deps", labelsToStrings(runtimeDeps.SortedSlice()))
	r.SetAttr("visibility", []string{"//visibility:public"})
	res.Gen = append(res.Gen, r)
	res.Imports = append(res.Imports, types.ResolveInput{
		PackageNames: sorted_set.NewSortedSetFn([]types.PackageName{m.PackageName()}, types.PackageNameLess),
	})
}

func (l *javaLang) generateJavaTest(file *rule.File, pathToPackageRelativeToBazelWorkspace string, mavenRepositoryName string, f javaFile, includePackageInName bool, imports *sorted_set.SortedSet[types.PackageName], importedClasses *sorted_set.SortedSet[types.ClassName], annotationProcessorClasses *sorted_set.SortedSet[types.ClassName], depOnTestHelpers *string, wrapper string, extraAttributes map[string]bzl.Expr, res *language.GenerateResult) {
	className := f.ClassName()
	fullyQualifiedTestClass := className.FullyQualifiedClassName()
	testName := javaTestTargetName(f, includePackageInName)

	javaRuleKind := "java_test"
	if importsJunit5(imports) {
		javaRuleKind = "java_junit5_test"
	}

	runtimeDeps := l.collectRuntimeDeps(javaRuleKind, testName, file)
	if importsJunit5(imports) {
		// This should probably register imports here, and then allow the
		// resolver to resolve this to an artifact, but we don't currently wire
		// up the resolver to do this. We probably should.
		// In the mean time, hard-code some labels.
		for _, artifact := range junit5RuntimeDeps {
			runtimeDeps.Add(maven.LabelFromArtifact(mavenRepositoryName, artifact))
		}
	}

	ruleKind := javaRuleKind
	if wrapper != "" {
		ruleKind = wrapper
	}

	r := rule.NewRule(ruleKind, testName)
	if wrapper != "" {
		r.AddArg(&bzl.Ident{Name: javaRuleKind})
	}

	path := strings.TrimPrefix(filepath.ToSlash(f.pathRelativeToBazelWorkspaceRoot), filepath.ToSlash(pathToPackageRelativeToBazelWorkspace+"/"))
	r.SetAttr("srcs", []string{path})
	r.SetAttr("test_class", fullyQualifiedTestClass)
	r.SetPrivateAttr(packagesKey, []types.ResolvableJavaPackage{*types.NewResolvableJavaPackage(f.pkg, true, false)})

	if depOnTestHelpers != nil {
		r.SetAttr("deps", []string{*depOnTestHelpers})
	}

	if runtimeDeps.Len() != 0 {
		r.SetAttr("runtime_deps", labelsToStrings(runtimeDeps.SortedSlice()))
	}

	r.SetPrivateAttr("java_test_attributes", extraAttributes)
	for k, v := range extraAttributes {
		r.SetAttr(k, v)
	}

	res.Gen = append(res.Gen, r)
	testImports := imports.Clone()
	testImports.Add(f.pkg)

	resolveInput := types.ResolveInput{
		PackageNames:         sorted_set.NewSortedSetFn([]types.PackageName{f.pkg}, types.PackageNameLess),
		ImportedPackageNames: testImports,
		ImportedClasses:      importedClasses,
		AnnotationProcessors: annotationProcessorClasses,
	}
	res.Imports = append(res.Imports, resolveInput)
}

func importsJunit4(imports *sorted_set.SortedSet[types.PackageName]) bool {
	return imports.Contains(types.NewPackageName("org.junit"))
}

// Determines whether the given import is part of the JUnit Pioneer extension pack for JUnit 5. Only the beginning of
// the string is considered here to cover classes imported from different sub-packages: org.junitpioneer.vintage.Test,
// org.junitpioneer.jupiter.RetryingTest, org.junitpioneer.jupiter.cartesian.CartesianTest, etc.
func importsJunitPioneer(import_ types.PackageName) bool {
	return strings.HasPrefix(import_.Name, "org.junitpioneer.")
}

func importsJunit5(imports *sorted_set.SortedSet[types.PackageName]) bool {
	return imports.Contains(types.NewPackageName("org.junit.jupiter.api")) ||
		imports.Contains(types.NewPackageName("org.junit.jupiter.params")) ||
		imports.Filter(importsJunitPioneer).Len() != 0
}

var junit5RuntimeDeps = []string{
	"org.junit.jupiter:junit-jupiter-engine",
	"org.junit.platform:junit-platform-launcher",
	"org.junit.platform:junit-platform-reporting",
}

func (l *javaLang) generateJavaTestSuite(file *rule.File, name string, srcs []string, packageNames *sorted_set.SortedSet[types.PackageName], mavenRepositoryName string, imports *sorted_set.SortedSet[types.PackageName], importedClasses *sorted_set.SortedSet[types.ClassName], annotationProcessorClasses *sorted_set.SortedSet[types.ClassName], customTestSuffixes []string, hasHelpers bool, res *language.GenerateResult) {
	const ruleKind = "java_test_suite"
	r := rule.NewRule(ruleKind, name)
	if plugins := l.collectExistingLabelAttr(name, "plugins", file); plugins.Len() > 0 {
		r.SetAttr("plugins", labelsToStrings(plugins.SortedSlice()))
	}
	r.SetAttr("srcs", srcs)
	resolvablePackages := make([]types.ResolvableJavaPackage, 0, packageNames.Len())
	r.SetPrivateAttr(testPackagesKey, packageNames.SortedSlice())
	if hasHelpers {
		for _, packageName := range packageNames.SortedSlice() {
			resolvablePackages = append(resolvablePackages, *types.NewResolvableJavaPackage(packageName, true, true))
		}
	}
	r.SetPrivateAttr(packagesKey, resolvablePackages)

	runtimeDeps := l.collectRuntimeDeps(ruleKind, name, file)
	if importsJunit5(imports) {
		r.SetAttr("runner", "junit5")
		for _, artifact := range junit5RuntimeDeps {
			runtimeDeps.Add(maven.LabelFromArtifact(mavenRepositoryName, artifact))
		}
		if importsJunit4(imports) {
			runtimeDeps.Add(maven.LabelFromArtifact(mavenRepositoryName, "org.junit.vintage:junit-vintage-engine"))
		}
	}

	// This should probably register imports here, and then allow the resolver to resolve this to an artifact,
	// but we don't currently wire up the resolver to do this.
	// We probably should.
	// In the mean time, hard-code some labels.
	if runtimeDeps.Len() > 0 {
		r.SetAttr("runtime_deps", labelsToStrings(runtimeDeps.SortedSlice()))
	}

	if customTestSuffixes != nil {
		r.SetAttr("test_suffixes", customTestSuffixes)
	}

	res.Gen = append(res.Gen, r)
	suiteImports := imports.Clone()
	suiteImports.AddAll(packageNames)
	resolveInput := types.ResolveInput{
		PackageNames:         packageNames,
		ImportedPackageNames: suiteImports,
		ImportedClasses:      importedClasses,
		AnnotationProcessors: annotationProcessorClasses,
	}
	res.Imports = append(res.Imports, resolveInput)
}

func walkDirInfo(rel string) (walk.DirInfo, bool, error) {
	var (
		info walk.DirInfo
		err  error
		ok   = true
	)
	func() {
		defer func() {
			if r := recover(); r != nil {
				ok = false
			}
		}()
		info, err = walk.GetDirInfo(rel)
	}()
	return info, ok, err
}

// collectWalkResourceFiles returns resource files beneath root relative to root,
// using Gazelle's walk cache so `# gazelle:exclude` and `.bazelignore` apply
// recursively (including with `-r=false`) while stopping at nested BUILD boundaries.
// The second return value is false when the walk cache is not active (e.g. unit tests).
func collectWalkResourceFiles(root, sub string) ([]string, bool) {
	rel := root
	if sub != "" {
		rel = path.Join(root, sub)
	}
	info, ok, err := walkDirInfo(rel)
	if !ok {
		return nil, false
	}
	if err != nil {
		return nil, true
	}
	if sub != "" && info.File != nil {
		return nil, true
	}
	var files []string
	for _, f := range info.RegularFiles {
		if f == "BUILD" || f == "BUILD.bazel" || isJvmSourceFile(f) {
			continue
		}
		if sub != "" {
			files = append(files, path.Join(sub, f))
		} else {
			files = append(files, f)
		}
	}
	for _, d := range info.Subdirs {
		if d == "BUILD" || d == "BUILD.bazel" {
			continue
		}
		nextSub := d
		if sub != "" {
			nextSub = path.Join(sub, d)
		}
		subFiles, _ := collectWalkResourceFiles(root, nextSub)
		files = append(files, subFiles...)
	}
	return files, true
}

func hasOwnedResourceFiles(repoRoot, resourcesPath string) (bool, error) {
	if files, usedWalk := collectWalkResourceFiles(resourcesPath, ""); usedWalk {
		return len(files) > 0, nil
	}
	return compilation.HasOwnedResourceFiles(repoRoot, resourcesPath)
}

func (l *javaLang) sourceSetResources(args language.GenerateArgs, cfgs javaconfig.Configs, cfg *javaconfig.Config, aggregateAtRoot, tests bool) (directRefs []string, runtimeDep string, err error) {
	if !cfg.GenerateResources() {
		return nil, "", nil
	}
	sourcesetRoots := sorted_set.NewSortedSet([]string{})
	if !aggregateAtRoot {
		if cfg.SourcesetRoot() != "" {
			sourcesetRoots.Add(cfg.SourcesetRoot())
		}
	} else {
		for directory, facts := range l.sourceFacts {
			if (facts.SourceSet() == testSourceSet) != tests {
				continue
			}
			if !isOwnedByModuleRoot(cfgs, directory, args.Rel) {
				continue
			}
			if mCfg := cfgs[directory]; mCfg != nil && mCfg.SourcesetRoot() != "" {
				sourcesetRoots.Add(mCfg.SourcesetRoot())
			}
		}
		if sourcesetRoots.Len() == 0 && cfg.SourcesetRoot() != "" {
			sourcesetRoots.Add(cfg.SourcesetRoot())
		}
	}

	for _, sourcesetRoot := range sourcesetRoots.SortedSlice() {
		resourcesPath := path.Join(sourcesetRoot, "resources")
		// Nested BUILD boundaries own their files, so they cannot populate this target.
		owned, err := hasOwnedResourceFiles(args.Config.RepoRoot, resourcesPath)
		if err != nil {
			return nil, "", err
		}
		if !owned {
			continue
		}
		if !aggregateAtRoot {
			runtimeDep = "//" + resourcesPath + ":resources_lib"
		} else {
			directRefs = append(directRefs, label.New("", resourcesPath, "resources").String())
		}
	}
	return directRefs, runtimeDep, nil
}

// isDeletedResourcesTarget reports whether lbl is a conventional pkg_files or resources_lib
// target whose resources directory has no owned files.
func isDeletedResourcesTarget(repoRoot string, lbl label.Label, target string) bool {
	if repoRoot == "" || lbl.Repo != "" || path.Base(lbl.Pkg) != "resources" || lbl.Name != target {
		return false
	}
	owned, err := hasOwnedResourceFiles(repoRoot, lbl.Pkg)
	return err == nil && !owned
}

// Recognise the conventional inferred labels before collecting retained inputs.
// Editing the parsed rule also removes stale attributes during Gazelle's merge.
func removeStaleSourceSetResources(repoRoot string, file *rule.File, cfg *javaconfig.Config, kinds kindClassifier, prodDirectRefs []string, prodRuntimeDep string, testDirectRefs []string, testRuntimeDep string) {
	if file == nil {
		return
	}
	resourcesPath := ""
	if cfg.SourcesetRoot() != "" {
		resourcesPath = path.Join(cfg.SourcesetRoot(), "resources")
	}
	parseActiveSet := func(refs []string) map[label.Label]bool {
		set := make(map[label.Label]bool, len(refs))
		for _, ref := range refs {
			if parsed, err := label.Parse(ref); err == nil {
				set[parsed.Abs("", file.Pkg)] = true
			}
		}
		return set
	}
	prodActiveDirect := parseActiveSet(prodDirectRefs)
	testActiveDirect := parseActiveSet(testDirectRefs)
	for _, r := range file.Rules {
		// Only source libraries and tests receive inferred resource references.
		isTest := kinds.isTestRule(cfg, r.Kind())
		if !kinds.hasRole(r.Kind(), roleSourceLibrary|roleExport) && !isTest {
			continue
		}
		activeDirect := prodActiveDirect
		activeRuntimeDep := prodRuntimeDep
		if isTest {
			activeDirect = testActiveDirect
			activeRuntimeDep = testRuntimeDep
		}
		for attr, target := range map[string]string{"resources": "resources", "runtime_deps": "resources_lib"} {
			if r.Attr(attr) == nil {
				continue
			}
			assignment := &bzl.AssignExpr{Comments: *r.AttrComments(attr)}
			list, ok := r.Attr(attr).(*bzl.ListExpr)
			if !ok || r.ShouldKeep() || rule.ShouldKeep(assignment) || rule.ShouldKeep(list) {
				continue
			}
			removed := false
			list.List = slices.DeleteFunc(list.List, func(entry bzl.Expr) bool {
				value, ok := entry.(*bzl.StringExpr)
				if !ok || rule.ShouldKeep(value) {
					return false
				}
				dependency, err := label.Parse(value.Value)
				if err != nil {
					return false
				}
				abs := dependency.Abs("", file.Pkg)
				if attr == "resources" {
					if activeDirect[abs] {
						return false
					}
				} else if activeRuntimeDep != "" {
					if parsed, err := label.Parse(activeRuntimeDep); err == nil && parsed.Abs("", file.Pkg) == abs {
						return false
					}
				}
				matchesConfigured := resourcesPath != "" && abs == label.New("", resourcesPath, target)
				matchesDeleted := isDeletedResourcesTarget(repoRoot, abs, target)
				matches := matchesConfigured || matchesDeleted
				removed = removed || matches
				return matches
			})
			if removed {
				r.DelAttr(attr)
				if len(list.List) > 0 {
					r.SetAttr(attr, list)
					*r.AttrComments(attr) = assignment.Comments
				}
				if attr == "resources" && len(list.List) == 0 && hasInferredResourcePrefix(r, cfg) {
					prefix := &bzl.AssignExpr{Comments: *r.AttrComments("resource_strip_prefix")}
					if !rule.ShouldKeep(prefix) && !rule.ShouldKeep(r.Attr("resource_strip_prefix")) {
						r.DelAttr("resource_strip_prefix")
					}
				}
			}
		}
	}
}

func setDirectSourceSetResources(r *rule.Rule, file *rule.File, cfg *javaconfig.Config, directRefs []string) {
	explicitOverride := r.Attr("resources") != nil
	if len(directRefs) == 0 && !explicitOverride {
		return
	}
	pkg := ""
	if file != nil {
		pkg = file.Pkg
		for _, existing := range file.Rules {
			if existing.Name() != r.Name() {
				continue
			}
			for _, attr := range []string{"resources", "resource_strip_prefix"} {
				if explicitOverride && attr == "resource_strip_prefix" && hasInferredResourcePrefix(existing, cfg) {
					continue
				}
				if value := existing.Attr(attr); value != nil && r.Attr(attr) == nil {
					r.SetAttr(attr, value)
					*r.AttrComments(attr) = *existing.AttrComments(attr)
				}
			}
		}
	}
	if len(directRefs) > 0 && !explicitOverride {
		resourceLabels := make(map[label.Label]bool, len(directRefs))
		normalized := make([]string, 0, len(directRefs))
		for _, directRef := range directRefs {
			resourceLabel, err := label.Parse(directRef)
			if err != nil {
				panic(err)
			}
			resourceLabels[resourceLabel.Abs("", pkg)] = true
			normalized = append(normalized, resourceLabel.String())
		}
		sort.Strings(normalized)
		managed := r.Attr("resources") == nil
		if list, ok := r.Attr("resources").(*bzl.ListExpr); ok && len(list.List) > 0 {
			managed = true
			for _, entry := range list.List {
				value, ok := entry.(*bzl.StringExpr)
				if !ok {
					managed = false
					break
				}
				dependency, err := label.Parse(value.Value)
				if err != nil || !resourceLabels[dependency.Abs("", pkg)] {
					managed = false
					break
				}
			}
		}
		// Explicit resources own their expressions and path-stripping behaviour.
		if !managed {
			return
		}
		r.SetAttr("resources", normalized)
		if r.Attr("resource_strip_prefix") == nil && cfg.StripResourcesPrefix() != "" {
			r.SetAttr("resource_strip_prefix", cfg.StripResourcesPrefix())
		}
	}
	if file != nil {
		for _, existing := range file.Rules {
			if existing.Name() != r.Name() || existing.ShouldKeep() {
				continue
			}
			// Merge a scratch rule to preserve unrelated attributes and private metadata.
			attrs := map[string]bool{"resources": true, "resource_strip_prefix": true}
			merged := rule.NewRule(existing.Kind(), existing.Name())
			for attr := range attrs {
				if value := existing.Attr(attr); value != nil {
					merged.SetAttr(attr, value)
					*merged.AttrComments(attr) = *existing.AttrComments(attr)
				}
			}
			rule.MergeRules(r, merged, attrs, file.Path)
			for attr := range attrs {
				existing.DelAttr(attr)
				if value := merged.Attr(attr); value != nil {
					existing.SetAttr(attr, value)
					*existing.AttrComments(attr) = *merged.AttrComments(attr)
				}
			}
		}
	}
}

func hasInferredResourcePrefix(r *rule.Rule, cfg *javaconfig.Config) bool {
	prefix, ok := r.Attr("resource_strip_prefix").(*bzl.StringExpr)
	return ok && cfg.StripResourcesPrefix() != "" && prefix.Value == cfg.StripResourcesPrefix()
}

func hasUnmanagedResourceTarget(file *rule.File) bool {
	if file != nil {
		for _, r := range file.Rules {
			// Handwritten resources can remain valid without local files.
			if r.Name() == "resources" && r.Kind() != "pkg_files" {
				return true
			}
		}
	}
	return false
}

func isJvmSourceFile(name string) bool {
	ext := filepath.Ext(name)
	return ext == ".java" || ext == ".kt"
}

func labelsToStrings(labels []label.Label) []string {
	out := make([]string, len(labels))
	for idx, l := range labels {
		out[idx] = l.String()
	}
	return out
}

func testHelperLibname(targetName string) string {
	return targetName + "-test-lib"
}

const testHelperAliasDeprecation = "This test helper alias is deprecated; use %s instead."

// Only remove our compatibility alias: a suite may now emit the same label.
func removeTestHelperAliases(file *rule.File) {
	if file == nil {
		return
	}
	for _, existing := range file.Rules {
		if existing.Kind() == "alias" && strings.HasSuffix(existing.Name(), "-test-lib") && !existing.ShouldKeep() && ruleIsTestOnly(existing) &&
			existing.AttrString("deprecation") == fmt.Sprintf(testHelperAliasDeprecation, existing.AttrString("actual")) {
			existing.Delete()
		}
	}
	file.Sync()
}

func javaTestTargetName(f javaFile, includePackageInName bool) string {
	className := f.ClassName()
	if includePackageInName {
		return strings.ReplaceAll(className.FullyQualifiedClassName(), ".", "_")
	}
	return className.BareOuterClassName()
}

func testTargetNameFromSource(src string) string {
	extension := filepath.Ext(src)
	return strings.TrimSuffix(src, extension)
}

func collisionFreeTestSuiteName(cfg *javaconfig.Config, dirname string, aggregateAtRoot bool, concreteTestTargetNames map[string]struct{}) string {
	suiteName := cfg.MapTestSuiteName(dirname, aggregateAtRoot)
	if _, collides := concreteTestTargetNames[suiteName]; !collides {
		return suiteName
	}

	// Reuse module mode's default "{dirname}-tests" disambiguation. A custom
	// convention can still map both modes to the colliding name, so fall back to
	// that spelling explicitly and keep extending it only in the pathological
	// case where a test source already owns the fallback target too.
	suiteName = cfg.MapTestSuiteName(dirname, true)
	if suiteName == cfg.MapTestSuiteName(dirname, aggregateAtRoot) {
		suiteName = dirname + "-tests"
	}
	for {
		if _, collides := concreteTestTargetNames[suiteName]; !collides {
			return suiteName
		}
		suiteName += "-tests"
	}
}
