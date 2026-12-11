package gazelle

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/javaconfig"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/java"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/javaparser"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/maven"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/scc"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/sorted_set"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/bazelbuild/bazel-gazelle/label"
	"github.com/bazelbuild/bazel-gazelle/language"
	"github.com/bazelbuild/bazel-gazelle/language/proto"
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
	javaPkg *java.Package,
	annotationProcessorClasses *sorted_set.SortedSet[types.ClassName],
	productionJavaImports *sorted_set.SortedSet[types.PackageName],
	productionJavaImportedClasses *sorted_set.SortedSet[types.ClassName],
	testJavaImports *sorted_set.SortedSet[types.PackageName],
	testJavaImportedClasses *sorted_set.SortedSet[types.ClassName],
) {
	targetJavaImports := productionJavaImports
	targetJavaImportedClasses := productionJavaImportedClasses
	if javaPkg.TestPackage {
		targetJavaImports = testJavaImports
		targetJavaImportedClasses = testJavaImportedClasses
	}

	for _, annotationClass := range javaPkg.AllAnnotations().SortedSlice() {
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

type separateJavaTestReasons struct {
	attributes map[string]bzl.Expr
	wrapper    string
}

// GenerateRules extracts build metadata from source files in a directory.
//
// See language.GenerateRules for more information.
func (l javaLang) GenerateRules(args language.GenerateArgs) language.GenerateResult {
	log := l.logger.With().Str("step", "GenerateRules").Str("rel", args.Rel).Logger()

	cfgs := args.Config.Exts[languageName].(javaconfig.Configs)
	cfg := cfgs[args.Rel]

	var res language.GenerateResult
	if !cfg.ExtensionEnabled() {
		return res
	}

	if cfg.GenerateProto() {
		generateProtoLibraries(&l, args, log, &res, cfg)
	}

	var srcFilenamesRelativeToPackage []string
	hasKotlinFiles := false
	if cfg.KotlinEnabled() {
		srcFilenamesRelativeToPackage = filterStrSlice(args.RegularFiles, func(f string) bool {
			ext := filepath.Ext(f)
			if ext == ".kt" {
				hasKotlinFiles = true
				return true
			} else {
				return ext == ".java"
			}
		})
	} else {
		srcFilenamesRelativeToPackage = filterStrSlice(args.RegularFiles, func(f string) bool { return filepath.Ext(f) == ".java" })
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
			log.Fatal().Err(err).Str("package", args.Rel).Msg("Failed to parse package")
		}
	}

	// We exclude intra-package imports to avoid self-dependencies.
	// This isn't a great heuristic for a few reasons:
	//  1. We may want to split targets with more granularity than per-package.
	//  2. "What input files did you have" isn't a great heuristic for "What classes are generated"
	//     (e.g. inner classes, annotation processor generated classes, etc).
	// But it will do for now.
	likelyLocalClassNames := sorted_set.NewSortedSet([]string{})
	for _, filename := range srcFilenamesRelativeToPackage {
		if strings.HasSuffix(filename, ".kt") {
			fileWithoutExtension := strings.TrimSuffix(filename, ".kt")
			likelyLocalClassNames.Add(fileWithoutExtension)
			// Top level values and functions in Kotlin are accessible from Java under the <filename>Kt class.
			likelyLocalClassNames.Add(fileWithoutExtension + "Kt")
		} else {
			likelyLocalClassNames.Add(strings.TrimSuffix(filename, ".java"))
		}
	}

	if aggregateAtRoot {
		if len(srcFilenamesRelativeToPackage) > 0 {
			l.javaPackageCache[args.Rel] = javaPkg
		}

		// Resources roots keep their own BUILD file: the module library references
		// their pkg_files target rather than aggregating the files.
		if !cfg.IsModuleRoot() && !isResourcesRoot {
			log.Debug().Msg("module // sub directory, returning early")
			if args.File != nil {
				// In module mode, there should be no intermediate build files.
				if err := os.RemoveAll(args.File.Path); err != nil {
					log.Fatal().Err(err).Msg("could not delete build file")
				}
			}
			return res
		}
	}

	allMains := sorted_set.NewSortedSetFn[types.ClassName]([]types.ClassName{}, types.ClassNameLess)

	// Files and imports for code which isn't tests, and isn't used as helpers in tests.
	productionJavaFiles := sorted_set.NewSortedSet([]string{})
	productionJavaImports := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
	productionJavaImportedClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
	nonLocalJavaExports := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
	nonLocalJavaExportedClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
	// External classes (from other modules / Maven) named in this package's public
	// API (e.g. extension-function signatures). Kept separate from
	// nonLocalJavaExportedClasses (which holds the rule's OWN classes and seeds the
	// provider registry): these feed only ResolveInput.ExportedClassNames so the
	// exports attr can be disambiguated at class granularity for split Maven
	// packages, without making this rule falsely advertise it provides them.
	nonLocalJavaExternalExportedClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)

	// Files and imports for actual test classes.
	testJavaFiles := sorted_set.NewSortedSetFn([]javaFile{}, javaFileLess)
	testJavaImports := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
	testJavaImportedClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)

	// Java Test files which need to be generated separately from any others because they have explicit attribute overrides.
	separateTestJavaFiles := make(map[javaFile]separateJavaTestReasons)

	// Files which are used by non-test classes in test java packages.
	testHelperJavaFiles := sorted_set.NewSortedSetFn([]javaFile{}, javaFileLess)
	testHelperDeclaredClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
	testFileClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)

	// All java packages present in this bazel package.
	allPackageNames := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)

	annotationProcessorClasses := sorted_set.NewSortedSetFn(nil, types.ClassNameLess)

	if aggregateAtRoot {
		for mRel, mJavaPkg := range l.javaPackageCache {
			if !isUnderRel(mRel, args.Rel) {
				continue
			}
			allPackageNames.Add(mJavaPkg.Name)

			if !mJavaPkg.TestPackage {
				addNonLocalImportsAndExports(productionJavaImports, productionJavaImportedClasses, nonLocalJavaExports, nonLocalJavaExternalExportedClasses, mJavaPkg.ImportedClasses, mJavaPkg.ImportedPackagesWithoutSpecificClasses, mJavaPkg.ExportedClasses, mJavaPkg.Name, likelyLocalClassNames)
				nonLocalJavaExportedClasses.AddAll(mJavaPkg.DeclaredClasses)
				for _, f := range mJavaPkg.Files.SortedSlice() {
					productionJavaFiles.Add(filepath.Join(mRel, f))
					jf := javaFile{pathRelativeToBazelWorkspaceRoot: filepath.Join(mRel, f), pkg: mJavaPkg.Name}
					nonLocalJavaExportedClasses.Add(*jf.ClassName())
				}
				allMains.AddAll(mJavaPkg.Mains)
			} else {
				// Tests don't get to export things, as things shouldn't depend on them.
				addNonLocalImportsAndExports(testJavaImports, testJavaImportedClasses, nil, nil, mJavaPkg.ImportedClasses, mJavaPkg.ImportedPackagesWithoutSpecificClasses, mJavaPkg.ExportedClasses, mJavaPkg.Name, likelyLocalClassNames)
				for _, f := range mJavaPkg.Files.SortedSlice() {
					path := filepath.Join(mRel, f)
					file := javaFile{
						pathRelativeToBazelWorkspaceRoot: path,
						pkg:                              mJavaPkg.Name,
					}
					accumulateJavaFile(cfg, testJavaFiles, testHelperJavaFiles, separateTestJavaFiles, file, mJavaPkg.PerClassMetadata, log)
					if cfg.IsJavaTestFile(filepath.Base(path)) {
						testFileClasses.Add(*file.ClassName())
					}
				}
				testHelperDeclaredClasses.AddAll(mJavaPkg.DeclaredClasses)
			}
			addAnnotationProcessorClassesAndExtraImports(
				cfg,
				mJavaPkg,
				annotationProcessorClasses,
				productionJavaImports,
				productionJavaImportedClasses,
				testJavaImports,
				testJavaImportedClasses,
			)
		}
	} else {
		allPackageNames.Add(javaPkg.Name)
		if javaPkg.TestPackage {
			// Tests don't get to export things, as things shouldn't depend on them.
			addNonLocalImportsAndExports(testJavaImports, testJavaImportedClasses, nil, nil, javaPkg.ImportedClasses, javaPkg.ImportedPackagesWithoutSpecificClasses, javaPkg.ExportedClasses, javaPkg.Name, likelyLocalClassNames)
		} else {
			addNonLocalImportsAndExports(productionJavaImports, productionJavaImportedClasses, nonLocalJavaExports, nonLocalJavaExternalExportedClasses, javaPkg.ImportedClasses, javaPkg.ImportedPackagesWithoutSpecificClasses, javaPkg.ExportedClasses, javaPkg.Name, likelyLocalClassNames)
			nonLocalJavaExportedClasses.AddAll(javaPkg.DeclaredClasses)
		}
		allMains.AddAll(javaPkg.Mains)
		for _, f := range srcFilenamesRelativeToPackage {
			path := filepath.Join(args.Rel, f)
			if javaPkg.TestPackage {
				file := javaFile{
					pathRelativeToBazelWorkspaceRoot: path,
					pkg:                              javaPkg.Name,
				}
				accumulateJavaFile(cfg, testJavaFiles, testHelperJavaFiles, separateTestJavaFiles, file, javaPkg.PerClassMetadata, log)
				if cfg.IsJavaTestFile(filepath.Base(path)) {
					testFileClasses.Add(*file.ClassName())
				}
			} else {
				productionJavaFiles.Add(path)
				jf := javaFile{pathRelativeToBazelWorkspaceRoot: path, pkg: javaPkg.Name}
				nonLocalJavaExportedClasses.Add(*jf.ClassName())
			}
		}
		if javaPkg.TestPackage {
			testHelperDeclaredClasses.AddAll(javaPkg.DeclaredClasses)
		}
		addAnnotationProcessorClassesAndExtraImports(
			cfg,
			javaPkg,
			annotationProcessorClasses,
			productionJavaImports,
			productionJavaImportedClasses,
			testJavaImports,
			testJavaImportedClasses,
		)
	}

	nonLocalProductionJavaImports := productionJavaImports.Filter(func(p types.PackageName) bool {
		return !allPackageNames.Contains(p)
	})
	nonLocalProductionJavaImportedClasses := productionJavaImportedClasses.Filter(func(c types.ClassName) bool {
		return !allPackageNames.Contains(c.PackageName())
	})
	nonLocalJavaExports = nonLocalJavaExports.Filter(func(p types.PackageName) bool {
		return !allPackageNames.Contains(p)
	})
	nonLocalJavaExternalExportedClasses = nonLocalJavaExternalExportedClasses.Filter(func(c types.ClassName) bool {
		return !allPackageNames.Contains(c.PackageName())
	})

	javaLibraryKind := "java_library"
	if hasKotlinFiles {
		javaLibraryKind = "kt_jvm_library"
	}

	// Production code and tests each get their own sourceset's resources.
	resourcesDirectRefs, resourcesRuntimeDep := l.sourcesetResources(args, cfgs, cfg, aggregateAtRoot, false)
	testResourcesDirectRefs, testResourcesRuntimeDep := l.sourcesetResources(args, cfgs, cfg, aggregateAtRoot, true)

	// Check if this is a resources root directory and generate a pkg_files target
	if isResourcesRoot && len(srcFilenamesRelativeToPackage) == 0 {
		// Collect resource files recursively from this directory and all subdirectories
		allResourceFiles := collectResourceFiles(args.Rel, "")

		if len(allResourceFiles) > 0 {
			// Sort the files for deterministic output
			sort.Strings(allResourceFiles)

			// Always generate a pkg_files target for resources
			r := rule.NewRule("pkg_files", "resources")
			r.SetAttr("srcs", allResourceFiles)

			// Use empty strip_prefix to preserve directory structure.
			// The default strip_prefix="." flattens all files, which breaks
			// resources in subdirectories like META-INF/services/.
			// Since the BUILD file is in the resources directory, the srcs are
			// already relative to that directory, so no stripping is needed.
			r.SetAttr("strip_prefix", "")

			// In module mode, the module library in another package references this directly.
			if aggregateAtRoot {
				r.SetAttr("visibility", []string{"//:__subpackages__"})
			}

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
	} else if productionJavaFiles.Len() > 0 {
		if granularity == "scc" {
			// SCC mode: the subtree is one Kotlin compilation unit, but `internal` is
			// module-scoped and Bazel forbids target cycles, so we can't always emit one
			// library per package. Collapse only the packages that must share a module
			// (import cycles + internal coupling) into the minimal set of targets;
			// everything else stays its own per-package library.
			markExistingSCCLibrariesForDeletion(args.File, &res)
			l.emitModuleProductionLibraries(args, cfg, likelyLocalClassNames, resourcesDirectRefs, resourcesRuntimeDep, &res, log)
		} else {
			// "module" (one coarse library for the whole subtree) and "package" (this
			// single package) both emit exactly one library here.
			l.generateJavaLibrary(generateJavaLibraryArgs{
				File:                    args.File,
				Rel:                     args.Rel,
				LibraryKind:             javaLibraryKind,
				Result:                  &res,
				Config:                  cfg,
				Name:                    cfg.MapLibraryName(filepath.Base(args.Rel)),
				Srcs:                    productionJavaFiles.SortedSlice(),
				ResourcesDirectRefs:     resourcesDirectRefs,
				ResourcesRuntimeDep:     resourcesRuntimeDep,
				Packages:                allPackageNames,
				Imports:                 nonLocalProductionJavaImports,
				ImportedClasses:         nonLocalProductionJavaImportedClasses,
				Exports:                 nonLocalJavaExports,
				ExportedClasses:         nonLocalJavaExportedClasses,
				ExternalExportedClasses: nonLocalJavaExternalExportedClasses,
				AnnotationProcessors:    annotationProcessorClasses,
				TestOnly:                cfg.TestOnly(),
			})
		}
	}

	// A suite-mode directory with helper sources but no tests would get a java_test_suite whose
	// only content is its "<suite>-test-lib" helper library. Emit a plain testonly java_library
	// instead, as file mode does. Skipped when production sources share the directory, since the
	// library name would collide.
	helperOnly := cfg.TestMode() == "suite" && testJavaFiles.Len() == 0 && testHelperJavaFiles.Len() > 0 && productionJavaFiles.Len() == 0 && allJavaSources(testHelperJavaFiles)

	if cfg.GenerateBinary() {
		l.processJavaBinary(args.File, args.Rel, allMains, testHelperJavaFiles, helperOnly, &res, cfg)
	}

	// We add special packages to point to testonly libraries which - this accumulates them,
	// as well as the existing java imports of tests.
	testJavaImportsWithHelpers := testJavaImports.Clone()
	testJavaImportedClassesWithHelpers := testJavaImportedClasses.Clone()
	testHelperDeclaredClasses = testHelperDeclaredClasses.Filter(func(c types.ClassName) bool {
		return !testFileClasses.Contains(c)
	})

	if testHelperJavaFiles.Len() > 0 {
		// Suites generate their own helper library, unless there are no tests.
		if cfg.TestMode() == "file" || helperOnly {
			srcs := make([]string, 0, testHelperJavaFiles.Len())
			packages := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)

			for _, tf := range testHelperJavaFiles.SortedSlice() {
				packages.Add(tf.pkg)
				testJavaImportsWithHelpers.Add(tf.pkg)
				testJavaImportedClassesWithHelpers.Add(*tf.ClassName())
				srcs = append(srcs, tf.pathRelativeToBazelWorkspaceRoot)
			}
			// Test helper libraries typically don't have resources
			l.generateJavaLibrary(generateJavaLibraryArgs{
				File:                 args.File,
				Rel:                  args.Rel,
				LibraryKind:          javaLibraryKind,
				Result:               &res,
				Config:               cfg,
				Name:                 cfg.MapLibraryName(filepath.Base(args.Rel)),
				Srcs:                 srcs,
				Packages:             packages,
				Imports:              testJavaImports,
				ImportedClasses:      testJavaImportedClasses,
				Exports:              nonLocalJavaExports,
				ExportedClasses:      testHelperDeclaredClasses,
				AnnotationProcessors: annotationProcessorClasses,
				TestOnly:             true,
			})
		}
	}

	allTestRelatedSrcs := testJavaFiles.Clone()
	allTestRelatedSrcs.AddAll(testHelperJavaFiles)

	if allTestRelatedSrcs.Len() > 0 && !helperOnly {
		switch cfg.TestMode() {
		case "file":
			for _, tf := range testJavaFiles.SortedSlice() {
				separateJavaTestReasons := separateTestJavaFiles[tf]
				l.generateJavaTest(args.File, args.Rel, cfg.MavenRepositoryName(), tf, aggregateAtRoot, testJavaImportsWithHelpers, testJavaImportedClassesWithHelpers, annotationProcessorClasses, nil, testResourcesDirectRefs, testResourcesRuntimeDep, separateJavaTestReasons.wrapper, separateJavaTestReasons.attributes, &res)
			}

		case "suite":
			packageNames := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
			for _, tf := range allTestRelatedSrcs.SortedSlice() {
				packageNames.Add(tf.pkg)
			}

			suiteName := cfg.MapTestSuiteName(filepath.Base(args.Rel), aggregateAtRoot)

			srcs := make([]string, 0, allTestRelatedSrcs.Len())
			for _, src := range allTestRelatedSrcs.SortedSlice() {
				if _, ok := separateTestJavaFiles[src]; !ok {
					srcs = append(srcs, strings.TrimPrefix(filepath.ToSlash(src.pathRelativeToBazelWorkspaceRoot), args.Rel+"/"))
				}
			}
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
					testResourcesDirectRefs,
					testResourcesRuntimeDep,
					&res,
				)
				// Cache the helper classes under the suite's "<suite>-test-lib" label (the helper
				// library the macro emits). The resolver consults this so it only depends on the
				// helper lib for classes it actually declares -- a class the production provider
				// doesn't declare may be a main top-level function, not a test helper.
				if testHelperJavaFiles.Len() > 0 {
					helperClassSet := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
					for _, tf := range testHelperJavaFiles.SortedSlice() {
						helperClassSet.Add(*tf.ClassName())
					}
					helperClassSet.AddAll(testHelperDeclaredClasses)
					helperLabel := label.New("", args.Rel, testHelperLibname(suiteName))
					l.classExportCache[helperLabel.String()] = classExportInfo{
						classes:  helperClassSet.SortedSlice(),
						testonly: true,
					}
				}
			}

			sortedSeparateTestJavaFiles := sorted_set.NewSortedSetFn([]javaFile{}, javaFileLess)
			for src := range separateTestJavaFiles {
				sortedSeparateTestJavaFiles.Add(src)
			}
			for _, src := range sortedSeparateTestJavaFiles.SortedSlice() {
				var testHelperDep *string
				if testHelperJavaFiles.Len() > 0 {
					testHelperDep = ptr(testHelperLibname(suiteName))
				}
				separateJavaTestReasons := separateTestJavaFiles[src]
				l.generateJavaTest(args.File, args.Rel, cfg.MavenRepositoryName(), src, aggregateAtRoot, testJavaImportsWithHelpers, testJavaImportedClassesWithHelpers, annotationProcessorClasses, testHelperDep, testResourcesDirectRefs, testResourcesRuntimeDep, separateJavaTestReasons.wrapper, separateJavaTestReasons.attributes, &res)
			}
		}
	}

	for i := 0; i < len(res.Gen); i++ {
		log.Debug().Fields(map[string]interface{}{
			"idx":     i,
			"rule":    fmt.Sprintf("%#v", res.Gen[i]),
			"imports": fmt.Sprintf("%#v", res.Imports[i]),
		}).Msg("generate return")
	}

	return res
}

