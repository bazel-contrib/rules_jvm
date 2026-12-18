package javaparser

import (
	"context"
	"fmt"
	"time"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/java"
	pb "github.com/bazel-contrib/rules_jvm/java/gazelle/private/javaparser/proto/gazelle/java/javaparser/v0"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/servermanager"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/sorted_multiset"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/sorted_set"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/rs/zerolog"
	"google.golang.org/grpc/status"
)

type Runner struct {
	logger        zerolog.Logger
	rpc           pb.JavaParserClient
	serverManager *servermanager.ServerManager
	prefetch      *prefetch
	cache         *parseCache
	parserSlots   chan struct{}
}

func NewRunner(logger zerolog.Logger, repoRoot string, javaLogLevel string, workers int) (*Runner, error) {
	cpus := availableCPUs()
	if workers == 0 {
		workers = cpus
	}
	if workers < 1 {
		return nil, fmt.Errorf("Java parser workers must be positive")
	}
	logger.Debug().Int("workers", workers).Int("cpus", cpus).Msg("Java parser concurrency")
	serverManager, err := servermanager.New(repoRoot, javaLogLevel, cpus)
	if err != nil {
		return nil, fmt.Errorf("failed to create javaparser server manager: %v", err)
	}

	conn, err := serverManager.Connect()
	if err != nil {
		return nil, fmt.Errorf("failed to start / connect to javaparser server: %w", err)
	}

	return &Runner{
		logger:        logger.With().Str("_c", "javaparser").Logger(),
		rpc:           pb.NewJavaParserClient(conn),
		serverManager: serverManager,
		parserSlots:   make(chan struct{}, workers),
	}, nil
}

func (r *Runner) ServerManager() *servermanager.ServerManager {
	return r.serverManager
}

type ParsePackageRequest struct {
	Rel   string
	Files []string
}

