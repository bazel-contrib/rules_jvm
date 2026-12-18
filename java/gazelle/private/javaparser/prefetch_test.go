package javaparser

import (
	"context"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/bazel-contrib/rules_jvm/java/gazelle/private/javaparser/proto/gazelle/java/javaparser/v0"
	"github.com/bazelbuild/bazel-gazelle/config"
	"github.com/bazelbuild/bazel-gazelle/rule"
	"github.com/bazelbuild/bazel-gazelle/walk"
	"github.com/rs/zerolog"
	"google.golang.org/grpc"
)

func TestPrefetchUsesGazellesSelectedJavaFiles(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{
		"BUILD.bazel":            "# gazelle:exclude excluded\n# gazelle:exclude **/Skip.java\n# gazelle:directive_file gazelle.conf\n",
		"gazelle.conf":           "# gazelle:exclude external\n",
		".bazelignore":           "ignored\n",
		"src/BUILD.bazel":        "# gazelle:exclude nested\n",
		"src/child/Child.java":   "package child; class Child {}",
		"other/Other.java":       "package other; class Other {}",
		"src/Keep.java":          "package example; class Keep {}",
		"src/Skip.java":          "invalid excluded Java",
		"src/nested/Nested.java": "invalid excluded Java",
		"excluded/A.java":        "invalid excluded Java",
		"external/A.java":        "invalid excluded Java",
		"ignored/A.java":         "invalid excluded Java",
	} {
		writePrefetchFixture(t, root, name, content)
	}
	for _, test := range []struct {
		name  string
		roots []SourceRoot
		args  []string
	}{
		{"repository", []SourceRoot{{Recursive: true}}, nil},
		{"explicit root", []SourceRoot{{Rel: "src", Recursive: true}}, nil},
		{"non-recursive", []SourceRoot{{Rel: "src"}}, nil},
		{"multiple roots", []SourceRoot{{Rel: "src"}, {Rel: "other"}}, nil},
		{"overlapping roots", []SourceRoot{{Rel: "src", Recursive: true}, {Rel: "src/child", Recursive: true}}, nil},
		{"CLI exclusion", []SourceRoot{{Recursive: true}}, []string{"-exclude=src/child"}},
		{"excluded explicit root", []SourceRoot{{Rel: "excluded", Recursive: true}}, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			runner := &Runner{rpc: &prefetchTestClient{}, logger: zerolog.Nop()}
			selected := make(map[string][]string)
			withPrefetchWalk(t, root, test.roots, test.args, func(c *config.Config) {
				runner.StartPrefetch(c, test.roots, 512)
			}, func(rel string, files []string) {
				for _, file := range files {
					if filepath.Ext(file) == ".java" {
						selected[rel] = append(selected[rel], file)
					}
				}
			})
			runner.WaitForPrefetch()
			prefetched := make(map[string][]string)
			if runner.prefetch != nil {
				for rel, pkg := range runner.prefetch.packages {
					prefetched[rel] = pkg.files
				}
			}
			if !reflect.DeepEqual(prefetched, selected) {
				t.Fatalf("prefetched = %v, Gazelle selected %v", prefetched, selected)
			}
		})
	}
}

func TestPrefetchSkipsDisabledPackagesButVisitsEnabledChildren(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{
		"BUILD.bazel":                     "# gazelle:java_extension disabled\n# gazelle:lang proto\n",
		"Disabled.java":                   "invalid disabled Java",
		"child/Disabled.java":             "invalid disabled Java",
		"enabled/BUILD.bazel":             "# gazelle:java_extension enabled\n# gazelle:lang java\n",
		"enabled/Keep.java":               "package example; class Keep {}",
		"enabled/ignored/BUILD.bazel":     "# gazelle:ignore\n",
		"enabled/ignored/Skip.java":       "invalid ignored Java",
		"enabled/ignored/child/Keep.java": "package example; class Keep {}",
	} {
		writePrefetchFixture(t, root, name, content)
	}
	var packages []*pb.ParsePackageRequest
	withPrefetchWalk(t, root, []SourceRoot{{Recursive: true}}, nil, func(c *config.Config) {
		var err error
		packages, err = discoverJavaPackages(c, []SourceRoot{{Recursive: true}})
		if err != nil {
			t.Fatal(err)
		}
	}, nil)
	var got []string
	for _, pkg := range packages {
		got = append(got, pkg.Rel)
	}
	want := []string{"enabled", "enabled/ignored/child"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("prefetched packages = %v, want %v", got, want)
	}
}

