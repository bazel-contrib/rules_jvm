package maven

import (
	"fmt"
	"strings"
)

type coordinate struct {
	GroupID    string
	ArtifactID string
	Type       string
	Classifier string
	Version    string
}

func ParseCoordinate(s string) (*coordinate, error) {
	parts := strings.Split(s, ":")
	if len(parts) < 3 {
		return nil, fmt.Errorf("invalid Maven coordinate %q - needed at least 2 :s", s)
	}
	c := coordinate{
		GroupID:    parts[0],
		ArtifactID: parts[1],
		Version:    parts[len(parts)-1],
	}
	if len(parts) > 3 {
		c.Type = parts[2]
	}
	if len(parts) > 4 {
		c.Classifier = parts[3]
	}
	return &c, nil
}

// ArtifactString returns a value which can be passed to the `artifact()` macro to find a dependency.
func (c *coordinate) ArtifactString() string {
	parts := []string{
		c.GroupID,
		c.ArtifactID,
	}
	if c.Classifier != "" {
		parts = append(parts, c.Classifier)
	}
	return strings.Join(parts, ":")
}

// parseIndexKey parses a maven_index.json key: a versionless Maven coordinate in
// rules_jvm_external's asKey form, group:artifact[:extension[:classifier]]. Plain,
// packaging-qualified, and classifier-qualified keys are all handled here, so every
// index entry maps to a dependency label the same way via ArtifactString.
func parseIndexKey(key string) (*coordinate, error) {
	parts := strings.Split(key, ":")
	if len(parts) < 2 || len(parts) > 4 {
		return nil, fmt.Errorf("invalid maven_index.json key %q: expected group:artifact[:extension[:classifier]]", key)
	}
	c := &coordinate{
		GroupID:    parts[0],
		ArtifactID: parts[1],
	}
	if len(parts) >= 3 {
		c.Type = parts[2]
	}
	if len(parts) == 4 {
		c.Classifier = parts[3]
	}
	return c, nil
}

// parseExternalCoordinate parses a Gradle external dependency coordinate used in
// rules_jvm_external v4 lock files:
//
//	group:artifact:version[:classifier][@packaging]
//
// See https://github.com/bazel-contrib/rules_jvm_external/blob/master/private/rules/lock_file_records.bzl
func parseExternalCoordinate(s string) (*coordinate, error) {
	coordPart, packaging, hasPackaging := strings.Cut(s, "@")
	if hasPackaging && (packaging == "" || strings.ContainsAny(packaging, "@:")) {
		return nil, fmt.Errorf("invalid Gradle external coordinate %q: invalid packaging", s)
	}

	parts := strings.Split(coordPart, ":")
	if len(parts) < 3 || len(parts) > 4 {
		return nil, fmt.Errorf("invalid Gradle external coordinate %q: expected group:artifact:version[:classifier][@packaging]", s)
	}
	for _, p := range parts {
		if p == "" {
			return nil, fmt.Errorf("invalid Gradle external coordinate %q: empty component", s)
		}
	}

	c := &coordinate{
		GroupID:    parts[0],
		ArtifactID: parts[1],
		Version:    parts[2],
	}
	if len(parts) == 4 {
		c.Classifier = parts[3]
	}
	if hasPackaging {
		c.Type = packaging
	}
	return c, nil
}

// identityKey returns the versionless canonical identity key matching
// rules_jvm_external's to_key / Coordinates.asKey():
//
//	group:artifact[:packaging[:classifier]]
//
// where packaging and classifier are omitted when default ("jar" or empty).
func (c *coordinate) identityKey() string {
	packaging := c.Type
	if packaging == "" {
		packaging = "jar"
	}
	if c.Classifier != "" && c.Classifier != "jar" {
		return fmt.Sprintf("%s:%s:%s:%s", c.GroupID, c.ArtifactID, packaging, c.Classifier)
	}
	if packaging != "jar" {
		return fmt.Sprintf("%s:%s:%s", c.GroupID, c.ArtifactID, packaging)
	}
	return fmt.Sprintf("%s:%s", c.GroupID, c.ArtifactID)
}

// mavenCoordinate returns the coordinate in colon-separated Maven form accepted
// by ParseCoordinate:
//
//	group:artifact[:packaging[:classifier]]:version
func (c *coordinate) mavenCoordinate() string {
	return c.identityKey() + ":" + c.Version
}
