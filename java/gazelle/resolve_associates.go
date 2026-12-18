package gazelle

import (
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/javaconfig"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/sorted_set"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	"github.com/bazelbuild/bazel-gazelle/config"
	"github.com/bazelbuild/bazel-gazelle/label"
	"github.com/bazelbuild/bazel-gazelle/resolve"
	"github.com/bazelbuild/bazel-gazelle/rule"
	bzl "github.com/bazelbuild/buildtools/build"
)

// A shared JVM package does not make neighbouring projects Kotlin friends.
func testProductionCandidates(configs javaconfig.Configs, testConfig *javaconfig.Config, matches []resolve.FindResult) []resolve.FindResult {
	if testConfig == nil || testConfig.SourcesetRoot() == "" {
		return matches
	}
	root := path.Clean(testConfig.SourcesetRoot())
	if sourceSet := path.Base(root); sourceSet != "test" && sourceSet != "testFixtures" {
		return nil
	}
	mainRoot := path.Join(path.Dir(root), "main")
	var owned []resolve.FindResult
	for _, match := range matches {
		if cfg := configs[match.Label.Pkg]; cfg != nil && cfg.SourcesetRoot() != "" && path.Clean(cfg.SourcesetRoot()) == mainRoot {
			owned = append(owned, match)
		}
	}
	return owned
}

// Source-set layout permits sibling friendship; a configured logical Kotlin
// module can explicitly authorize friendship across source-set roots.
func kotlinFriendSourcesetsMatch(configs javaconfig.Configs, pc *javaconfig.Config, fromPkg string, compiler label.Label) bool {
	if !isTestOrFixtureSourceSet(pc) {
		return true
	}
	if productionKotlinModulesMatch(pc, configs[compiler.Pkg], fromPkg, compiler.Pkg) {
		return true
	}
	return len(testProductionCandidates(configs, pc, []resolve.FindResult{{Label: compiler}})) == 1
}

func siblingMainSourceset(pc *javaconfig.Config) string {
	if !isTestOrFixtureSourceSet(pc) {
		return ""
	}
	return path.Join(path.Dir(path.Clean(pc.SourcesetRoot())), "main")
}

func crossPackageSiblingKotlinFriend(pc, main *javaconfig.Config) bool {
	root := siblingMainSourceset(pc)
	return root != "" && main != nil && path.Clean(main.SourcesetRoot()) == root &&
		(main.ModuleGranularity() == "scc" || main.KotlinModuleName() != "")
}

const wholeRuleKeepsAssociatesKey = "whole_rule_keeps_associates"

// Resolution needs the kept friends before the merge restores them.
func copyExistingAssociates(file *rule.File, generated *rule.Rule) {
	if file == nil || !ruleHasKotlinSources(generated) {
		return
	}
	for _, existing := range file.Rules {
		if existing.Name() != generated.Name() {
			continue
		}
		if existing.ShouldKeep() && existing.Attr("associates") != nil {
			generated.SetPrivateAttr(wholeRuleKeepsAssociatesKey, true)
		}
		for _, attr := range []string{"associates", "kotlin_associates"} {
			if existing.Attr(attr) != nil {
				generated.SetAttr(attr, existing.Attr(attr))
				*generated.AttrComments(attr) = *existing.AttrComments(attr)
			}
		}
		return
	}
}

// Automatic friends require one compiler established by a producer contract.
func (l *javaLang) kotlinAssociateLabel(lbl label.Label) (label.Label, bool) {
	jr := l.Resolver
	if jr.components == nil {
		return lbl, true
	}
	p, found := jr.components.Provider(lbl)
	if !found {
		return label.NoLabel, false
	}
	if p.DirectKotlinCompilation() {
		return lbl, true
	}
	var compilers []label.Label
	for _, member := range jr.components.Members(lbl) {
		if p, found := jr.components.Provider(member); found && p.DirectKotlinCompilation() {
			compilers = append(compilers, member)
		}
	}
	if len(compilers) != 1 {
		return label.NoLabel, false
	}
	compiler := compilers[0]
	compiler.Repo = lbl.Repo
	return compiler, true
}