func TestUpdateOnlyPackagesUseGazellesCombinedFileSelectionOnDemand(t *testing.T) {
	root := t.TempDir()
	writePrefetchFixture(t, root, "BUILD.bazel", "# gazelle:generation_mode update_only\n")
	writeJavaFile(t, root, "A.java")
	writeJavaFile(t, root, "child/B.java")
	client := &cacheTestClient{}
	runner := &Runner{rpc: client, logger: zerolog.Nop()}
	var selected []string
	withPrefetchWalk(t, root, []SourceRoot{{Recursive: true}}, nil, func(c *config.Config) {
		runner.StartPrefetch(c, []SourceRoot{{Recursive: true}}, 512)
	}, func(rel string, files []string) {
		if rel == "" {
			selected = files
		}
	})
	runner.WaitForPrefetch()
	if len(runner.prefetch.packages) != 0 {
		t.Fatal("update-only packages were speculatively parsed")
	}
	var files []string
	for _, file := range selected {
		if filepath.Ext(file) == ".java" {
			files = append(files, file)
		}
	}
	if !reflect.DeepEqual(files, []string{"A.java", "child/B.java"}) {
		t.Fatalf("Gazelle selected %v, want combined parent and child files", files)
	}
	got, err := runner.parsePackage(context.Background(), &pb.ParsePackageRequest{Files: files})
	if err != nil || got.GetName() != "example" || client.calls.Load() != 1 {
		t.Fatalf("on-demand parse = %v, %v; calls = %d", got, err, client.calls.Load())
	}
}

func TestSelectedPackagesRetainOnDemandMetadataAndErrors(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			root := t.TempDir()
			writePrefetchFixture(t, root, "BUILD.bazel", "# gazelle:exclude src/Skip.java\n")
			writeJavaFile(t, root, "src/A.java")
			writeJavaFile(t, root, "src/Skip.java")
			client := &cacheTestClient{fail: fail}
			runner := &Runner{rpc: client, logger: zerolog.Nop()}
			startPrefetchForTest(t, runner, root, []SourceRoot{{Recursive: true}}, 512)
			runner.WaitForPrefetch()
			request := &pb.ParsePackageRequest{Rel: "src", Files: []string{"A.java"}}
			got, gotErr := runner.parsePackage(context.Background(), request)
			onDemand := Runner{rpc: &cacheTestClient{fail: fail}}
			want, wantErr := onDemand.parsePackage(context.Background(), request)
			if !reflect.DeepEqual(got, want) || fmt.Sprint(gotErr) != fmt.Sprint(wantErr) {
				t.Fatalf("prefetched parse = %v, %v; on-demand parse = %v, %v", got, gotErr, want, wantErr)
			}
			wantCalls := int32(1)
			if fail {
				wantCalls++
			}
			if got := client.calls.Load(); got != wantCalls {
				t.Fatalf("parser calls = %d, want %d", got, wantCalls)
			}
		})
	}
}

type prefetchWalkConfigurer struct {
	config.CommonConfigurer
	start func(*config.Config)
}

func (c *prefetchWalkConfigurer) KnownDirectives() []string {
	return append(c.CommonConfigurer.KnownDirectives(), "java_extension")
}

func (c *prefetchWalkConfigurer) Configure(cfg *config.Config, rel string, f *rule.File) {
	c.CommonConfigurer.Configure(cfg, rel, f)
	if rel == "" {
		c.start(cfg)
	}
}

func withPrefetchWalk(t testing.TB, root string, roots []SourceRoot, args []string, start func(*config.Config), selected func(string, []string)) {
	t.Helper()
	c := config.New()
	c.RepoRoot, c.WorkDir = root, root
	wc := &walk.Configurer{}
	fs := flag.NewFlagSet(t.Name(), flag.ContinueOnError)
	wc.RegisterFlags(fs, "update", c)
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}
	if err := wc.CheckFlags(fs, c); err != nil {
		t.Fatal(err)
	}
	dirs := make([]string, len(roots))
	mode := walk.UpdateDirsMode
	for i, source := range roots {
		dirs[i] = filepath.Join(root, source.Rel)
		if source.Recursive {
			mode = walk.UpdateSubdirsMode
		}
	}
	err := walk.Walk2(c, []config.Configurer{wc, &prefetchWalkConfigurer{start: start}}, dirs, mode, func(args walk.Walk2FuncArgs) walk.Walk2FuncResult {
		if args.Update && selected != nil {
			selected(args.Rel, args.RegularFiles)
		}
		return walk.Walk2FuncResult{}
	})
	if err != nil {
		t.Fatal(err)
	}
}

