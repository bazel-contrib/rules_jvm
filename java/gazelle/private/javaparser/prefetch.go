package javaparser

import (
	"context"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/javaconfig"
	pb "github.com/bazel-contrib/rules_jvm/java/gazelle/private/javaparser/proto/gazelle/java/javaparser/v0"
	"github.com/bazelbuild/bazel-gazelle/config"
	"github.com/bazelbuild/bazel-gazelle/walk"
	"google.golang.org/grpc"
)

// SourceRoot limits speculative parsing to the directories selected by Gazelle.
type SourceRoot struct {
	Rel       string
	Recursive bool
}

type prefetchedPackage struct {
	files    []string
	metadata *pb.Package
	snapshot cacheKey
}

type prefetch struct {
	done          chan struct{}
	root          string
	packages      map[string]prefetchedPackage
	started       time.Time
	lastKeepAlive atomic.Int64
}

// StartPrefetch discovers selected sources during Gazelle's walk, then parses them concurrently.
func (r *Runner) StartPrefetch(c *config.Config, roots []SourceRoot, batchSize int) {
	if batchSize <= 0 || len(roots) == 0 {
		return
	}
	started := time.Now()
	// Discovery can outlast the server's idle timeout before generation sends requests.
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	stopKeepAlive := r.keepAliveDuringDiscovery(ticker.C)
	defer stopKeepAlive()
	// GetDirInfo shares Gazelle's cache and must not outlive the active walk.
	packages, err := discoverJavaPackages(c, roots)
	if err != nil {
		r.logger.Debug().Err(err).Msg("skipping Java prefetch")
		return
	}
	repoRoot := c.RepoRoot
	pending := &prefetch{done: make(chan struct{}), root: repoRoot, packages: make(map[string]prefetchedPackage), started: started}
	r.prefetch = pending
	go func() {
		defer close(pending.done)
		jobs := make(chan []*pb.ParsePackageRequest)
		var workers sync.WaitGroup
		var mu sync.Mutex
		for i := 0; i < min(max(1, cap(r.parserSlots)), batchCount(len(packages), batchSize)); i++ {
			workers.Add(1)
			go func() {
				defer workers.Done()
				for batch := range jobs {
					before := make(map[string]cacheKey, len(batch))
					for _, request := range batch {
						if snapshot, err := hashRequest(repoRoot, "", request); err == nil {
							before[request.Rel] = snapshot
						}
					}
					response, err := r.parseBatch(context.Background(), batch)
					if err != nil {
						r.logger.Debug().Err(err).Msg("Java batch will be parsed on demand")
						continue
					}
					validated := make(map[string]prefetchedPackage, len(batch))
					for _, request := range batch {
						if metadata := response.GetPackages()[request.Rel]; metadata != nil {
							if snapshot, ok := before[request.Rel]; ok && pending.matches(request.Rel, request.Files, snapshot) {
								validated[request.Rel] = prefetchedPackage{files: request.Files, metadata: metadata, snapshot: snapshot}
							}
						}
					}
					mu.Lock()
					for rel, result := range validated {
						pending.packages[rel] = result
					}
					mu.Unlock()
				}
			}()
		}
		for remaining := packages; len(remaining) > 0; {
			size := min(batchSize, len(remaining))
			jobs <- remaining[:size]
			remaining = remaining[size:]
		}
		close(jobs)
		workers.Wait()
	}()
}

func (r *Runner) WaitForPrefetch() {
	if r.prefetch != nil {
		<-r.prefetch.done
	}
}

func (r *Runner) keepAliveDuringDiscovery(ticks <-chan time.Time) func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticks:
				if _, err := r.parseUncached(ctx, &pb.ParsePackageRequest{}); err != nil && ctx.Err() == nil {
					r.logger.Debug().Err(err).Msg("could not keep Java parser alive during discovery")
				}
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func (r *Runner) parsePackage(ctx context.Context, request *pb.ParsePackageRequest) (*pb.Package, error) {
	if r.prefetch != nil && onlyJavaFiles(request.Files) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-r.prefetch.done:
		}
		if cached, ok := r.prefetch.packages[request.Rel]; ok {
			files := slices.Clone(request.Files)
			slices.Sort(files)
			// Exclusions must use Gazelle's actual selection.
			if slices.Equal(files, cached.files) && r.prefetch.matches(request.Rel, files, cached.snapshot) {
				r.keepParserAlive(ctx)
				return cached.metadata, nil
			}
		}
	}
	return r.parseMixedPackage(ctx, request)
}

