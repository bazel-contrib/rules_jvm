package gazelle

import (
	"fmt"
	"maps"
	"slices"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/javaconfig"
	"github.com/bazelbuild/bazel-gazelle/config"
	"github.com/bazelbuild/bazel-gazelle/rule"
)

type kindRole uint16

const (
	roleJvmLibrary kindRole = 1 << iota
	roleSourceLibrary
	roleExport
	roleKotlin
	roleProto
	roleTestSuite
)

type kindSpec struct {
	info  rule.KindInfo
	roles kindRole
}

type kindClassifier struct {
	kindMap  map[string]config.MappedKind
	aliasMap map[string]string
}

func classifierFor(c *config.Config) kindClassifier {
	if c == nil {
		return kindClassifier{}
	}
	return kindClassifier{kindMap: c.KindMap, aliasMap: c.AliasMap}
}

func (k kindClassifier) unalias(kind string) (string, error) {
	if len(k.aliasMap) == 0 {
		return kind, nil
	}
	for i := 0; i <= len(k.aliasMap); i++ {
		underlying, ok := k.aliasMap[kind]
		if !ok {
			return kind, nil
		}
		kind = underlying
	}
	return "", fmt.Errorf("alias_kind cycle containing %q", kind)
}

func (k kindClassifier) mappedName(kind string) (string, error) {
	if len(k.kindMap) == 0 {
		return kind, nil
	}
	for i := 0; i <= len(k.kindMap); i++ {
		mapped, ok := k.kindMap[kind]
		if !ok {
			return kind, nil
		}
		if mapped.KindName == kind {
			return kind, nil
		}
		kind = mapped.KindName
	}
	return "", fmt.Errorf("map_kind cycle containing %q", kind)
}

func (k kindClassifier) validate() error {
	if len(k.aliasMap) == 0 && len(k.kindMap) == 0 {
		return nil
	}
	for _, kind := range slices.Sorted(maps.Keys(k.aliasMap)) {
		if _, err := k.unalias(kind); err != nil {
			return err
		}
	}
	for _, kind := range slices.Sorted(maps.Keys(k.kindMap)) {
		if _, err := k.mappedName(kind); err != nil {
			return err
		}
	}
	return nil
}

func (k kindClassifier) matches(kind string, baseKinds ...string) bool {
	actual, err := k.unalias(kind)
	if err != nil {
		return false
	}
	for _, base := range baseKinds {
		if actual == base {
			return true
		}
		if len(k.kindMap) == 0 {
			continue
		}
		for i := 0; i <= len(k.kindMap); i++ {
			mapped, ok := k.kindMap[base]
			if !ok || mapped.KindName == base {
				break
			}
			base = mapped.KindName
			if actual == base {
				return true
			}
		}
	}
	return false
}

func (k kindClassifier) hasRole(kind string, role kindRole) bool {
	actual, err := k.unalias(kind)
	if err != nil {
		return false
	}
	if spec, ok := kindSpecs[actual]; ok {
		if spec.roles&role != 0 {
			return true
		}
	}
	if len(k.kindMap) == 0 {
		return false
	}
	for base, spec := range kindSpecs {
		if spec.roles&role != 0 && k.matches(actual, base) {
			return true
		}
	}
	return false
}

func (k kindClassifier) isTestRule(packageConfig *javaconfig.Config, kind string) bool {
	if packageConfig == nil {
		return false
	}
	actual, err := k.unalias(kind)
	if err != nil {
		return false
	}
	if packageConfig.IsTestRule(actual) {
		return true
	}
	if len(k.kindMap) == 0 {
		return false
	}
	if k.matches(actual, "java_junit5_test", "java_test", "java_test_suite") {
		return true
	}
	for base := range k.kindMap {
		if packageConfig.IsTestRule(base) && k.matches(actual, base) {
			return true
		}
	}
	return false
}
