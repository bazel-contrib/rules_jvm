package gazelle

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/compilation"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/javaparser"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/provider"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/bazelbuild/bazel-gazelle/config"
	"github.com/bazelbuild/bazel-gazelle/label"
	"github.com/bazelbuild/bazel-gazelle/rule"
)

const providerFactsKey = "_java_provider_facts"
const providerImportsKey = "_java_provider_imports"

// Generation chooses semantic kind and source-set membership before map_kind.
// Imports supplies retained attributes after Gazelle has merged the rule.
type generatedProviderFacts struct {
	kind        string
	sourceSet   compilation.SourceSet
	component   provider.ComponentID
	publicAPI   []types.ClassName
	plannedDeps []string
	sources     []compilation.SourceFacts
}

type providerRule struct {
	imports     *types.ResolveInput
	preferences map[string]map[label.Label]struct{}
	rule        *rule.Rule
	config      *config.Config
	facts       generatedProviderFacts
	file        *rule.File
}

func semanticKind(c *config.Config, r *rule.Rule) string {
	if facts, ok := r.PrivateAttr(providerFactsKey).(generatedProviderFacts); ok {
		return facts.kind
	}
	kinds := classifierFor(c)
	if actual, err := kinds.unalias(r.Kind()); err == nil {
		if _, native := kindSpecs[actual]; native {
			return actual
		}
	}
	var matches []string
	for kind := range kindSpecs {
		if kinds.matches(r.Kind(), kind) {
			matches = append(matches, kind)
		}
	}
	if len(matches) == 1 {
		return matches[0]
	}
	return r.Kind()
}

func (jr *Resolver) extractRuleFacts(c *config.Config, r *rule.Rule, f *rule.File) generatedProviderFacts {
	facts, generated := r.PrivateAttr(providerFactsKey).(generatedProviderFacts)
	if !generated {
		facts.kind = semanticKind(c, r)
		facts.sourceSet = productionSourceSet
		if ruleIsTestOnly(r) {
			facts.sourceSet = supportSourceSet
		}
		if pc := configFor(c, f.Pkg); pc != nil && isTestRuleKind(c, pc, r.Kind()) {
			facts.sourceSet = testSourceSet
		}
	}
	if ruleIsTestOnly(r) && facts.sourceSet == productionSourceSet {
		facts.sourceSet = supportSourceSet
	}
	facts.sources = jr.finalSourceFacts(c, r, f.Pkg, facts)
	return facts
}

func (jr *Resolver) recordProviderRule(c *config.Config, r *rule.Rule, f *rule.File) {
	if jr.providerRules == nil {
		jr.providerRules = make(map[label.Label]providerRule)
	}
	facts := jr.extractRuleFacts(c, r, f)
	record := providerRule{rule: r, config: c, facts: facts, file: f, preferences: make(map[string]map[label.Label]struct{})}
	for _, attr := range []string{"deps", "exports"} {
		record.preferences[attr] = collectExistingLabelPreferences(r, attr, c.RepoName, label.New("", f.Pkg, r.Name()))
	}
	if input, found := r.PrivateAttr(providerImportsKey).(types.ResolveInput); found {
		record.imports = &input
	}
	jr.providerRules[label.New("", f.Pkg, r.Name())] = record
}

func (jr *Resolver) finalSourceFacts(c *config.Config, r *rule.Rule, pkg string, generated generatedProviderFacts) []compilation.SourceFacts {
	files := make(map[string]bool)
	for _, src := range r.AttrStrings("srcs") {
		parsed, err := label.Parse(src)
		if err != nil || (parsed.Repo != "" && parsed.Repo != c.RepoName) {
			continue
		}
		if strings.HasSuffix(parsed.Name, ".java") || strings.HasSuffix(parsed.Name, ".kt") {
			parsed = parsed.Abs("", pkg)
			files[path.Join(parsed.Pkg, parsed.Name)] = true
		}
	}
	var result []compilation.SourceFacts
	available := slices.Clone(generated.sources)
	seenDirectories := make(map[string]bool)
	for src := range files {
		directory := path.Dir(src)
		if !seenDirectories[directory] {
			seenDirectories[directory] = true
			if facts, found := jr.lang.sourceFacts[directory]; found {
				available = append(available, facts)
			}
		}
	}
	for _, facts := range available {
		sources := facts.Files()
		if len(sources) == 0 {
			continue
		}
		complete := true
		for _, src := range sources {
			if !files[src] {
				complete = false
				break
			}
		}
		if !complete {
			continue
		}
		result = append(result, facts)
		for _, src := range sources {
			delete(files, src)
		}
	}
	pc := configFor(c, pkg)
	if jr.lang.parser == nil || (pc != nil && !pc.ExtensionEnabled()) {
		return result
	}
	byDirectory := make(map[string][]string)
	for src := range files {
		if _, err := os.Stat(filepath.Join(c.RepoRoot, src)); os.IsNotExist(err) {
			continue
		}
		byDirectory[path.Dir(src)] = append(byDirectory[path.Dir(src)], path.Base(src))
	}
	directories := make([]string, 0, len(byDirectory))
	for directory := range byDirectory {
		directories = append(directories, directory)
	}
	slices.Sort(directories)
	for _, directory := range directories {
		sources := byDirectory[directory]
		slices.Sort(sources)
		parsed, err := jr.lang.parser.ParsePackage(context.Background(), &javaparser.ParsePackageRequest{Rel: directory, Files: sources})
		if err != nil {
			jr.lang.logger.Error().Err(err).Msg("could not parse retained JVM sources")
			jr.lang.hasHadErrors = true
			jr.providersFailed = true
			continue
		}
		facts, err := javaparser.SourceFactsFromPackage(directory, generated.sourceSet, parsed)
		if err != nil {
			jr.lang.logger.Error().Err(err).Msg("could not record retained JVM source facts")
			jr.lang.hasHadErrors = true
			jr.providersFailed = true
			continue
		}
		result = append(result, facts)
	}
	return result
}
