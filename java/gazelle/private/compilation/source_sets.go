package compilation

import (
	"fmt"
	"sort"
	"strings"
)

// SourceSet is a caller-chosen identity, independent of directory layout and
// rule attributes such as testonly.
// Names must be nonempty, without surrounding whitespace or the unit ID separator ':'.
type SourceSet string

func (s SourceSet) valid() bool {
	return s != "" && strings.TrimSpace(string(s)) == string(s) && !strings.Contains(string(s), ":")
}

// SourceSetInput declares the other source sets directly visible to this set.
// Dependencies are not transitive; sources within the same set are always visible.
type SourceSetInput struct {
	Name         SourceSet
	Dependencies []SourceSet
}

func planSourceSets(inputs []SourceSetInput) ([]SourceSetPlan, error) {
	var sets []SourceSetPlan
	for _, input := range inputs {
		if !input.Name.valid() {
			return nil, fmt.Errorf("compilation: invalid source set name %q", input.Name)
		}
		dependencies := clone(input.Dependencies)
		sort.Slice(dependencies, func(i, j int) bool { return dependencies[i] < dependencies[j] })
		dependencies = compact(dependencies, func(left, right SourceSet) bool { return left == right })
		sets = append(sets, SourceSetPlan{name: input.Name, dependencies: dependencies})
	}
	sort.Slice(sets, func(i, j int) bool { return sets[i].name < sets[j].name })
	byName := make(map[SourceSet]int, len(sets))
	for i, set := range sets {
		if _, exists := byName[set.name]; exists {
			return nil, fmt.Errorf("compilation: duplicate source set %q", set.name)
		}
		byName[set.name] = i
	}
	for _, set := range sets {
		for _, dependency := range set.dependencies {
			if _, exists := byName[dependency]; !exists {
				return nil, fmt.Errorf("compilation: source set %q depends on undeclared source set %q", set.name, dependency)
			}
		}
	}

	// Source-set cycles cannot be collapsed without losing their separate identity.
	visiting, visited := make(map[SourceSet]bool), make(map[SourceSet]bool)
	var visit func(SourceSet) error
	visit = func(name SourceSet) error {
		if visiting[name] {
			return fmt.Errorf("compilation: source set dependency cycle at %q", name)
		}
		if visited[name] {
			return nil
		}
		visiting[name] = true
		for _, dependency := range sets[byName[name]].dependencies {
			if err := visit(dependency); err != nil {
				return err
			}
		}
		visiting[name] = false
		visited[name] = true
		return nil
	}
	for _, set := range sets {
		if err := visit(set.name); err != nil {
			return nil, err
		}
	}
	return sets, nil
}
