package proto

import (
	"os"
	"strings"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/sorted_set"
	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	gazelleproto "github.com/bazelbuild/bazel-gazelle/language/proto"
)

// JavaLayout describes the proto options and top-level declarations that
// determine which Java classes protoc generates for a .proto file.
type JavaLayout struct {
	MultipleFiles    bool
	GenericServices  bool
	TopLevelMessages []string
	TopLevelEnums    []string
}

// RuleNames returns the Java companion rule names for a proto_library rule.
func RuleNames(protoRuleName string) (jplName, jglName, jlName string) {
	base := strings.TrimSuffix(protoRuleName, "_proto")
	return base + "_java_proto", base + "_java_grpc", base + "_java_library"
}

// GeneratedClasses returns the Java classes generated for a proto file.
func GeneratedClasses(
	fileInfo gazelleproto.FileInfo,
	layout JavaLayout,
	packageName types.PackageName,
) *sorted_set.SortedSet[types.ClassName] {
	classes := sorted_set.NewSortedSetFn([]types.ClassName{}, types.ClassNameLess)
	outerClassName := OuterClassName(fileInfo)
	if outerClassName != "" {
		classes.Add(types.NewClassName(packageName, outerClassName))
	}
	for _, service := range fileInfo.Services {
		classes.Add(types.NewClassName(packageName, service+"Grpc"))
		if !layout.GenericServices {
			continue
		}
		if layout.MultipleFiles {
			classes.Add(types.NewClassName(packageName, service))
			continue
		}
		if outerClassName == "" {
			continue
		}
		nestedServiceName := outerClassName + "." + service
		if packageName.Name != "" {
			nestedServiceName = packageName.Name + "." + nestedServiceName
		}
		nestedService, err := types.ParseClassNameInPackage(nestedServiceName, packageName)
		if err == nil {
			classes.Add(*nestedService)
		}
	}
	if !layout.MultipleFiles {
		return classes
	}
	for _, message := range layout.TopLevelMessages {
		classes.Add(types.NewClassName(packageName, message))
		classes.Add(types.NewClassName(packageName, message+"OrBuilder"))
	}
	for _, enum := range layout.TopLevelEnums {
		classes.Add(types.NewClassName(packageName, enum))
	}
	return classes
}

// InspectJavaLayout reads fileInfo.Path and parses its Java layout.
func InspectJavaLayout(fileInfo gazelleproto.FileInfo) JavaLayout {
	content, err := os.ReadFile(fileInfo.Path)
	if err != nil {
		return JavaLayout{}
	}
	return ParseJavaLayout(content)
}

// ParseJavaLayout extracts Java-relevant options and top-level messages and
// enums from proto source bytes.
func ParseJavaLayout(content []byte) JavaLayout {
	tokens := tokenizeProto(content)
	layout := JavaLayout{}
	depth := 0
	for i, token := range tokens {
		switch token {
		case "{":
			depth++
		case "}":
			if depth > 0 {
				depth--
			}
		default:
			if depth != 0 {
				continue
			}
			if token == "option" && i+4 < len(tokens) &&
				tokens[i+2] == "=" && tokens[i+4] == ";" {
				enabled := tokens[i+3] == "true"
				switch tokens[i+1] {
				case "java_multiple_files":
					layout.MultipleFiles = enabled
				case "java_generic_services":
					layout.GenericServices = enabled
				}
				continue
			}
			if i+1 >= len(tokens) {
				continue
			}
			switch token {
			case "message":
				layout.TopLevelMessages = append(layout.TopLevelMessages, tokens[i+1])
			case "enum":
				layout.TopLevelEnums = append(layout.TopLevelEnums, tokens[i+1])
			}
		}
	}
	return layout
}

func tokenizeProto(content []byte) []string {
	var tokens []string
	for i := 0; i < len(content); {
		switch {
		case content[i] == '/' && i+1 < len(content) && content[i+1] == '/':
			i += 2
			for i < len(content) && content[i] != '\n' {
				i++
			}
		case content[i] == '/' && i+1 < len(content) && content[i+1] == '*':
			i += 2
			for i+1 < len(content) && !(content[i] == '*' && content[i+1] == '/') {
				i++
			}
			if i+1 < len(content) {
				i += 2
			}
		case content[i] == '"' || content[i] == '\'':
			quote := content[i]
			i++
			for i < len(content) {
				if content[i] == '\\' {
					i += 2
					continue
				}
				if content[i] == quote {
					i++
					break
				}
				i++
			}
		case isProtoIdentifierStart(content[i]):
			start := i
			i++
			for i < len(content) && isProtoIdentifierPart(content[i]) {
				i++
			}
			tokens = append(tokens, string(content[start:i]))
		case content[i] == '{' || content[i] == '}' || content[i] == '=' || content[i] == ';':
			tokens = append(tokens, string(content[i]))
			i++
		default:
			i++
		}
	}
	return tokens
}

func isProtoIdentifierStart(value byte) bool {
	return value == '_' || value >= 'A' && value <= 'Z' || value >= 'a' && value <= 'z'
}

func isProtoIdentifierPart(value byte) bool {
	return isProtoIdentifierStart(value) || value >= '0' && value <= '9'
}

// OuterClassName returns the outer class name for a proto file.
// This is either explicitly set via java_outer_classname option, or derived from the file name.
func OuterClassName(fileInfo gazelleproto.FileInfo) string {
	// Check for explicit java_outer_classname option
	for _, opt := range fileInfo.Options {
		if opt.Key == "java_outer_classname" {
			return opt.Value
		}
	}
	// Default: derive from file name (e.g., "http.proto" -> "Http")
	name := fileInfo.Name
	if idx := strings.LastIndex(name, "/"); idx >= 0 {
		name = name[idx+1:]
	}
	name = strings.TrimSuffix(name, ".proto")
	if name == "" {
		return ""
	}
	// Convert to PascalCase (capitalize first letter, handle underscores).
	outerClassName := snakeToPascalCase(name)

	// Protoc's legacy Java outer-class naming appends "OuterClass" when the
	// filename-derived name conflicts with any message, enum, or service in the
	// file. Gazelle's proto metadata also includes nested declarations, matching
	// protoc's recursive message collision check.
	for _, names := range [][]string{fileInfo.Messages, fileInfo.Enums, fileInfo.Services} {
		for _, declaredName := range names {
			if declaredName == outerClassName {
				return outerClassName + "OuterClass"
			}
		}
	}

	return outerClassName
}

// snakeToPascalCase converts a proto filename stem to the Java outer-class
// spelling used by protoc.
func snakeToPascalCase(s string) string {
	var result strings.Builder
	capitalizeNext := true
	for _, char := range s {
		switch {
		case char >= 'a' && char <= 'z':
			if capitalizeNext {
				char -= 'a' - 'A'
			}
			result.WriteRune(char)
			capitalizeNext = false
		case char >= 'A' && char <= 'Z':
			result.WriteRune(char)
			capitalizeNext = false
		case char >= '0' && char <= '9':
			result.WriteRune(char)
			capitalizeNext = true
		default:
			capitalizeNext = true
		}
	}
	return result.String()
}
