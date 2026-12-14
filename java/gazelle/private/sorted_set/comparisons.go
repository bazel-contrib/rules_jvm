package sorted_set

import (
	"path"

	"github.com/bazelbuild/bazel-gazelle/label"
)

// LabelLess is a comparison function for a SortedSet that holds label.Label instances.
func LabelLess(l, r label.Label) bool {
	// In UTF-8, / sorts before :
	// We want relative labels to come before absolute ones, so explicitly sort relative before absolute.
	if l.Relative {
		if r.Relative {
			return l.Name < r.Name
		}
		return true
	}
	if r.Relative {
		return false
	}
	// Labels in the same package share their rendered prefix. Account for
	// abbreviated package labels before comparing target names; fall back to
	// rendered comparison for root-package external repo labels because Gazelle
	// versions differ on whether @repo//:repo abbreviates to @repo.
	if l.Repo == r.Repo && l.Pkg == r.Pkg && !l.Canonical && !r.Canonical {
		if l.Pkg == "" && l.Repo != "" {
			return l.String() < r.String()
		}
		base := path.Base(l.Pkg)
		if l.Name == base {
			return r.Name != base
		}
		if r.Name == base {
			return false
		}
		return l.Name < r.Name
	}
	return l.String() < r.String()
}