func markExistingSCCLibrariesForDeletion(file *rule.File, res *language.GenerateResult) {
	if file == nil {
		return
	}

	for _, existing := range file.Rules {
		if existing.Kind() != "java_library" && existing.Kind() != "kt_jvm_library" {
			continue
		}
		if len(existing.AttrStrings("srcs")) == 0 {
			continue
		}
		res.Empty = append(res.Empty, rule.NewRule(existing.Kind(), existing.Name()))
	}
}

// emitModuleProductionLibraries emits one production library per SCC group of the
// module's production packages. Each group is the minimal set of source directories
// that must compile as a single target (import cycles for any JVM language, plus Kotlin
// internal coupling -- see the scc package); every other package is its own singleton
// group. Imports
// satisfied by another group are left in place for the resolver to turn into `deps`
// pointing at that group's label, which works because each group registers the packages
// it owns.
func (l javaLang) emitModuleProductionLibraries(args language.GenerateArgs, cfg *javaconfig.Config, likelyLocalClassNames *sorted_set.SortedSet[string], resourcesDirectRefs []string, resourcesRuntimeDep string, res *language.GenerateResult, log zerolog.Logger) {
	productionPackagesByDir := make(map[string]*java.Package)
	for mRel, mJavaPkg := range l.javaPackageCache {
		if !isUnderRel(mRel, args.Rel) || mJavaPkg.TestPackage {
			continue
		}
		if mJavaPkg.Files == nil || mJavaPkg.Files.Len() == 0 {
			continue
		}
		productionPackagesByDir[mRel] = mJavaPkg
	}

	graph, err := scc.New(productionPackagesByDir)
	if err != nil {
		log.Fatal().Err(err).Msg("could not compute module collapse")
	}

	for _, group := range graph.Groups() {
		groupFiles := sorted_set.NewSortedSet([]string{})
		imports := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
		importedClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
		exports := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
		externalExportedClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
		// Own classes seed the provider registry (classExportCache/classesKey), so they
		// are partitioned per group: each group advertises only the classes it defines,
		// which keeps the associate lookup's single-provider invariant intact.
		ownClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
		annotationProcessorClasses := sorted_set.NewSortedSetFn(nil, types.ClassNameLess)

		// The module root has no sources of its own, so the rule kind is determined by
		// the group's files rather than args.RegularFiles.
		groupLibraryKind := "java_library"
		for _, dir := range group.Dirs {
			pkg := productionPackagesByDir[dir]
			addNonLocalImportsAndExports(imports, importedClasses, exports, externalExportedClasses, pkg.ImportedClasses, pkg.ImportedPackagesWithoutSpecificClasses, pkg.ExportedClasses, pkg.Name, likelyLocalClassNames)
			for _, f := range pkg.Files.SortedSlice() {
				if strings.HasSuffix(f, ".kt") {
					groupLibraryKind = "kt_jvm_library"
				}
				path := filepath.Join(dir, f)
				groupFiles.Add(path)
				jf := javaFile{pathRelativeToBazelWorkspaceRoot: path, pkg: pkg.Name}
				ownClasses.Add(*jf.ClassName())
			}
			for _, annotationClass := range pkg.AllAnnotations().SortedSlice() {
				annotationProcessorClasses.AddAll(cfg.GetAnnotationProcessorPluginClasses(annotationClass))
			}
		}

		// Drop imports satisfied within this group; keep imports to other groups (the
		// resolver maps them to that group's label) and to external/Maven packages.
		nonLocalImports := imports.Filter(func(i types.PackageName) bool {
			return !group.Packages.Contains(i)
		})
		nonLocalImportedClasses := importedClasses.Filter(func(c types.ClassName) bool {
			// Keep a class for resolution if it belongs to another group/package, OR if this
			// group owns the package but does not itself declare the class -- a split package
			// (e.g. notification-builder's generated Campaigns living in a hand-written
			// package of the same name). Such a class must cross-resolve to its real
			// provider rather than be assumed local to this group.
			return !group.Packages.Contains(c.PackageName()) || !ownClasses.Contains(c)
		})

		// NOTE: module resources are attached to every group, bundling them into each
		// group's jar. Revisit (e.g. a shared resources target) if duplicate resources
		// cause runtime problems.
		l.generateJavaLibrary(generateJavaLibraryArgs{
			File:                    args.File,
			Rel:                     args.Rel,
			LibraryKind:             groupLibraryKind,
			Result:                  res,
			Config:                  cfg,
			Name:                    group.Name,
			Srcs:                    groupFiles.SortedSlice(),
			ResourcesDirectRefs:     resourcesDirectRefs,
			ResourcesRuntimeDep:     resourcesRuntimeDep,
			Packages:                group.Packages,
			Imports:                 nonLocalImports,
			ImportedClasses:         nonLocalImportedClasses,
			Exports:                 exports,
			ExportedClasses:         ownClasses,
			ExternalExportedClasses: externalExportedClasses,
			AnnotationProcessors:    annotationProcessorClasses,
			TestOnly:                cfg.TestOnly(),
		})
	}
}