func (r *Runner) parseMixedPackage(ctx context.Context, request *pb.ParsePackageRequest) (*pb.Package, error) {
	if r.prefetch == nil {
		return r.parseOnDemand(ctx, request)
	}
	// Mixed packages must not introduce another wait for speculative parsing.
	select {
	case <-r.prefetch.done:
	default:
		return r.parseOnDemand(ctx, request)
	}
	cached, ok := r.prefetch.packages[request.Rel]
	if !ok || cached.metadata.GetName() == "" {
		return r.parseOnDemand(ctx, request)
	}
	var javaFiles, kotlinFiles []string
	for _, file := range request.Files {
		switch {
		case strings.HasSuffix(file, ".java"):
			javaFiles = append(javaFiles, file)
		case strings.HasSuffix(file, ".kt"):
			kotlinFiles = append(kotlinFiles, file)
		default:
			return r.parseOnDemand(ctx, request)
		}
	}
	slices.Sort(javaFiles)
	if len(kotlinFiles) == 0 || !slices.Equal(javaFiles, cached.files) || !r.prefetch.matches(request.Rel, javaFiles, cached.snapshot) {
		return r.parseOnDemand(ctx, request)
	}
	kotlin, err := r.parseOnDemand(ctx, &pb.ParsePackageRequest{Rel: request.Rel, Files: kotlinFiles})
	if err != nil {
		// Java files can change the combined parser's package-validation error.
		return r.parseOnDemand(ctx, request)
	}
	// An empty wire name cannot distinguish a default package from no package declaration.
	// Let the combined parser retain its validation and error messages in ambiguous cases.
	if kotlin.GetName() != cached.metadata.GetName() || !r.prefetch.matches(request.Rel, javaFiles, cached.snapshot) {
		return r.parseOnDemand(ctx, request)
	}
	return mergePackageMetadata(cached.metadata, kotlin), nil
}

func (p *prefetch) matches(rel string, files []string, snapshot cacheKey) bool {
	current, err := hashRequest(p.root, "", &pb.ParsePackageRequest{Rel: rel, Files: files})
	return err == nil && current == snapshot
}

func mergePackageMetadata(a, b *pb.Package) *pb.Package {
	result := &pb.Package{
		Name:                                   a.Name,
		ImportedClasses:                        unionStrings(a.ImportedClasses, b.ImportedClasses),
		ImportedPackagesWithoutSpecificClasses: unionStrings(a.ImportedPackagesWithoutSpecificClasses, b.ImportedPackagesWithoutSpecificClasses),
		WildcardImports:                        unionStrings(a.WildcardImports, b.WildcardImports),
		Mains:                                  unionStrings(a.Mains, b.Mains),
		ExportedClasses:                        unionStrings(a.ExportedClasses, b.ExportedClasses),
		InternalClasses:                        unionStrings(a.InternalClasses, b.InternalClasses),
		AmbiguousInternalClasses:               unionStrings(a.AmbiguousInternalClasses, b.AmbiguousInternalClasses),
		HasInternalDeclarations:                a.GetHasInternalDeclarations() || b.GetHasInternalDeclarations(),
		DeclaredClasses:                        unionStrings(a.DeclaredClasses, b.DeclaredClasses),
		PerClassMetadata:                       make(map[string]*pb.PerClassMetadata),
	}
	for _, source := range []*pb.Package{a, b} {
		for name, metadata := range source.PerClassMetadata {
			target := result.PerClassMetadata[name]
			if target == nil {
				target = &pb.PerClassMetadata{
					PerMethodMetadata: make(map[string]*pb.PerMethodMetadata),
					PerFieldMetadata:  make(map[string]*pb.PerFieldMetadata),
				}
				result.PerClassMetadata[name] = target
			}
			target.AnnotationClassNames = unionStrings(target.AnnotationClassNames, metadata.AnnotationClassNames)
			for method, annotations := range metadata.PerMethodMetadata {
				target.PerMethodMetadata[method] = &pb.PerMethodMetadata{
					AnnotationClassNames: unionStrings(target.PerMethodMetadata[method].GetAnnotationClassNames(), annotations.GetAnnotationClassNames()),
				}
			}
			for field, annotations := range metadata.PerFieldMetadata {
				target.PerFieldMetadata[field] = &pb.PerFieldMetadata{
					AnnotationClassNames: unionStrings(target.PerFieldMetadata[field].GetAnnotationClassNames(), annotations.GetAnnotationClassNames()),
				}
			}
		}
	}
	return result
}

func unionStrings(a, b []string) []string {
	values := slices.Concat(a, b)
	slices.Sort(values)
	return slices.Compact(values)
}