func keptAttrStrings(r *rule.Rule, attr string) ([]string, bool) {
	if r.Attr(attr) == nil {
		return nil, false
	}
	attribute := &bzl.AssignExpr{Comments: *r.AttrComments(attr)}
	if rule.ShouldKeep(attribute) || rule.ShouldKeep(r.Attr(attr)) {
		return r.AttrStrings(attr), true
	}
	list, ok := r.Attr(attr).(*bzl.ListExpr)
	if !ok {
		return nil, false
	}
	var kept []string
	for _, entry := range list.List {
		if value, ok := entry.(*bzl.StringExpr); ok && rule.ShouldKeep(value) {
			kept = append(kept, value.Value)
		}
	}
	return kept, false
}

func keptKotlinAssociates(r *rule.Rule) ([]string, bool) {
	const attr = "associates"
	if r.Attr(attr) != nil && (r.ShouldKeep() || r.PrivateAttr(wholeRuleKeepsAssociatesKey) == true) {
		return r.AttrStrings(attr), true
	}
	return keptAttrStrings(r, attr)
}

func isTestOrFixtureSourceSet(pc *javaconfig.Config) bool {
	if pc == nil || pc.SourcesetRoot() == "" {
		return false
	}
	base := path.Base(path.Clean(pc.SourcesetRoot()))
	return base == "test" || base == "testFixtures"
}

func isTestOrFixtureRole(pc *javaconfig.Config, r *rule.Rule, isTestRule bool) bool {
	if isTestRule {
		return true
	}
	if isTestOrFixtureSourceSet(pc) {
		return true
	}
	if facts, ok := r.PrivateAttr(providerFactsKey).(generatedProviderFacts); ok {
		return facts.sourceSet == testSourceSet || facts.sourceSet == supportSourceSet
	}
	return false
}

type kotlinFriendPlanInput struct {
	config        *config.Config
	configs       javaconfig.Configs
	rule          *rule.Rule
	from          label.Label
	isTestRule    bool
	deps          []string
	packages      []types.PackageName
	packageLookup func(types.PackageName) []resolve.FindResult
	modules       map[label.Label]kotlinModuleInfo
}

type kotlinFriendPlan struct {
	associates               []string
	explicitKotlinAssociates []string
	plannedFriends           []label.Label
	inferredLabels           map[label.Label]struct{}
	supersededDeps           map[label.Label]struct{}
	keepAttribute            bool
	explicitModuleName       bool
	testOrFixture            bool
	multiModuleConflict      bool
}