func writePrefetchFixture(t testing.TB, root, name, content string) {
	t.Helper()
	file := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func startPrefetchForTest(t *testing.T, runner *Runner, root string, roots []SourceRoot, batchSize int) {
	t.Helper()
	withPrefetchWalk(t, root, roots, nil, func(c *config.Config) {
		runner.StartPrefetch(c, roots, batchSize)
	}, nil)
}

func BenchmarkPrefetchExcludedTree(b *testing.B) {
	root := b.TempDir()
	writePrefetchFixture(b, root, "BUILD.bazel", "# gazelle:exclude excluded\n")
	for i := 0; i < 474; i++ {
		writePrefetchFixture(b, root, fmt.Sprintf("excluded/p%d/A.java", i), "package example; class A {}")
	}
	for i := 0; i < 4; i++ {
		writePrefetchFixture(b, root, fmt.Sprintf("selected/p%d/A.java", i), "package example; class A {}")
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		runner := &Runner{rpc: &prefetchTestClient{}, logger: zerolog.Nop()}
		withPrefetchWalk(b, root, []SourceRoot{{Recursive: true}}, nil, func(c *config.Config) {
			runner.StartPrefetch(c, []SourceRoot{{Recursive: true}}, 512)
		}, nil)
		runner.WaitForPrefetch()
		b.ReportMetric(float64(len(runner.prefetch.packages)), "packages/op")
	}
}

func TestDiscoverJavaPackagesRespectsScope(t *testing.T) {
	root := t.TempDir()
	writePrefetchFixture(t, root, ".bazelignore", "src/bazel-out\n")
	for _, file := range []string{"src/A.java", "src/B.kt", "src/child/B.java", "other/C.java", "src/bazel-out/Generated.java"} {
		writeJavaFile(t, root, file)
	}
	if err := os.Symlink(filepath.Join(root, "other"), filepath.Join(root, "src", "linked")); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name  string
		roots []SourceRoot
		want  map[string][]string
	}{
		{"directory", []SourceRoot{{Rel: "src"}}, map[string][]string{"src": {"A.java"}}},
		{"recursive", []SourceRoot{{Rel: "src", Recursive: true}}, map[string][]string{"src": {"A.java"}, "src/child": {"B.java"}}},
		{"overlapping", []SourceRoot{{Rel: "src", Recursive: true}, {Rel: "src/child", Recursive: true}}, map[string][]string{"src": {"A.java"}, "src/child": {"B.java"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var packages []*pb.ParsePackageRequest
			var err error
			withPrefetchWalk(t, root, test.roots, nil, func(c *config.Config) {
				packages, err = discoverJavaPackages(c, test.roots)
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			got := map[string][]string{}
			for _, request := range packages {
				got[request.Rel] = request.Files
			}
			if !reflect.DeepEqual(test.want, got) {
				t.Fatalf("packages = %v, want %v", got, test.want)
			}
			if len(packages) != len(test.want) {
				t.Fatal("duplicate package requests")
			}
		})
	}
}

func TestPrefetchOnlyReusesTheExactJavaFileSelection(t *testing.T) {
	root := t.TempDir()
	writeJavaFile(t, root, "src/A.java")
	writeJavaFile(t, root, "src/B.java")
	client := &prefetchTestClient{}
	runner := &Runner{rpc: client, logger: zerolog.Nop()}
	startPrefetchForTest(t, runner, root, []SourceRoot{{Rel: "src", Recursive: true}}, 1)
	runner.WaitForPrefetch()

	for _, test := range []struct {
		name        string
		files       []string
		wantPackage string
	}{
		{"exact", []string{"A.java", "B.java"}, "prefetched"},
		{"reordered", []string{"B.java", "A.java"}, "prefetched"},
		{"excluded file", []string{"A.java"}, "ordinary"},
		{"mixed Kotlin", []string{"A.java", "B.java", "C.kt"}, "ordinary"},
		{"new file", []string{"A.java", "B.java", "C.java"}, "ordinary"},
	} {
		t.Run(test.name, func(t *testing.T) {
			result, err := runner.ParsePackage(context.Background(), &ParsePackageRequest{Rel: "src", Files: test.files})
			if err != nil {
				t.Fatal(err)
			}
			if result.Name.Name != test.wantPackage {
				t.Fatalf("package = %q, want %q", result.Name.Name, test.wantPackage)
			}
			if result.Files.Len() != len(test.files) {
				t.Fatal("requested files were lost")
			}
		})
	}
	if got := client.ordinaryCalls.Load(); got != 4 {
		t.Fatalf("ordinary calls = %d, want 4", got)
	}
}

func TestPrefetchFailureFallsBackToOrdinaryParsing(t *testing.T) {
	for _, failRPC := range []bool{false, true} {
		t.Run(fmt.Sprint(failRPC), func(t *testing.T) {
			root := t.TempDir()
			writeJavaFile(t, root, "src/A.java")
			client := &prefetchTestClient{failRPC: failRPC, omitPackages: true}
			runner := &Runner{rpc: client, logger: zerolog.Nop()}
			startPrefetchForTest(t, runner, root, []SourceRoot{{Rel: "src", Recursive: true}}, 1)
			runner.WaitForPrefetch()
			result, err := runner.ParsePackage(context.Background(), &ParsePackageRequest{Rel: "src", Files: []string{"A.java"}})
			if err != nil {
				t.Fatal(err)
			}
			if result.Name.Name != "ordinary" || client.ordinaryCalls.Load() != 1 {
				t.Fatal("failed prefetch did not fall back")
			}
		})
	}
}

func TestPrefetchFallsBackWhenSourcesChange(t *testing.T) {
	for _, cached := range []bool{false, true} {
		for _, duringBatch := range []bool{false, true} {
			for _, mixed := range []bool{false, true} {
				t.Run(fmt.Sprintf("cache=%t/duringBatch=%t/mixed=%t", cached, duringBatch, mixed), func(t *testing.T) {
					root := t.TempDir()
					writeJavaFile(t, root, "src/A.java")
					writeJavaFile(t, root, "src/B.kt")
					edit := func() {
						if err := os.WriteFile(filepath.Join(root, "src/A.java"), []byte("class Changed {}"), 0600); err != nil {
							t.Error(err)
						}
					}
					client := &prefetchTestClient{}
					if duringBatch {
						client.duringBatch = edit
					}
					runner := &Runner{rpc: client, logger: zerolog.Nop()}
					if cached {
						runner.cache = cacheForTest(t, t.TempDir(), root, "v1", 32<<20)
					}
					startPrefetchForTest(t, runner, root, []SourceRoot{{Rel: "src"}}, 1)
					runner.WaitForPrefetch()
					if !duringBatch {
						edit()
					}
					files := []string{"A.java"}
					if mixed {
						files = append(files, "B.kt")
					}
					got, err := runner.parsePackage(context.Background(), &pb.ParsePackageRequest{Rel: "src", Files: files})
					if err != nil || got.GetName() != "ordinary" || client.ordinaryCalls.Load() != 1 {
						t.Fatalf("parse = %v, %v; ordinary calls = %d", got, err, client.ordinaryCalls.Load())
					}
				})
			}
		}
	}
}

func TestMixedPackageRechecksJavaSourcesAfterParsingKotlin(t *testing.T) {
	root := t.TempDir()
	writeJavaFile(t, root, "src/A.java")
	client := &mixedPackageClient{metadata: &pb.Package{Name: "example"}}
	pending := &prefetch{done: make(chan struct{}), root: root, packages: map[string]prefetchedPackage{
		"src": prefetchedPackageForTest(t, root, []string{"A.java"}, &pb.Package{Name: "example"}),
	}}
	close(pending.done)
	client.duringParse = func() {
		if err := os.WriteFile(filepath.Join(root, "src/A.java"), []byte("class Changed {}"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	runner := Runner{rpc: client, prefetch: pending}
	_, err := runner.parsePackage(context.Background(), &pb.ParsePackageRequest{Rel: "src", Files: []string{"A.java", "B.kt"}})
	if err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"B.kt"}, {"A.java", "B.kt"}}
	if !reflect.DeepEqual(client.requests, want) {
		t.Fatalf("requests = %v, want %v", client.requests, want)
	}
}

func TestPrefetchBatchesRequestsWithoutPersistingResults(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 5; i++ {
		writeJavaFile(t, root, fmt.Sprintf("src/p%d/A.java", i))
	}
	client := &prefetchTestClient{}
	for run := 0; run < 2; run++ {
		runner := &Runner{rpc: client, logger: zerolog.Nop()}
		startPrefetchForTest(t, runner, root, []SourceRoot{{Rel: "src", Recursive: true}}, 2)
		runner.WaitForPrefetch()
	}
	if got := client.batchCalls.Load(); got != 6 {
		t.Fatalf("batch calls = %d, want 6", got)
	}
	if got := client.largestBatch.Load(); got > 2 {
		t.Fatalf("batch contains %d packages, want at most 2", got)
	}
}

func TestDisabledPrefetchUsesOrdinaryParsing(t *testing.T) {
	client := &prefetchTestClient{}
	runner := &Runner{rpc: client, logger: zerolog.Nop()}
	runner.StartPrefetch(&config.Config{RepoRoot: t.TempDir()}, []SourceRoot{{Recursive: true}}, 0)
	result, err := runner.ParsePackage(context.Background(), &ParsePackageRequest{Files: []string{"A.java"}})
	if err != nil {
		t.Fatal(err)
	}
	if result.Name.Name != "ordinary" || client.batchCalls.Load() != 0 {
		t.Fatal("disabled prefetch did not use ordinary parsing")
	}
}

func TestPrefetchedPackagesKeepTheParserAlive(t *testing.T) {
	root := t.TempDir()
	writeJavaFile(t, root, "src/A.java")
	client := &prefetchTestClient{}
	runner := &Runner{rpc: client, logger: zerolog.Nop()}
	startPrefetchForTest(t, runner, root, []SourceRoot{{Rel: "src"}}, 1)
	runner.WaitForPrefetch()
	runner.prefetch.started = time.Now().Add(-time.Minute)
	for i := 0; i < 2; i++ {
		result, err := runner.ParsePackage(context.Background(), &ParsePackageRequest{Rel: "src", Files: []string{"A.java"}})
		if err != nil {
			t.Fatal(err)
		}
		if result.Name.Name != "prefetched" {
			t.Fatal("keepalive discarded prefetched metadata")
		}
	}
	if got := client.keepAliveCalls.Load(); got != 1 {
		t.Fatalf("keepalive calls = %d, want 1", got)
	}
}

func TestPrefetchedPackagesReturnMetadataWhenKeepAliveFails(t *testing.T) {
	root := t.TempDir()
	writeJavaFile(t, root, "src/A.java")
	client := &prefetchTestClient{}
	runner := &Runner{rpc: client, logger: zerolog.Nop()}
	startPrefetchForTest(t, runner, root, []SourceRoot{{Rel: "src"}}, 1)
	runner.WaitForPrefetch()
	runner.prefetch.started = time.Now().Add(-time.Minute)
	client.failKeepAlive = true
	for range 2 {
		result, err := runner.ParsePackage(context.Background(), &ParsePackageRequest{Rel: "src", Files: []string{"A.java"}})
		if err != nil {
			t.Fatalf("ParsePackage failed on keepalive error: %v", err)
		}
		if result.Name.Name != "prefetched" {
			t.Fatalf("package = %q, want prefetched", result.Name.Name)
		}
	}
	if got := client.keepAliveCalls.Load(); got != 1 {
		t.Fatalf("keepalive calls = %d, want 1", got)
	}
}

func TestPrefetchBatchCountAvoidsSignedOverflow(t *testing.T) {
	t.Run("batchCount", func(t *testing.T) {
		for _, tc := range []struct {
			total     int
			batchSize int
			want      int
		}{
			{0, 512, 0},
			{0, math.MaxInt, 0},
			{1, math.MaxInt, 1},
			{2, math.MaxInt, 1},
			{4, 2, 2},
			{5, 2, 3},
			{math.MaxInt, 1, math.MaxInt},
			{math.MaxInt, math.MaxInt, 1},
		} {
			if got := batchCount(tc.total, tc.batchSize); got != tc.want {
				t.Errorf("batchCount(%d, %d) = %d, want %d", tc.total, tc.batchSize, got, tc.want)
			}
		}
	})
	t.Run("StartPrefetch at MaxInt", func(t *testing.T) {
		root := t.TempDir()
		writeJavaFile(t, root, "src/p0/A.java")
		writeJavaFile(t, root, "src/p1/A.java")
		client := &prefetchTestClient{}
		runner := &Runner{rpc: client, logger: zerolog.Nop(), parserSlots: make(chan struct{}, 2)}
		startPrefetchForTest(t, runner, root, []SourceRoot{{Rel: "src", Recursive: true}}, math.MaxInt)
		runner.WaitForPrefetch()
		if got := client.batchCalls.Load(); got != 1 {
			t.Fatalf("batch calls = %d, want 1", got)
		}
		if got := len(runner.prefetch.packages); got != 2 {
			t.Fatalf("prefetched packages = %d, want 2", got)
		}
	})
}

func TestDiscoveryKeepAliveRepeatsAndCancelsPendingRequests(t *testing.T) {
	client := &discoveryKeepAliveClient{
		requests:  make(chan *pb.ParsePackageRequest, 2),
		complete:  make(chan struct{}),
		cancelled: make(chan struct{}),
	}
	runner := Runner{rpc: client, logger: zerolog.Nop(), parserSlots: make(chan struct{}, 1)}
	ticks := make(chan time.Time, 2)
	stop := runner.keepAliveDuringDiscovery(ticks)
	defer stop()
	for i := 0; i < 2; i++ {
		ticks <- time.Now()
		select {
		case request := <-client.requests:
			if request.Rel != "" || len(request.Files) != 0 {
				t.Fatalf("keepalive requested source metadata: %v", request)
			}
		case <-time.After(time.Second):
			t.Fatal("discovery did not keep the parser alive")
		}
		if i == 0 {
			client.complete <- struct{}{}
		}
	}
	stop()
	select {
	case <-client.cancelled:
	default:
		t.Fatal("finishing discovery left a keepalive request running")
	}
	if len(runner.parserSlots) != 0 {
		t.Fatal("keepalive retained a parser slot")
	}
}

type discoveryKeepAliveClient struct {
	pb.JavaParserClient
	requests  chan *pb.ParsePackageRequest
	complete  chan struct{}
	cancelled chan struct{}
}

func (c *discoveryKeepAliveClient) ParsePackage(ctx context.Context, request *pb.ParsePackageRequest, _ ...grpc.CallOption) (*pb.Package, error) {
	c.requests <- request
	select {
	case <-c.complete:
		return &pb.Package{}, nil
	case <-ctx.Done():
		close(c.cancelled)
		return nil, ctx.Err()
	}
}

func TestWaitingForPrefetchRespectsCancellation(t *testing.T) {
	runner := &Runner{prefetch: &prefetch{done: make(chan struct{})}, logger: zerolog.Nop()}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := runner.parsePackage(ctx, &pb.ParsePackageRequest{Files: []string{"A.java"}}); err != context.Canceled {
		t.Fatalf("cancelled parse returned %v", err)
	}
}

func TestMixedPackagesReuseOnlyExactCompletedJavaResults(t *testing.T) {
	for _, test := range []struct {
		name                       string
		files                      []string
		javaName, kotlinName       string
		pending, missing, disabled bool
		wantRequests               [][]string
	}{
		{name: "exact", files: []string{"A.java", "B.java", "C.kt"}, javaName: "example", kotlinName: "example", wantRequests: [][]string{{"C.kt"}}},
		{name: "reordered", files: []string{"C.kt", "B.java", "A.java"}, javaName: "example", kotlinName: "example", wantRequests: [][]string{{"C.kt"}}},
		{name: "excluded Java file", files: []string{"A.java", "C.kt"}, javaName: "example", kotlinName: "example"},
		{name: "new Java file", files: []string{"A.java", "B.java", "New.java", "C.kt"}, javaName: "example", kotlinName: "example"},
		{name: "unfinished prefetch", files: []string{"A.java", "B.java", "C.kt"}, javaName: "example", kotlinName: "example", pending: true},
		{name: "failed or missing prefetch", files: []string{"A.java", "B.java", "C.kt"}, javaName: "example", kotlinName: "example", missing: true},
		{name: "disabled prefetch", files: []string{"A.java", "B.java", "C.kt"}, javaName: "example", kotlinName: "example", disabled: true},
		{name: "unnamed Java package", files: []string{"A.java", "B.java", "C.kt"}, kotlinName: "example"},
		{name: "unnamed Kotlin package", files: []string{"A.java", "B.java", "C.kt"}, javaName: "example", wantRequests: [][]string{{"C.kt"}, {"A.java", "B.java", "C.kt"}}},
		{name: "different packages", files: []string{"A.java", "B.java", "C.kt"}, javaName: "example", kotlinName: "other", wantRequests: [][]string{{"C.kt"}, {"A.java", "B.java", "C.kt"}}},
		{name: "other files", files: []string{"A.java", "B.java", "C.kt", "D.scala"}, javaName: "example", kotlinName: "example"},
		{name: "Kotlin only", files: []string{"C.kt"}, javaName: "example", kotlinName: "example"},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &mixedPackageClient{metadata: &pb.Package{Name: test.kotlinName}}
			pending := &prefetch{done: make(chan struct{}), root: t.TempDir(), packages: map[string]prefetchedPackage{}}
			if !test.missing {
				pending.packages["src"] = prefetchedPackageForTest(t, pending.root, []string{"A.java", "B.java"}, &pb.Package{Name: test.javaName})
			}
			if !test.pending {
				close(pending.done)
			}
			runner := Runner{rpc: client, prefetch: pending, logger: zerolog.Nop()}
			if test.disabled {
				runner.prefetch = nil
			}
			originalFiles := append([]string(nil), test.files...)
			result, err := runner.ParsePackage(context.Background(), &ParsePackageRequest{Rel: "src", Files: test.files})
			if err != nil {
				t.Fatal(err)
			}
			want := test.wantRequests
			if want == nil {
				want = [][]string{test.files}
			}
			if !reflect.DeepEqual(client.requests, want) {
				t.Fatalf("requests = %v, want %v", client.requests, want)
			}
			if !reflect.DeepEqual(test.files, originalFiles) || result.Files.Len() != len(test.files) {
				t.Fatal("original file selection changed")
			}
		})
	}
}

func TestMixedPackagePrefetchPreservesWildcardMetadata(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		javaImports, kotlinImports []string
	}{
		{"Java", []string{"shared.Java.*"}, nil},
		{"Kotlin", nil, []string{"shared.kotlin.*"}},
		{"both", []string{"shared.Java.*"}, []string{"shared.kotlin.*"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			javaData := &pb.Package{Name: "example", WildcardImports: tc.javaImports}
			kotlinData := &pb.Package{Name: "example", WildcardImports: tc.kotlinImports}
			pending := &prefetch{
				done: make(chan struct{}), root: root,
				packages: map[string]prefetchedPackage{"src": prefetchedPackageForTest(t, root, []string{"A.java"}, javaData)},
			}
			close(pending.done)
			runner := Runner{logger: zerolog.Nop(), rpc: &mixedPackageClient{metadata: kotlinData}, prefetch: pending}
			pkg, err := runner.ParsePackage(context.Background(), &ParsePackageRequest{Rel: "src", Files: []string{"A.java", "B.kt"}})
			if err != nil {
				t.Fatal(err)
			}
			want := unionStrings(tc.javaImports, tc.kotlinImports)
			if got := pkg.WildcardImports.SortedSlice(); !reflect.DeepEqual(got, want) {
				t.Errorf("wildcard imports = %v, want %v", got, want)
			}
			if _, err := SourceFactsFromPackage("src", "main", pkg); err != nil {
				t.Errorf("source facts rejected mixed parser metadata: %v", err)
			}
		})
	}
}

func TestMixedPackageMetadataIsUnionedWithoutChangingInputs(t *testing.T) {
	javaData := packageMetadata("example.Java")
	kotlinData := packageMetadata("example.Kotlin")
	root := t.TempDir()
	pending := &prefetch{
		done:     make(chan struct{}),
		root:     root,
		packages: map[string]prefetchedPackage{"src": prefetchedPackageForTest(t, root, []string{"A.java"}, javaData)},
	}
	close(pending.done)
	client := &mixedPackageClient{metadata: kotlinData}
	runner := Runner{rpc: client, prefetch: pending}
	result, err := runner.parsePackage(context.Background(), &pb.ParsePackageRequest{Rel: "src", Files: []string{"A.java", "B.kt"}})
	if err != nil {
		t.Fatal(err)
	}
	expected := packageMetadata("example.Java", "example.Kotlin")
	if !reflect.DeepEqual(result, expected) {
		t.Fatalf("metadata = %v, want %v", result, expected)
	}
	result.ImportedClasses[0] = "changed"
	result.PerClassMetadata["example.Shared"].AnnotationClassNames[0] = "changed"
	result.PerClassMetadata["example.Shared"].PerMethodMetadata["method"].AnnotationClassNames[0] = "changed"
	result.PerClassMetadata["example.Shared"].PerFieldMetadata["field"].AnnotationClassNames[0] = "changed"
	if !reflect.DeepEqual(javaData, packageMetadata("example.Java")) || !reflect.DeepEqual(kotlinData, packageMetadata("example.Kotlin")) {
		t.Fatal("merging or using the result changed an input")
	}
}

func TestMixedPackagePreservesCombinedValidationErrors(t *testing.T) {
	for _, kotlinError := range []error{nil, fmt.Errorf("Kotlin-only package validation failed")} {
		t.Run(fmt.Sprint(kotlinError), func(t *testing.T) {
			client := &mixedPackageClient{
				metadata:      &pb.Package{Name: "other"},
				combinedError: fmt.Errorf("expected exactly one Java package"),
				kotlinError:   kotlinError,
			}
			root := t.TempDir()
			pending := &prefetch{done: make(chan struct{}), root: root, packages: map[string]prefetchedPackage{
				"src": prefetchedPackageForTest(t, root, []string{"A.java"}, &pb.Package{Name: "example"}),
			}}
			close(pending.done)
			runner := Runner{rpc: client, prefetch: pending}
			_, err := runner.parsePackage(context.Background(), &pb.ParsePackageRequest{Rel: "src", Files: []string{"A.java", "B.kt"}})
			if err != client.combinedError {
				t.Fatalf("error = %v, want the combined parser's error", err)
			}
		})
	}
}

func packageMetadata(names ...string) *pb.Package {
	values := append(append([]string(nil), names...), "example.Shared")
	return &pb.Package{
		Name:                                   "example",
		ImportedClasses:                        append([]string(nil), values...),
		ImportedPackagesWithoutSpecificClasses: append([]string(nil), values...),
		ExportedClasses:                        append([]string(nil), values...),
		InternalClasses:                        append([]string(nil), values...),
		AmbiguousInternalClasses:               append([]string(nil), values...),
		DeclaredClasses:                        append([]string(nil), values...),
		Mains:                                  append([]string(nil), values...),
		PerClassMetadata: map[string]*pb.PerClassMetadata{
			"example.Shared": {
				AnnotationClassNames: append([]string(nil), values...),
				PerMethodMetadata:    map[string]*pb.PerMethodMetadata{"method": {AnnotationClassNames: append([]string(nil), values...)}},
				PerFieldMetadata:     map[string]*pb.PerFieldMetadata{"field": {AnnotationClassNames: append([]string(nil), values...)}},
			},
		},
	}
}

type mixedPackageClient struct {
	pb.JavaParserClient
	metadata      *pb.Package
	requests      [][]string
	combinedError error
	kotlinError   error
	duringParse   func()
}

func (c *mixedPackageClient) ParsePackage(_ context.Context, request *pb.ParsePackageRequest, _ ...grpc.CallOption) (*pb.Package, error) {
	c.requests = append(c.requests, append([]string(nil), request.Files...))
	if c.duringParse != nil {
		c.duringParse()
	}
	if len(request.Files) > 1 && c.combinedError != nil {
		return nil, c.combinedError
	}
	return c.metadata, c.kotlinError
}

func writeJavaFile(t *testing.T, root, relative string) {
	t.Helper()
	file := filepath.Join(root, relative)
	if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("class Example {}"), 0644); err != nil {
		t.Fatal(err)
	}
}

