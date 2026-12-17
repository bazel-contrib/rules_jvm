package compilation

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// ResourceFactsInput records resource files and the source set that owns them.
// Directory and Files are relative to the repository root.
type ResourceFactsInput struct {
	Directory string
	SourceSet SourceSet
	Files     []string
}

// ResourceFacts is an immutable description of one resource directory.
type ResourceFacts struct {
	directory string
	sourceSet SourceSet
	files     []string
}

func NewResourceFacts(input ResourceFactsInput) (ResourceFacts, error) {
	if !input.SourceSet.valid() {
		return ResourceFacts{}, fmt.Errorf("compilation: invalid resource source set %q", input.SourceSet)
	}
	return ResourceFacts{
		directory: normaliseRel(input.Directory),
		sourceSet: input.SourceSet,
		files:     sortedUniqueStrings(input.Files),
	}, nil
}

// DiscoverResourceFacts walks directory (relative to repoRoot) and collects
// non-JVM-source resource files owned by directory's Bazel package. Nested
// directories with a BUILD or BUILD.bazel file are separate packages and are
// skipped. A missing directory returns (ResourceFacts{}, false, nil).
func DiscoverResourceFacts(repoRoot, directory string, sourceSet SourceSet) (ResourceFacts, bool, error) {
	if !sourceSet.valid() {
		return ResourceFacts{}, false, fmt.Errorf("compilation: invalid resource source set %q", sourceSet)
	}
	relDir := normaliseRel(directory)
	fullDir := filepath.Join(repoRoot, filepath.FromSlash(relDir))
	files, exists, err := collectOwnedResourceFiles(fullDir, relDir, true)
	if err != nil || !exists {
		return ResourceFacts{}, false, err
	}
	facts, err := NewResourceFacts(ResourceFactsInput{
		Directory: relDir,
		SourceSet: sourceSet,
		Files:     files,
	})
	if err != nil {
		return ResourceFacts{}, false, err
	}
	return facts, len(facts.files) > 0, nil
}

// HasOwnedResourceFiles reports whether directory (relative to repoRoot) owns
// at least one non-JVM-source resource file in its Bazel package, exiting as
// soon as the first owned file is found. A missing directory returns (false, nil).
func HasOwnedResourceFiles(repoRoot, directory string) (bool, error) {
	relDir := normaliseRel(directory)
	fullDir := filepath.Join(repoRoot, filepath.FromSlash(relDir))
	return hasOwnedResourceFiles(fullDir, true)
}

func hasOwnedResourceFiles(fullDir string, isRoot bool) (bool, error) {
	entries, exists, err := readResourceDir(fullDir)
	if err != nil || !exists {
		return false, err
	}

	if !isRoot {
		for _, entry := range entries {
			if isBuildFile(entry.Name()) {
				return false, nil
			}
		}
	}

	for _, entry := range entries {
		name := entry.Name()
		if isBuildFile(name) {
			continue
		}
		if entry.IsDir() {
			owned, err := hasOwnedResourceFiles(filepath.Join(fullDir, name), false)
			if err != nil || owned {
				return owned, err
			}
			continue
		}
		if !isJvmSourceFile(name) {
			return true, nil
		}
	}
	return false, nil
}

// DiscoverResourceFactsFromEntries builds ResourceFacts seeded from Gazelle's
// walked RegularFiles and Subdirs for directory, preserving gazelle:exclude,
// .bazelignore, and gazelle:follow rules on direct entries while recursing into
// subdirectories and stopping at nested BUILD/BUILD.bazel package boundaries.
func DiscoverResourceFactsFromEntries(repoRoot, directory string, sourceSet SourceSet, regularFiles, subdirs []string) (ResourceFacts, bool, error) {
	if !sourceSet.valid() {
		return ResourceFacts{}, false, fmt.Errorf("compilation: invalid resource source set %q", sourceSet)
	}
	relDir := normaliseRel(directory)
	fullDir := filepath.Join(repoRoot, filepath.FromSlash(relDir))
	var files []string
	for _, f := range regularFiles {
		base := filepath.Base(f)
		if isBuildFile(base) || isJvmSourceFile(base) {
			continue
		}
		entryRel := f
		if relDir != "" {
			entryRel = path.Join(relDir, f)
		}
		files = append(files, entryRel)
	}
	for _, subdir := range subdirs {
		if isBuildFile(subdir) {
			continue
		}
		entryRel := subdir
		if relDir != "" {
			entryRel = path.Join(relDir, subdir)
		}
		subFiles, _, err := collectOwnedResourceFiles(filepath.Join(fullDir, subdir), entryRel, false)
		if err != nil {
			return ResourceFacts{}, false, err
		}
		files = append(files, subFiles...)
	}
	facts, err := NewResourceFacts(ResourceFactsInput{
		Directory: relDir,
		SourceSet: sourceSet,
		Files:     files,
	})
	if err != nil {
		return ResourceFacts{}, false, err
	}
	return facts, len(facts.files) > 0, nil
}

func collectOwnedResourceFiles(fullDir, relDir string, isRoot bool) ([]string, bool, error) {
	entries, exists, err := readResourceDir(fullDir)
	if err != nil || !exists {
		return nil, false, err
	}

	if !isRoot {
		for _, entry := range entries {
			if isBuildFile(entry.Name()) {
				return nil, true, nil
			}
		}
	}

	var files []string
	for _, entry := range entries {
		name := entry.Name()
		if isBuildFile(name) {
			continue
		}
		entryRel := name
		if relDir != "" {
			entryRel = path.Join(relDir, name)
		}
		if entry.IsDir() {
			subFiles, _, err := collectOwnedResourceFiles(filepath.Join(fullDir, name), entryRel, false)
			if err != nil {
				return nil, false, err
			}
			files = append(files, subFiles...)
			continue
		}
		if !isJvmSourceFile(name) {
			files = append(files, entryRel)
		}
	}
	return files, true, nil
}

func readResourceDir(fullDir string) ([]os.DirEntry, bool, error) {
	entries, err := os.ReadDir(fullDir)
	if err == nil {
		return entries, true, nil
	}
	if !os.IsNotExist(err) {
		return nil, false, err
	}
	// On Windows, os.ReadDir on a regular file returns ERROR_PATH_NOT_FOUND,
	// which os.IsNotExist treats as a missing path. Verify with os.Stat so
	// non-directory paths still surface as read errors.
	info, statErr := os.Stat(fullDir)
	if os.IsNotExist(statErr) {
		return nil, false, nil
	}
	if statErr != nil {
		return nil, false, statErr
	}
	if !info.IsDir() {
		return nil, false, fmt.Errorf("compilation: %s is not a directory", fullDir)
	}
	return nil, false, err
}

func isBuildFile(name string) bool {
	return name == "BUILD" || name == "BUILD.bazel"
}

func isJvmSourceFile(name string) bool {
	ext := filepath.Ext(name)
	return ext == ".java" || ext == ".kt"
}

func (f ResourceFacts) Directory() string    { return f.directory }
func (f ResourceFacts) SourceSet() SourceSet { return f.sourceSet }
func (f ResourceFacts) Files() []string      { return clone(f.files) }

// PackageRelativeFiles returns Files relative to Directory.
func (f ResourceFacts) PackageRelativeFiles() []string {
	if f.directory == "" {
		return clone(f.files)
	}
	prefix := f.directory + "/"
	result := make([]string, len(f.files))
	for i, file := range f.files {
		result[i] = strings.TrimPrefix(file, prefix)
	}
	return result
}