// planKotlinAssociates is the single source of truth for Kotlin friend planning
// shared by computeKotlinModules and populateAssociatesAttr across main,
// testFixtures, and test targets.
func (jr *Resolver) planKotlinAssociates(input kotlinFriendPlanInput) kotlinFriendPlan {
	r := input.rule
	if !ruleHasKotlinSources(r) {
		return kotlinFriendPlan{}
	}
	c := input.config
	configs := input.configs
	from := input.from
	pc := configs[from.Pkg]
	kept, keepAttribute := keptKotlinAssociates(r)
	explicitKotlinAssociates := r.AttrStrings("kotlin_associates")
	explicitModuleName := r.AttrString("module_name") != "" && !generatedModuleName(r)
	testOrFixture := isTestOrFixtureRole(pc, r, input.isTestRule)

	plan := kotlinFriendPlan{
		explicitKotlinAssociates: explicitKotlinAssociates,
		keepAttribute:            keepAttribute,
		explicitModuleName:       explicitModuleName,
		testOrFixture:            testOrFixture,
		inferredLabels:           make(map[label.Label]struct{}),
		supersededDeps:           make(map[label.Label]struct{}),
	}

	pinnedModules := make(map[string]struct{})
	moduleIdentities := make(map[string]struct{})
	keptPreferences := make(map[label.Label]struct{})
	kotlinAssocSet := make(map[label.Label]struct{})
	associates := make(map[string]struct{})
	plannedFriends := make(map[label.Label]struct{})

	for _, raw := range explicitKotlinAssociates {
		parsed, err := label.Parse(raw)
		if err != nil {
			continue
		}
		norm := normalizeLabelPreference(parsed, c.RepoName, from)
		kotlinAssocSet[norm] = struct{}{}
		keptPreferences[norm] = struct{}{}
		plannedFriends[norm] = struct{}{}
		id := jr.effectiveKotlinModuleIdentityFrom(input.modules, configs, norm)
		pinnedModules[id] = struct{}{}
		moduleIdentities[id] = struct{}{}
	}
	for _, raw := range kept {
		parsed, err := label.Parse(raw)
		if err != nil {
			associates[raw] = struct{}{}
			continue
		}
		norm := normalizeLabelPreference(parsed, c.RepoName, from)
		if _, inKA := kotlinAssocSet[norm]; !inKA {
			associates[raw] = struct{}{}
		}
		keptPreferences[norm] = struct{}{}
		plannedFriends[norm] = struct{}{}
		id := jr.effectiveKotlinModuleIdentityFrom(input.modules, configs, norm)
		pinnedModules[id] = struct{}{}
		moduleIdentities[id] = struct{}{}
	}

	if explicitModuleName && len(kept) == 0 && !keepAttribute && len(explicitKotlinAssociates) == 0 {
		return plan
	}

	tryAddAssociate := func(cand label.Label, rawDep string) bool {
		assocLabel, supported := jr.lang.kotlinAssociateLabel(cand)
		if !supported {
			return false
		}
		normAssoc := normalizeLabelPreference(assocLabel, c.RepoName, from)
		if _, ok := input.modules[normAssoc]; ok {
			if _, err := effectiveKotlinModuleNameFrom(input.modules, normAssoc); err != nil {
				return false
			}
		}
		id := jr.effectiveKotlinModuleIdentityFrom(input.modules, configs, normAssoc)
		if len(pinnedModules) > 0 {
			if _, ok := pinnedModules[id]; !ok {
				return false
			}
		}
		if _, inKA := kotlinAssocSet[normAssoc]; !inKA {
			if _, alreadyKept := keptPreferences[normAssoc]; !alreadyKept {
				if assocLabel == cand && rawDep != "" {
					associates[rawDep] = struct{}{}
				} else {
					associates[simplifyLabel(c.RepoName, assocLabel, from).String()] = struct{}{}
				}
				plan.inferredLabels[simplifyLabel(c.RepoName, assocLabel, from)] = struct{}{}
			}
		}
		plannedFriends[normAssoc] = struct{}{}
		if assocLabel != cand {
			plan.supersededDeps[normalizeLabelPreference(cand, c.RepoName, from)] = struct{}{}
		}
		moduleIdentities[id] = struct{}{}
		return true
	}

	sameRepo := func(repo string) bool {
		return repo == from.Repo || (repo == "" && from.Repo == c.RepoName) || (from.Repo == "" && repo == c.RepoName)
	}

	if !keepAttribute {
		// Same-module production dependencies (scc, explicit kotlin_module_name, or module-granularity support).
		depFriendsAdded := false
		if pc != nil && (pc.ModuleGranularity() == "scc" || pc.KotlinModuleName() != "" || (testOrFixture && pc.ModuleGranularity() == "module")) {
			expectedModule := pc.KotlinModuleName()
			for _, dep := range input.deps {
				parsed, err := label.Parse(dep)
				if err != nil {
					continue
				}
				abs := parsed.Abs(from.Repo, from.Pkg)
				keyLbl := label.New("", abs.Pkg, abs.Name)
				if sameRepo(abs.Repo) &&
					jr.lang.kotlinLibraries[keyLbl.String()] && jr.isProductionProvider(keyLbl) &&
					productionKotlinModulesMatch(pc, configs[abs.Pkg], from.Pkg, abs.Pkg) {
					if inner, supported := jr.lang.kotlinAssociateLabel(abs); supported {
						normInner := normalizeLabelPreference(inner, c.RepoName, from)
						if _, ok := input.modules[normInner]; ok {
							eff, err := effectiveKotlinModuleNameFrom(input.modules, normInner)
							if err != nil {
								continue
							}
							if expectedModule == "" {
								expectedModule = eff
							} else if eff != "" && eff != expectedModule {
								continue
							}
						}
					}
					if tryAddAssociate(abs, dep) {
						depFriendsAdded = true
					}
				}
			}
		}

		// Test and testFixtures friendship with sibling main KotlinModules.
		if testOrFixture && !depFriendsAdded {
			if isTestOrFixtureSourceSet(pc) {
				for _, dep := range input.deps {
					parsed, err := label.Parse(dep)
					if err != nil {
						continue
					}
					abs := parsed.Abs(from.Repo, from.Pkg)
					if abs == from.Abs(from.Repo, from.Pkg) || (abs.Repo != "" && abs.Repo != c.RepoName) {
						continue
					}
					if !crossPackageSiblingKotlinFriend(pc, configs[abs.Pkg]) {
						continue
					}
					keyLbl := label.New("", abs.Pkg, abs.Name)
					if jr.lang.kotlinLibraries[keyLbl.String()] && jr.isProductionProvider(keyLbl) {
						tryAddAssociate(abs, dep)
					}
				}
			}

			if input.packageLookup != nil && len(input.packages) > 0 {
				resolvedDependencies := collectLabelPreferences(input.deps, c.RepoName, from)
				for _, pkg := range input.packages {
					matches := testProductionCandidates(configs, pc, input.packageLookup(pkg))
					var mainLabel label.Label
					if len(matches) == 1 {
						mainLabel = matches[0].Label
					} else {
						candidates := make([]label.Label, 0, len(matches))
						for _, match := range matches {
							candidates = append(candidates, match.Label)
						}
						mainLabel = preferredExistingClassCandidate(candidates, keptPreferences, c.RepoName, from)
						if mainLabel == label.NoLabel {
							mainLabel = preferredExistingClassCandidate(candidates, resolvedDependencies, c.RepoName, from)
						}
					}
					if mainLabel == label.NoLabel {
						continue
					}
					mainLabel = mainLabel.Abs(from.Repo, from.Pkg)
					if mainLabel == from.Abs(from.Repo, from.Pkg) || (mainLabel.Repo != "" && mainLabel.Repo != c.RepoName) {
						continue
					}
					if !jr.lang.kotlinLibraries[label.New("", mainLabel.Pkg, mainLabel.Name).String()] {
						continue
					}
					tryAddAssociate(mainLabel, "")
				}
			}
		}
	}

	if len(moduleIdentities) > 1 && !keepAttribute && len(pinnedModules) == 0 {
		plan.multiModuleConflict = true
		return plan
	}

	plan.associates = slices.Sorted(maps.Keys(associates))
	plan.plannedFriends = slices.SortedFunc(maps.Keys(plannedFriends), func(a, b label.Label) int {
		return strings.Compare(a.String(), b.String())
	})
	return plan
}