func prefetchedPackageForTest(t *testing.T, root string, files []string, metadata *pb.Package) prefetchedPackage {
	t.Helper()
	for _, file := range files {
		writeJavaFile(t, root, "src/"+file)
	}
	snapshot, err := hashRequest(root, "", &pb.ParsePackageRequest{Rel: "src", Files: files})
	if err != nil {
		t.Fatal(err)
	}
	return prefetchedPackage{files: files, metadata: metadata, snapshot: snapshot}
}

type prefetchTestClient struct {
	pb.JavaParserClient
	ordinaryCalls  atomic.Int32
	keepAliveCalls atomic.Int32
	batchCalls     atomic.Int32
	largestBatch   atomic.Int32
	omitPackages   bool
	failRPC        bool
	failKeepAlive  bool
	duringBatch    func()
}

func (c *prefetchTestClient) ParsePackage(_ context.Context, request *pb.ParsePackageRequest, _ ...grpc.CallOption) (*pb.Package, error) {
	if len(request.Files) == 0 {
		c.keepAliveCalls.Add(1)
		if c.failKeepAlive {
			return nil, fmt.Errorf("keepalive failed")
		}
		return &pb.Package{}, nil
	}
	c.ordinaryCalls.Add(1)
	return &pb.Package{Name: "ordinary"}, nil
}