func (l javaLang) collectRuntimeDeps(kind, name string, file *rule.File) *sorted_set.SortedSet[label.Label] {
	return l.collectExistingLabelAttr(name, "runtime_deps", file)
}

func (l javaLang) collectExistingLabelAttr(name, attrName string, file *rule.File) *sorted_set.SortedSet[label.Label] {
	labels := sorted_set.NewSortedSetFn([]label.Label{}, labelLess)
	if file == nil {
		return labels
	}

	for _, r := range file.Rules {
		if r.Name() != name {
			continue
		}

		// This does not support non string list values.
		// Currently, that means if a target has a runtime_deps of a different
		// kind (e.g. a select), we will remove it. Hopefully in the future we
		// can be less destructive.
		for _, value := range r.AttrStrings(attrName) {
			parsedLabel, err := label.Parse(value)
			if err != nil {
				evt := l.logger.Fatal().
					Str("file.Pkg", file.Pkg).
					Str("name", name)
				if attrName == "runtime_deps" {
					evt = evt.Str("dep", value)
				} else {
					evt = evt.Str("attr", attrName).Str("value", value)
				}
				evt.Err(err).Msg("label parse error")
			}
			if attrName == "runtime_deps" && isDeletedResourcesTarget(parsedLabel.Abs("", file.Pkg)) {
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

	// When the proto language deletes a proto_library (because its .proto
	// sources were removed), it reports the now-empty rule in args.OtherEmpty.
	// We must emit matching empty java rules so that the java_proto_library,
	// java_grpc_library, and java_library targets we previously generated for
	// it are deleted as well, rather than being left dangling.
	for _, r := range args.OtherEmpty {
		if r.Kind() != "proto_library" {
			continue
		}
		jplName, jglName, jlName := protoJavaRuleNames(r.Name())
		res.Empty = append(res.Empty,
			rule.NewRule("java_proto_library", jplName),
			rule.NewRule("java_grpc_library", jglName),
			rule.NewRule("java_library", jlName),
		)
	}

	for _, protoRuleName := range protoRuleNames {
		protoPackage := protoPackages[protoRuleName]

		jplName, jglName, jlName := protoJavaRuleNames(protoRuleName)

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
		// Proto compilation generates Java classes for each message, enum, service,
		// and an outer class (named after the proto file or via java_outer_classname option).
		var protoClasses []types.ClassName
		for _, fileInfo := range protoPackage.Files {
			// Add the outer class name (container for all types in the proto file)
			outerClassName := protoOuterClassName(fileInfo)
			if outerClassName != "" {
				protoClasses = append(protoClasses, types.NewClassName(packageName, outerClassName))
			}
			for _, msg := range fileInfo.Messages {
				protoClasses = append(protoClasses, types.NewClassName(packageName, msg))
			}
			for _, enum := range fileInfo.Enums {
				protoClasses = append(protoClasses, types.NewClassName(packageName, enum))
			}
			for _, svc := range fileInfo.Services {
				protoClasses = append(protoClasses, types.NewClassName(packageName, svc))
			}
		}
		if len(protoClasses) > 0 {
			rjl.SetPrivateAttr(classesKey, protoClasses)
			ruleLabel := label.New("", args.Rel, jlName)
			l.classExportCache[ruleLabel.String()] = classExportInfo{
				classes:  protoClasses,
				testonly: false,
			}
			classNames := make([]string, 0, len(protoClasses))
			for _, c := range protoClasses {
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

// protoJavaRuleNames returns the names of the java_proto_library,
// java_grpc_library, and java_library rules that this extension generates for a
// given proto_library rule name.
func protoJavaRuleNames(protoRuleName string) (jplName, jglName, jlName string) {
	base := strings.TrimSuffix(protoRuleName, "_proto")
	return base + "_java_proto", base + "_java_grpc", base + "_java_library"
}

// protoOuterClassName returns the outer class name for a proto file.
// This is either explicitly set via java_outer_classname option, or derived from the file name.
func protoOuterClassName(fileInfo proto.FileInfo) string {
	// Check for explicit java_outer_classname option
	for _, opt := range fileInfo.Options {
		if opt.Key == "java_outer_classname" {
			return opt.Value
		}
	}
	// Default: derive from file name (e.g., "http.proto" -> "Http")
	name := fileInfo.Name
	if idx := strings.LastIndex(name, "/"); idx >= 0 {
		name = name[idx+1:]
	}
	name = strings.TrimSuffix(name, ".proto")
	if name == "" {
		return ""
	}
	// Convert to PascalCase (capitalize first letter, handle underscores)
	return snakeToPascalCase(name)
}

// snakeToPascalCase converts a snake_case string to PascalCase.
func snakeToPascalCase(s string) string {
	parts := strings.Split(s, "_")
	for i, part := range parts {
		if len(part) > 0 {
			parts[i] = strings.ToUpper(part[:1]) + part[1:]
		}
	}
	return strings.Join(parts, "")
}

// We exclude intra-target imports because otherwise we'd get self-dependencies come resolve time.
// toExports is optional and may be nil. All other parameters are required and must be non-nil.
func addNonLocalImportsAndExports(toImports *sorted_set.SortedSet[types.PackageName], toImportedClasses *sorted_set.SortedSet[types.ClassName], toExports *sorted_set.SortedSet[types.PackageName], toExportedClasses *sorted_set.SortedSet[types.ClassName], fromImportedClasses *sorted_set.SortedSet[types.ClassName], fromPackages *sorted_set.SortedSet[types.PackageName], fromExportedClasses *sorted_set.SortedSet[types.ClassName], pkg types.PackageName, localClasses *sorted_set.SortedSet[string]) {
	toImports.AddAll(fromPackages)
	addFilteringOutOwnPackage(toImports, toImportedClasses, fromImportedClasses, pkg, localClasses)
	if toExports != nil {
		addFilteringOutOwnPackage(toExports, toExportedClasses, fromExportedClasses, pkg, localClasses)
	}
}

func addFilteringOutOwnPackage(to *sorted_set.SortedSet[types.PackageName], toClasses *sorted_set.SortedSet[types.ClassName], from *sorted_set.SortedSet[types.ClassName], ownPackage types.PackageName, localOuterClassNames *sorted_set.SortedSet[string]) {
	for _, fromPackage := range from.SortedSlice() {
		if ownPackage == fromPackage.PackageName() {
			if localOuterClassNames.Contains(fromPackage.BareOuterClassName()) {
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

func accumulateJavaFile(cfg *javaconfig.Config, testJavaFiles, testHelperJavaFiles *sorted_set.SortedSet[javaFile], separateTestJavaFiles map[javaFile]separateJavaTestReasons, file javaFile, perClassMetadata map[string]java.PerClassMetadata, log zerolog.Logger) {
	if cfg.IsJavaTestFile(filepath.Base(file.pathRelativeToBazelWorkspaceRoot)) {
		annotationClassNames := sorted_set.NewSortedSetFn[types.ClassName](nil, types.ClassNameLess)
		// We attribute annotations on inner classes as if they apply to the outer class, so we need to strip inner class names when comparing.
		for class, metadataForClass := range perClassMetadata {
			className, err := types.ParseClassName(class)
			if err != nil {
				log.Warn().Err(err).Str("class-name", class).Msg("Failed to parse class name which was seen to have an annotation")
				continue
			}
			if className.FullyQualifiedOuterClassName() == file.ClassName().FullyQualifiedOuterClassName() {
				annotationClassNames.AddAll(metadataForClass.AnnotationClassNames)
				for _, key := range metadataForClass.MethodAnnotationClassNames.Keys() {
					annotationClassNames.AddAll(metadataForClass.MethodAnnotationClassNames.Values(key))
				}
			}
		}

		perFileAttrs := make(map[string]bzl.Expr)
		wrapper := ""
		for _, annotationClassName := range annotationClassNames.SortedSlice() {
			if attrs, ok := cfg.AttributesForAnnotation(annotationClassName.FullyQualifiedClassName()); ok {
				for k, v := range attrs {
					if old, ok := perFileAttrs[k]; ok {
						log.Error().Str("file", file.pathRelativeToBazelWorkspaceRoot).Msgf("Saw conflicting attr overrides from annotations for attribute %v: %v and %v. Picking one at random.", k, old, v)
					}
					perFileAttrs[k] = v
				}
			}
			newWrapper, ok := cfg.WrapperForAnnotation(annotationClassName.FullyQualifiedClassName())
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

// generateJavaLibraryArgs describes a single java_library target to generate. It groups
// the many per-library attributes that would otherwise be positional arguments,
// several of which share a type and so are easy to transpose by mistake.
type generateJavaLibraryArgs struct {
	File        *rule.File
	Rel         string
	LibraryKind string
	Result      *language.GenerateResult
	Config      *javaconfig.Config
	Name        string
	// Srcs are paths relative to the Bazel workspace root; they are trimmed to be
	// package-relative during generation.
	Srcs []string
	// ResourcesDirectRefs reference pkg_files targets as the resources attr (module mode).
	ResourcesDirectRefs []string
	// ResourcesRuntimeDep references a resources_lib target added to runtime_deps (package mode).
	ResourcesRuntimeDep string
	Packages            *sorted_set.SortedSet[types.PackageName]
	Imports             *sorted_set.SortedSet[types.PackageName]
	ImportedClasses     *sorted_set.SortedSet[types.ClassName]
	Exports             *sorted_set.SortedSet[types.PackageName]
	ExportedClasses     *sorted_set.SortedSet[types.ClassName]
	// ExternalExportedClasses are classes from outside this rule named in its public
	// API. They are advertised in the exports attr but deliberately not cached as
	// classes this rule provides.
	ExternalExportedClasses *sorted_set.SortedSet[types.ClassName]
	AnnotationProcessors    *sorted_set.SortedSet[types.ClassName]
	TestOnly                bool
}

// sourcesetResources finds the resources of the sourceset(s) holding this package's
// production code, or its tests when tests is true: pkg_files labels for the resources
// attr in module mode, or a resources_lib label for runtime_deps in package mode.
func (l javaLang) sourcesetResources(args language.GenerateArgs, cfgs javaconfig.Configs, cfg *javaconfig.Config, aggregateAtRoot, tests bool) (directRefs []string, runtimeDep string) {
	if !cfg.GenerateResources() {
		return nil, ""
	}

	// The sourceset root is the parent of both java and resources directories
	// For example, if sourceset root is "src/sample", then:
	// - Java files are in "src/sample/java/..."
	// - Resources are in "src/sample/resources"
	sourcesetRoots := sorted_set.NewSortedSet([]string{})
	if !aggregateAtRoot {
		if cfg.SourcesetRoot() != "" {
			sourcesetRoots.Add(cfg.SourcesetRoot())
		}
	} else {
		// A module root usually sits above its sourcesets (e.g. module/src/main),
		// so collect the sourceset of every package aggregated into it.
		for mRel, mJavaPkg := range l.javaPackageCache {
			if mJavaPkg.TestPackage != tests || !isUnderRel(mRel, args.Rel) {
				continue
			}
			if mCfg, ok := cfgs[mRel]; ok && mCfg.SourcesetRoot() != "" {
				sourcesetRoots.Add(mCfg.SourcesetRoot())
			}
		}
	}

	for _, sourcesetRoot := range sourcesetRoots.SortedSlice() {
		resourcesPath := path.Join(sourcesetRoot, "resources")

		// Only resources directories with files get a pkg_files target to reference.
		if len(collectResourceFiles(resourcesPath, "")) == 0 {
			continue
		}
		if aggregateAtRoot {
			// Module mode: reference pkg_files directly as resources
			directRefs = append(directRefs, "//"+resourcesPath+":resources")
		} else {
			// Package mode: reference resources_lib as runtime_deps
			runtimeDep = "//" + resourcesPath + ":resources_lib"
		}
	}
	return directRefs, runtimeDep
}

// addResources attaches a sourceset's resources to r: directly as the resources attr
// (module mode), or as a runtime_dep on the resources_lib wrapper (package mode).
// Existing resources entries are kept, like runtime_deps, except references to resources
// targets that Gazelle deletes.
func (l javaLang) addResources(r *rule.Rule, file *rule.File, runtimeDeps *sorted_set.SortedSet[label.Label], directRefs []string, runtimeDep string) {
	resources := sorted_set.NewSortedSet(directRefs)
	if file != nil {
		for _, existing := range file.Rules {
			if existing.Name() != r.Name() {
				continue
			}
			for _, ref := range existing.AttrStrings("resources") {
				if parsedLabel, err := label.Parse(ref); err == nil && isDeletedResourcesTarget(parsedLabel.Abs("", file.Pkg)) {
					continue
				}
				resources.Add(ref)
			}
			break
		}
	}
	if resources.Len() > 0 {
		r.SetAttr("resources", resources.SortedSlice())
	}
	if runtimeDep != "" {
		parsedLabel, err := label.Parse(runtimeDep)
		if err != nil {
			l.logger.Error().Err(err).Str("label", runtimeDep).Msg("Failed to parse resources runtime dep label")
		} else {
			runtimeDeps.Add(parsedLabel)
		}
	}
}

func (l javaLang) generateJavaLibrary(args generateJavaLibraryArgs) {
	r := rule.NewRule(args.LibraryKind, args.Name)

	if plugins := l.collectExistingLabelAttr(args.Name, "plugins", args.File); plugins.Len() > 0 {
		r.SetAttr("plugins", labelsToStrings(plugins.SortedSlice()))
	}

	if args.LibraryKind == "kt_jvm_library" {
		// Record this Kotlin library so the resolver can turn a depender's same-module dep
		// on it into an `associates` (friend) edge, preserving module-wide `internal`.
		l.kotlinLibraries[label.New("", args.Rel, args.Name).String()] = true
	}

	srcs := make([]string, 0, len(args.Srcs))
	for _, src := range args.Srcs {
		srcs = append(srcs, strings.TrimPrefix(filepath.ToSlash(src), filepath.ToSlash(args.Rel+"/")))
	}
	sort.Strings(srcs)

	// This is so we would default ALL runtime_deps to "keep" mode
	runtimeDeps := l.collectRuntimeDeps(args.LibraryKind, args.Name, args.File)
	l.addResources(r, args.File, runtimeDeps, args.ResourcesDirectRefs, args.ResourcesRuntimeDep)

	if runtimeDeps.Len() > 0 {
		r.SetAttr("runtime_deps", labelsToStrings(runtimeDeps.SortedSlice()))
	}

	r.SetAttr("srcs", srcs)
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
		// Cache the classes for class-level resolution during the resolve phase
		ruleLabel := label.New("", args.Rel, args.Name)
		l.classExportCache[ruleLabel.String()] = classExportInfo{
			classes:  classes,
			testonly: args.TestOnly,
		}
	}
	args.Result.Gen = append(args.Result.Gen, r)

	// ExportedClassNames additionally carries external classes named in this rule's
	// public API (e.g. extension-function signatures) so the exports attr can be
	// resolved at class granularity for split Maven packages. These are deliberately
	// NOT in classExportCache/classesKey above: this rule does not define them, so it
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
		PackageNames:         args.Packages,
		ImportedPackageNames: args.Imports,
		ImportedClasses:      args.ImportedClasses,
		ExportedPackageNames: args.Exports,
		ExportedClassNames:   exportedClassNames,
		AnnotationProcessors: args.AnnotationProcessors,
	}
	args.Result.Imports = append(args.Result.Imports, resolveInput)

	if args.Config.ResolveToJavaExports() {
		l.javaExportIndex.RecordRuleWithResolveInput(args.File, r, resolveInput)
	}
}

func (l javaLang) processJavaBinary(file *rule.File, rel string, allMains *sorted_set.SortedSet[types.ClassName], testHelperJavaFiles *sorted_set.SortedSet[javaFile], helperOnly bool, res *language.GenerateResult, cfg *javaconfig.Config) {
	var testHelperJavaClasses *sorted_set.SortedSet[types.ClassName]
	for _, m := range allMains.SortedSlice() {
		// Lazily populate because java_binaries are pretty rare
		if testHelperJavaClasses == nil {
			testHelperJavaClasses = sorted_set.NewSortedSetFn[types.ClassName]([]types.ClassName{}, types.ClassNameLess)
			for _, testHelperJavaFile := range testHelperJavaFiles.SortedSlice() {
				testHelperJavaClasses.Add(*testHelperJavaFile.ClassName())
			}
		}
		isTestOnly := false
		libName := cfg.MapLibraryName(filepath.Base(rel))
		if testHelperJavaClasses.Contains(m) {
			isTestOnly = true
			if !helperOnly {
				libName = testHelperLibname(libName)
			}
		}
		l.generateJavaBinary(file, m, libName, isTestOnly, res)
	}
}

func (l javaLang) generateJavaBinary(file *rule.File, m types.ClassName, libName string, testonly bool, res *language.GenerateResult) {
	const ruleKind = "java_binary"
	name := m.BareOuterClassName()
	r := rule.NewRule("java_binary", name) // FIXME check collision on name
	r.SetAttr("main_class", m.FullyQualifiedClassName())

	if testonly {
		r.SetAttr("testonly", true)
	}

	runtimeDeps := l.collectRuntimeDeps(ruleKind, name, file)
	runtimeDeps.Add(label.Label{Name: libName, Relative: true})
	r.SetAttr("runtime_deps", labelsToStrings(runtimeDeps.SortedSlice()))
	r.SetAttr("visibility", []string{"//visibility:public"})
	res.Gen = append(res.Gen, r)
	res.Imports = append(res.Imports, types.ResolveInput{
		PackageNames: sorted_set.NewSortedSetFn([]types.PackageName{m.PackageName()}, types.PackageNameLess),
	})
}

func (l javaLang) generateJavaTest(file *rule.File, pathToPackageRelativeToBazelWorkspace string, mavenRepositoryName string, f javaFile, includePackageInName bool, imports *sorted_set.SortedSet[types.PackageName], importedClasses *sorted_set.SortedSet[types.ClassName], annotationProcessorClasses *sorted_set.SortedSet[types.ClassName], depOnTestHelpers *string, resourcesDirectRefs []string, resourcesRuntimeDep string, wrapper string, extraAttributes map[string]bzl.Expr, res *language.GenerateResult) {
	className := f.ClassName()
	fullyQualifiedTestClass := className.FullyQualifiedClassName()
	var testName string
	if includePackageInName {
		testName = strings.ReplaceAll(fullyQualifiedTestClass, ".", "_")
	} else {
		testName = className.BareOuterClassName()
	}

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

	l.addResources(r, file, runtimeDeps, resourcesDirectRefs, resourcesRuntimeDep)
	if runtimeDeps.Len() != 0 {
		r.SetAttr("runtime_deps", labelsToStrings(runtimeDeps.SortedSlice()))
	}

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

func (l javaLang) generateJavaTestSuite(file *rule.File, name string, srcs []string, packageNames *sorted_set.SortedSet[types.PackageName], mavenRepositoryName string, imports *sorted_set.SortedSet[types.PackageName], importedClasses *sorted_set.SortedSet[types.ClassName], annotationProcessorClasses *sorted_set.SortedSet[types.ClassName], customTestSuffixes []string, hasHelpers bool, resourcesDirectRefs []string, resourcesRuntimeDep string, res *language.GenerateResult) {
	const ruleKind = "java_test_suite"
	r := rule.NewRule(ruleKind, name)
	if plugins := l.collectExistingLabelAttr(name, "plugins", file); plugins.Len() > 0 {
		r.SetAttr("plugins", labelsToStrings(plugins.SortedSlice()))
	}
	r.SetAttr("srcs", srcs)
	resolvablePackages := make([]types.ResolvableJavaPackage, 0, packageNames.Len())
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
	l.addResources(r, file, runtimeDeps, resourcesDirectRefs, resourcesRuntimeDep)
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

// collectResourceFiles returns the resource files beneath the resources directory root,
// relative to it, as listed by the walk: files hidden by `# gazelle:exclude` or
// .bazelignore are left out. sub is the subdirectory of root being collected.
func collectResourceFiles(root, sub string) []string {
	info, err := walk.GetDirInfo(path.Join(root, sub))
	if err != nil {
		return nil
	}
	var files []string
	for _, f := range info.RegularFiles {
		if f != "BUILD" && f != "BUILD.bazel" && filepath.Ext(f) != ".java" {
			files = append(files, path.Join(sub, f))
		}
	}
	for _, d := range info.Subdirs {
		files = append(files, collectResourceFiles(root, path.Join(sub, d))...)
	}
	return files
}

// isDeletedResourcesTarget reports whether lbl is a pkg_files or resources_lib target that
// Gazelle deletes because its resources directory has no files.
func isDeletedResourcesTarget(lbl label.Label) bool {
	return lbl.Repo == "" && path.Base(lbl.Pkg) == "resources" &&
		(lbl.Name == "resources" || lbl.Name == "resources_lib") &&
		len(collectResourceFiles(lbl.Pkg, "")) == 0
}

// isUnderRel reports whether the slash-separated rel is root or a directory beneath it.
// A plain prefix check would let module "api" claim the sibling "api-client".
func isUnderRel(rel, root string) bool {
	return root == "" || rel == root || strings.HasPrefix(rel, root+"/")
}

func filterStrSlice(elts []string, f func(string) bool) []string {
	var out []string
	for _, elt := range elts {
		if !f(elt) {
			continue
		}
		out = append(out, elt)
	}
	return out
}

func labelsToStrings(labels []label.Label) []string {
	out := make([]string, len(labels))
	for idx, l := range labels {
		out[idx] = l.String()
	}
	return out
}

// allJavaSources reports whether every file is a .java file. Kotlin test sources are not
// recognized as tests by IsJavaTestFile, so they land in the helper set and still need
// java_test_suite.
func allJavaSources(files *sorted_set.SortedSet[javaFile]) bool {
	for _, f := range files.SortedSlice() {
		if filepath.Ext(f.pathRelativeToBazelWorkspaceRoot) != ".java" {
			return false
		}
	}
	return true
}

func testHelperLibname(targetName string) string {
	return targetName + "-test-lib"
}

func ptr[T any](v T) *T {
	return &v
}