// populateAssociatesAttr unifies associates, kotlin_associates, and module_name
// resolution in a single KotlinModule-driven pass across main, testFixtures, and test.
func (jr *Resolver) populateAssociatesAttr(c *config.Config, ix *resolve.RuleIndex, resolveInput types.ResolveInput, r *rule.Rule, isTestRule bool, from label.Label) {
	if !ruleHasKotlinSources(r) {
		return
	}
	configs := c.Exts[languageName].(javaconfig.Configs)
	pc := configs[from.Pkg]
	var packages []types.PackageName
	if resolveInput.PackageNames != nil {
		packages = resolveInput.PackageNames.SortedSlice()
	}
	var packageLookup func(types.PackageName) []resolve.FindResult
	if ix != nil {
		packageLookup = func(pkg types.PackageName) []resolve.FindResult {
			mainSpec := resolve.ImportSpec{Lang: languageName, Imp: types.NewResolvableJavaPackage(pkg, false, false).String()}
			return ix.FindRulesByImportWithConfig(c, mainSpec, languageName)
		}
	}
	plan := jr.planKotlinAssociates(kotlinFriendPlanInput{
		config:        c,
		configs:       configs,
		rule:          r,
		from:          from,
		isTestRule:    isTestRule,
		deps:          r.AttrStrings("deps"),
		packages:      packages,
		packageLookup: packageLookup,
		modules:       jr.kotlinModules,
	})
	r.DelAttr("associates")

	if plan.explicitModuleName && len(plan.associates) == 0 && !plan.keepAttribute && len(plan.explicitKotlinAssociates) == 0 {
		return
	}

	if plan.multiModuleConflict {
		// A Kotlin target may only associate one logical module. Keep every candidate
		// as an ordinary dependency instead of emitting an analysis-invalid friend list.
		deps := sorted_set.NewSortedSetFn([]label.Label{}, sorted_set.LabelLess)
		for _, raw := range r.AttrStrings("deps") {
			parsed, err := label.Parse(raw)
			if err != nil {
				jr.lang.logger.Error().Err(err).Str("value", raw).Stringer("from", from).Msg("error converting Kotlin deps to label")
				jr.lang.hasHadErrors = true
				return
			}
			deps.Add(simplifyLabel(c.RepoName, normalizeLabelPreference(parsed, c.RepoName, from), from))
		}
		for lbl := range plan.inferredLabels {
			deps.Add(lbl)
		}
		setManagedLabelAttr(r, "deps", deps)
		r.DelAttr("associates")
		return
	}

	if len(plan.associates) > 0 || len(plan.explicitKotlinAssociates) > 0 {
		if len(plan.associates) > 0 {
			replaceStringListAttr(r, "associates", plan.associates)
		}
		r.DelAttr("module_name")
		excludeDeps(c, r, from, plan.supersededDeps)
		return
	}

	// No associates or kotlin_associates: emit generated module_name when required.
	if !plan.explicitModuleName && !plan.testOrFixture && r.AttrString("module_name") == "" {
		moduleName, emit := jr.shouldEmitModuleName(normalizeLabelPreference(from, c.RepoName, from))
		if !emit && jr.kotlinModules == nil && pc != nil && (pc.ModuleGranularity() == "scc" || pc.KotlinModuleName() != "") {
			moduleName = pc.KotlinModuleName()
			if moduleName == "" {
				moduleName = strings.ReplaceAll(from.Pkg, "/", "_")
			}
			emit = true
		}
		if emit && moduleName != "" {
			r.SetAttr("module_name", moduleName)
			r.Attr("module_name").Comment().Suffix = []bzl.Comment{{Token: generatedModuleNameComment}}
		}
	}
}