func (c *prefetchTestClient) ParseJavaPackages(_ context.Context, request *pb.ParseJavaPackagesRequest, _ ...grpc.CallOption) (*pb.ParseJavaPackagesResponse, error) {
	c.batchCalls.Add(1)
	if c.duringBatch != nil {
		c.duringBatch()
	}
	size := int32(len(request.Packages))
	for old := c.largestBatch.Load(); size > old; old = c.largestBatch.Load() {
		if c.largestBatch.CompareAndSwap(old, size) {
			break
		}
	}
	if c.failRPC {
		return nil, fmt.Errorf("batch failed")
	}
	response := &pb.ParseJavaPackagesResponse{Packages: map[string]*pb.Package{}}
	if !c.omitPackages {
		for _, pkg := range request.Packages {
			response.Packages[pkg.Rel] = &pb.Package{Name: "prefetched"}
		}
	}
	return response, nil
}

func TestMergePackageMetadataOrsHasInternalDeclarations(t *testing.T) {
	for _, tc := range []struct {
		name string
		a, b bool
		want bool
	}{
		{"neither", false, false, false},
		{"left only", true, false, true},
		{"right only", false, true, true},
		{"both", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			merged := mergePackageMetadata(
				&pb.Package{Name: "example", HasInternalDeclarations: tc.a},
				&pb.Package{Name: "example", HasInternalDeclarations: tc.b},
			)
			if got := merged.GetHasInternalDeclarations(); got != tc.want {
				t.Errorf("GetHasInternalDeclarations() = %v, want %v", got, tc.want)
			}
		})
	}
}