func (r *Runner) ParsePackage(ctx context.Context, in *ParsePackageRequest) (*java.Package, error) {
	defer func(t time.Time) {
		r.logger.Debug().
			Str("duration", time.Since(t).String()).
			Str("rel", in.Rel).
			Msg("parse package done")
	}(time.Now())

	resp, err := r.parsePackage(ctx, &pb.ParsePackageRequest{Rel: in.Rel, Files: in.Files})
	if err != nil {
		if grpcErr, ok := status.FromError(err); ok {
			// gRPC is an implementation detail of the javaparser layer, and shouldn't be relied on by higher layers.
			// Reformat gRPC-related details here, for more clear error messages.
			return nil, fmt.Errorf("%s: %s", grpcErr.Code().String(), grpcErr.Message())
		}
		return nil, err
	}

	packageName := types.NewPackageName(resp.GetName())
	perClassMetadata := make(map[string]java.PerClassMetadata, len(resp.GetPerClassMetadata()))
	for k, v := range resp.GetPerClassMetadata() {
		annotationClassNames := sorted_set.NewSortedSetFn(nil, types.ClassNameLess)
		for _, annotation := range v.GetAnnotationClassNames() {
			annotationClassName, err := types.ParseClassNameWithPackagePrefix(annotation, packageName)
			if err != nil {
				return nil, fmt.Errorf("failed to parse annotation name %q as a class name in %s: %w", k, annotation, err)
			}
			annotationClassNames.Add(*annotationClassName)
		}

		methodAnnotationClassNames := sorted_multiset.NewSortedMultiSetFn[string, types.ClassName](types.ClassNameLess)
		for method, perMethod := range v.GetPerMethodMetadata() {
			for _, annotation := range perMethod.AnnotationClassNames {
				annotationClassName, err := types.ParseClassNameWithPackagePrefix(annotation, packageName)
				if err != nil {
					return nil, fmt.Errorf("failed to parse annotation name %q as a class name in %s: %w", k, annotation, err)
				}
				methodAnnotationClassNames.Add(method, *annotationClassName)
			}
		}
		fieldAnnotationClassNames := sorted_multiset.NewSortedMultiSetFn[string, types.ClassName](types.ClassNameLess)
		for field, perField := range v.GetPerFieldMetadata() {
			for _, annotation := range perField.AnnotationClassNames {
				annotationClassName, err := types.ParseClassNameWithPackagePrefix(annotation, packageName)
				if err != nil {
					return nil, fmt.Errorf("failed to parse annotation name %q as a class name in %s: %w", k, annotation, err)
				}
				fieldAnnotationClassNames.Add(field, *annotationClassName)
			}
		}
		metadata := java.PerClassMetadata{
			AnnotationClassNames:       annotationClassNames,
			MethodAnnotationClassNames: methodAnnotationClassNames,
			FieldAnnotationClassNames:  fieldAnnotationClassNames,
		}
		perClassMetadata[k] = metadata
	}

	importedClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
	for _, import_ := range resp.GetImportedClasses() {
		className, err := types.ParseClassNameWithPackagePrefix(import_, packageName)
		if err != nil {
			return nil, fmt.Errorf("failed to parse imports: %w", err)
		}
		importedClasses.Add(*className)
	}
	exportedClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
	for _, export := range resp.GetExportedClasses() {
		className, err := types.ParseClassNameWithPackagePrefix(export, packageName)
		if err != nil {
			return nil, fmt.Errorf("failed to parse exports: %w", err)
		}
		exportedClasses.Add(*className)
	}
	defaultImportSamePackageClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
	for _, candidate := range resp.GetDefaultImportSamePackageClasses() {
		className, err := types.ParseClassNameInPackage(candidate, packageName)
		if err != nil {
			return nil, fmt.Errorf("failed to parse default-import same-package classes: %w", err)
		}
		defaultImportSamePackageClasses.Add(*className)
	}
	defaultImportSamePackageExportedClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
	for _, candidate := range resp.GetDefaultImportSamePackageExportedClasses() {
		className, err := types.ParseClassNameInPackage(candidate, packageName)
		if err != nil {
			return nil, fmt.Errorf("failed to parse default-import same-package exported classes: %w", err)
		}
		defaultImportSamePackageExportedClasses.Add(*className)
	}
	internalClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
	for _, internal := range resp.GetInternalClasses() {
		className, err := types.ParseClassNameInPackage(internal, packageName)
		if err != nil {
			return nil, fmt.Errorf("failed to parse internal classes: %w", err)
		}
		internalClasses.Add(*className)
	}
	ambiguousInternalClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
	for _, ambiguous := range resp.GetAmbiguousInternalClasses() {
		className, err := types.ParseClassNameInPackage(ambiguous, packageName)
		if err != nil {
			return nil, fmt.Errorf("failed to parse ambiguous internal classes: %w", err)
		}
		ambiguousInternalClasses.Add(*className)
	}
	declaredClasses := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
	for _, declared := range resp.GetDeclaredClasses() {
		className, err := types.ParseClassNameInPackage(declared, packageName)
		if err != nil {
			return nil, fmt.Errorf("failed to parse declared classes: %w", err)
		}
		declaredClasses.Add(*className)
	}
	importedPackages := sorted_set.NewSortedSetFn([]types.PackageName{}, types.PackageNameLess)
	for _, pkg := range resp.GetImportedPackagesWithoutSpecificClasses() {
		importedPackages.Add(types.NewPackageName(pkg))
	}
	mains := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
	for _, main := range resp.GetMains() {
		mains.Add(types.NewClassName(packageName, main))
	}

	return &java.Package{
		Name:                                    packageName,
		ImportedClasses:                         importedClasses,
		ExportedClasses:                         exportedClasses,
		DefaultImportSamePackageClasses:         defaultImportSamePackageClasses,
		DefaultImportSamePackageExportedClasses: defaultImportSamePackageExportedClasses,
		InternalClasses:                         internalClasses,
		DeclaredClasses:                         declaredClasses,
		ImportedPackagesWithoutSpecificClasses:  importedPackages,
		WildcardImports:                         sorted_set.NewSortedSet(resp.GetWildcardImports()),
		Mains:                                   mains,
		Files:                                   sorted_set.NewSortedSet(in.Files),
		TestPackage:                             java.IsTestPackage(in.Rel),
		PerClassMetadata:                        perClassMetadata,

		AmbiguousInternalClasses: ambiguousInternalClasses,
		HasInternalDeclarations:  resp.GetHasInternalDeclarations(),
	}, nil
}