// Associates already supply the compile and runtime dependency. Compare labels
// after resolution so every source of generated dependencies follows this rule.
func excludeKotlinAssociatesFromDeps(c *config.Config, r *rule.Rule, from label.Label) {
	excluded := collectExistingLabelPreferences(r, "associates", c.RepoName, from)
	for lbl := range collectExistingLabelPreferences(r, "kotlin_associates", c.RepoName, from) {
		excluded[lbl] = struct{}{}
	}
	excludeDeps(c, r, from, excluded)
}

func setGeneratedModuleName(generated *rule.Rule, file *rule.File, moduleName string) {
	if file != nil {
		for _, existing := range file.Rules {
			if existing.Name() != generated.Name() || existing.Attr("module_name") == nil || !generatedModuleName(existing) {
				continue
			}
			comments := existing.AttrComments("module_name")
			comments.Suffix = slices.DeleteFunc(comments.Suffix, func(c bzl.Comment) bool {
				return c.Token == generatedModuleNameComment
			})
		}
	}
	generated.SetAttr("module_name", moduleName)
	generated.Attr("module_name").Comment().Suffix = []bzl.Comment{{Token: generatedModuleNameComment}}
}

func productionKotlinModulesMatch(fromConfig, dependencyConfig *javaconfig.Config, fromPkg, dependencyPkg string) bool {
	if fromConfig.KotlinModuleName() != "" {
		return dependencyConfig != nil && dependencyConfig.KotlinModuleName() == fromConfig.KotlinModuleName()
	}
	return (fromConfig.ModuleGranularity() == "scc" || fromConfig.ModuleGranularity() == "module") && fromPkg == dependencyPkg
}