func (r *Runner) acquireParser(ctx context.Context) error {
	if r.parserSlots == nil {
		return nil
	}
	select {
	case r.parserSlots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Runner) releaseParser() {
	if r.parserSlots != nil {
		<-r.parserSlots
	}
}

func (r *Runner) parseUncached(ctx context.Context, request *pb.ParsePackageRequest) (*pb.Package, error) {
	if err := r.acquireParser(ctx); err != nil {
		return nil, err
	}
	defer r.releaseParser()
	return r.rpc.ParsePackage(ctx, request)
}

func (r *Runner) parseBatchUncached(ctx context.Context, batch []*pb.ParsePackageRequest) (*pb.ParseJavaPackagesResponse, error) {
	if err := r.acquireParser(ctx); err != nil {
		return nil, err
	}
	defer r.releaseParser()
	started := time.Now()
	defer func() {
		r.logger.Debug().Int("packages", len(batch)).Dur("duration", time.Since(started)).Msg("Java batch parsed")
	}()
	return r.rpc.ParseJavaPackages(ctx, &pb.ParseJavaPackagesRequest{Packages: batch}, grpc.MaxCallRecvMsgSize(64<<20))
}

func batchCount(total, batchSize int) int {
	if total <= 0 || batchSize <= 0 {
		return 0
	}
	batches := total / batchSize
	if total%batchSize != 0 {
		batches++
	}
	return batches
}

func (r *Runner) keepParserAlive(ctx context.Context) {
	var started time.Time
	var ping *atomic.Int64
	if r.prefetch != nil {
		started, ping = r.prefetch.started, &r.prefetch.lastKeepAlive
	} else if r.cache != nil {
		started, ping = r.cache.started, &r.cache.lastKeepAlive
	} else {
		return
	}
	now := time.Since(started).Nanoseconds()
	last := ping.Load()
	if now-last < int64(10*time.Second) || !ping.CompareAndSwap(last, now) {
		return
	}
	// Reusing metadata must not let the parser's idle timeout expire before an uncached request.
	// Keepalive is best-effort: a failed ping must not discard validated cached metadata.
	if _, err := r.parseUncached(ctx, &pb.ParsePackageRequest{}); err != nil {
		if ctx.Err() != nil {
			ping.CompareAndSwap(now, last)
			return
		}
		r.logger.Debug().Err(err).Msg("could not keep Java parser alive")
	}
}

func onlyJavaFiles(files []string) bool {
	for _, file := range files {
		if !strings.HasSuffix(file, ".java") {
			return false
		}
	}
	return len(files) > 0
}

func discoverJavaPackages(c *config.Config, roots []SourceRoot) ([]*pb.ParsePackageRequest, error) {
	selectedRoots := make(map[string]bool)
	ancestors := make(map[string]bool)
	for _, root := range roots {
		relative := filepath.Clean(root.Rel)
		if filepath.IsAbs(relative) || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("Java source root %q is outside the repository", root.Rel)
		}
		if relative == "." {
			relative = ""
		}
		relative = filepath.ToSlash(relative)
		selectedRoots[relative] = selectedRoots[relative] || root.Recursive
		for parent := relative; parent != ""; {
			parent = path.Dir(parent)
			if parent == "." {
				parent = ""
			}
			ancestors[parent] = true
		}
	}
	var requests []*pb.ParsePackageRequest
	var visit func(string, bool, []string, bool) error
	visit = func(rel string, recursive bool, languages []string, enabled bool) error {
		recurse, selected := selectedRoots[rel]
		recursive = recursive || recurse
		if !recursive && !selected && !ancestors[rel] {
			return nil
		}
		info, err := walk.GetDirInfo(rel)
		if err != nil {
			return err
		}
		ignored := false
		if info.File != nil {
			for _, d := range info.File.Directives {
				switch d.Key {
				case "ignore":
					ignored = true
				case "generation_mode":
					// Update-only mode may combine child files into a parent package.
					// Leave that selection to GenerateRules and on-demand parsing.
					if strings.TrimSpace(d.Value) == "update_only" {
						return nil
					}
				case "lang":
					languages = nil
					if d.Value != "" {
						languages = strings.Split(d.Value, ",")
					}
				case javaconfig.JavaExtensionDirective:
					enabled = d.Value == "enabled"
				}
			}
		}
		if (selected || recursive) && !ignored && enabled && (len(languages) == 0 || slices.Contains(languages, "java")) {
			var files []string
			for _, file := range info.RegularFiles {
				if strings.HasSuffix(file, ".java") {
					files = append(files, file)
				}
			}
			if len(files) > 0 {
				slices.Sort(files)
				requests = append(requests, &pb.ParsePackageRequest{Rel: rel, Files: files})
			}
		}
		for _, subdir := range info.Subdirs {
			if err := visit(path.Join(rel, subdir), recursive, languages, enabled); err != nil {
				return err
			}
		}
		return nil
	}
	if err := visit("", false, c.Langs, true); err != nil {
		return nil, err
	}
	slices.SortFunc(requests, func(a, b *pb.ParsePackageRequest) int {
		return strings.Compare(a.Rel, b.Rel)
	})
	return requests, nil
}