func effectiveKotlinModuleNameFrom(modules map[label.Label]kotlinModuleInfo, lbl label.Label) (string, error) {
	if info, ok := modules[lbl]; ok {
		return info.effectiveModuleName, info.conflict
	}
	return defaultKotlinModuleName(lbl), nil
}

func (jr *Resolver) effectiveKotlinModuleIdentity(configs javaconfig.Configs, target label.Label) string {
	return jr.effectiveKotlinModuleIdentityFrom(jr.kotlinModules, configs, target)
}

func (jr *Resolver) effectiveKotlinModuleIdentityFrom(modules map[label.Label]kotlinModuleInfo, configs javaconfig.Configs, target label.Label) string {
	lookup := target
	if _, ok := modules[lookup]; !ok && jr.components != nil {
		if boundary, ok := jr.components.BoundaryForMember(lookup); ok {
			if _, exists := modules[boundary]; exists {
				lookup = boundary
			}
		}
	}
	if _, ok := modules[lookup]; ok {
		if eff, err := effectiveKotlinModuleNameFrom(modules, lookup); err == nil && eff != "" {
			return "effective:" + eff
		}
	}
	return kotlinModuleIdentity(configs, target)
}

// kotlinModuleIdentity is deliberately conservative when no explicit logical
// module has been configured. SCC targets in one Bazel package share the module
// name populated above. Other generated Kotlin libraries use rules_kotlin's
// label-derived default and are therefore distinct modules.
func kotlinModuleIdentity(configs javaconfig.Configs, target label.Label) string {
	if pc := configs[target.Pkg]; pc != nil {
		if name := pc.KotlinModuleName(); name != "" {
			return "configured:" + name
		}
		if pc.ModuleGranularity() == "scc" {
			return "scc:" + target.Pkg
		}
	}
	return "target:" + target.String()
}

// The marker distinguishes managed compiler inputs across generation runs.
const generatedModuleNameComment = "# gazelle:generated module_name"

func generatedModuleName(r *rule.Rule) bool {
	for _, comments := range []*bzl.Comments{r.AttrComments("module_name"), r.Attr("module_name").Comment()} {
		for _, comment := range comments.Suffix {
			if comment.Token == generatedModuleNameComment {
				return true
			}
		}
	}
	return false
}

func copyExistingModuleName(file *rule.File, generated *rule.Rule, pc *javaconfig.Config) {
	if file == nil {
		return
	}
	for _, existing := range file.Rules {
		if existing.Name() != generated.Name() || existing.Attr("module_name") == nil {
			continue
		}
		attribute := &bzl.AssignExpr{Comments: *existing.AttrComments("module_name")}
		kept := existing.ShouldKeep() || rule.ShouldKeep(attribute) || rule.ShouldKeep(existing.Attr("module_name"))
		// Recognise the legacy SCC default; custom unmarked names remain explicit.
		legacyDefault := pc.ModuleGranularity() == "scc" && existing.AttrString("module_name") == strings.ReplaceAll(file.Pkg, "/", "_")
		if !kept && (generatedModuleName(existing) || legacyDefault) {
			return
		}
		generated.SetAttr("module_name", existing.Attr("module_name"))
		*generated.AttrComments("module_name") = *existing.AttrComments("module_name")
		return
	}
}
