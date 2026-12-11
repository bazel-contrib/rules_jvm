package proto

import (
	"testing"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/types"
	gazelleproto "github.com/bazelbuild/bazel-gazelle/language/proto"
	"github.com/google/go-cmp/cmp"
)

func TestRuleNames(t *testing.T) {
	for name, tc := range map[string]struct {
		protoRuleName string
		wantJPL       string
		wantJGL       string
		wantJL        string
	}{
		"with_proto_suffix": {
			protoRuleName: "foo_proto",
			wantJPL:       "foo_java_proto",
			wantJGL:       "foo_java_grpc",
			wantJL:        "foo_java_library",
		},
		"without_proto_suffix": {
			protoRuleName: "foo",
			wantJPL:       "foo_java_proto",
			wantJGL:       "foo_java_grpc",
			wantJL:        "foo_java_library",
		},
	} {
		t.Run(name, func(t *testing.T) {
			jpl, jgl, jl := RuleNames(tc.protoRuleName)
			if jpl != tc.wantJPL || jgl != tc.wantJGL || jl != tc.wantJL {
				t.Fatalf("RuleNames(%q) = (%q, %q, %q), want (%q, %q, %q)",
					tc.protoRuleName, jpl, jgl, jl, tc.wantJPL, tc.wantJGL, tc.wantJL)
			}
		})
	}
}

func TestSnakeToPascalCase(t *testing.T) {
	for name, tc := range map[string]struct {
		input string
		want  string
	}{
		"empty":               {input: "", want: ""},
		"single_char":         {input: "a", want: "A"},
		"already_pascal":      {input: "Http", want: "Http"},
		"simple":              {input: "http", want: "Http"},
		"snake_case":          {input: "sawmill_raw_http_request", want: "SawmillRawHttpRequest"},
		"letter_after_digits": {input: "x2y_10mode", want: "X2Y10Mode"},
		"digit_word_suffix":   {input: "sample_3mode", want: "Sample3Mode"},
		"existing_capitals":   {input: "already_HTTP", want: "AlreadyHTTP"},
		"other_separators":    {input: "dash-dot.name", want: "DashDotName"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := snakeToPascalCase(tc.input); got != tc.want {
				t.Fatalf("snakeToPascalCase(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestOuterClassName(t *testing.T) {
	for name, tc := range map[string]struct {
		fileInfo gazelleproto.FileInfo
		want     string
	}{
		"simple_file_name": {
			fileInfo: gazelleproto.FileInfo{Name: "http.proto"},
			want:     "Http",
		},
		"snake_case_file_name": {
			fileInfo: gazelleproto.FileInfo{Name: "sawmill_raw_http_request.proto"},
			want:     "SawmillRawHttpRequest",
		},
		"digit_file_name": {
			fileInfo: gazelleproto.FileInfo{Name: "x2y_10mode.proto"},
			want:     "X2Y10Mode",
		},
		"file_with_path": {
			fileInfo: gazelleproto.FileInfo{Name: "example/logging/http.proto"},
			want:     "Http",
		},
		"explicit_outer_classname": {
			fileInfo: gazelleproto.FileInfo{
				Name:    "http.proto",
				Options: []gazelleproto.Option{{Key: "java_outer_classname", Value: "HttpProtos"}},
			},
			want: "HttpProtos",
		},
		"explicit_outer_classname_overrides_filename": {
			fileInfo: gazelleproto.FileInfo{
				Name:    "some_other_name.proto",
				Options: []gazelleproto.Option{{Key: "java_outer_classname", Value: "CustomName"}},
			},
			want: "CustomName",
		},
		"conflicts_with_message": {
			fileInfo: gazelleproto.FileInfo{Name: "order.proto", Messages: []string{"Order"}},
			want:     "OrderOuterClass",
		},
		"conflicts_with_enum": {
			fileInfo: gazelleproto.FileInfo{Name: "status.proto", Enums: []string{"Status"}},
			want:     "StatusOuterClass",
		},
		"conflicts_with_service": {
			fileInfo: gazelleproto.FileInfo{Name: "sample_lookup_service.proto", Services: []string{"SampleLookupService"}},
			want:     "SampleLookupServiceOuterClass",
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got := OuterClassName(tc.fileInfo); got != tc.want {
				t.Fatalf("OuterClassName() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseJavaLayout(t *testing.T) {
	content := []byte(`
		syntax = "proto2";
		option java_multiple_files = true;
		option java_generic_services = true;
		// message LineCommentedOut {}
		/*
		 * message BlockCommentedOut {}
		 * option java_multiple_files = false;
		 */
		option custom_str = "message \"Quoted\" { enum NotAnEnum {} }";
		option custom_single = 'message \'SingleQuoted\' {}';
		message TopLevel {
			message NestedMessage {}
			enum NestedEnum { UNKNOWN = 0; }
		}
		enum TopLevelEnum { UNKNOWN = 0; }
		service TopLevelService {}
	`)

	got := ParseJavaLayout(content)
	want := JavaLayout{
		MultipleFiles:    true,
		GenericServices:  true,
		TopLevelMessages: []string{"TopLevel"},
		TopLevelEnums:    []string{"TopLevelEnum"},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("ParseJavaLayout() diff (-want +got):\n%s", diff)
	}
}

func TestParseJavaLayoutDefaultsToSingleFile(t *testing.T) {
	content := []byte(`
		syntax = "proto2";
		message TopLevel {}
	`)

	got := ParseJavaLayout(content)
	want := JavaLayout{
		TopLevelMessages: []string{"TopLevel"},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("ParseJavaLayout() diff (-want +got):\n%s", diff)
	}
}

func TestGeneratedClasses(t *testing.T) {
	packageName := types.NewPackageName("com.example")
	for name, tc := range map[string]struct {
		fileInfo gazelleproto.FileInfo
		layout   JavaLayout
		want     []string
	}{
		"single_file_with_generic_service": {
			fileInfo: gazelleproto.FileInfo{
				Name:     "service.proto",
				Services: []string{"ExampleLookupService"},
			},
			layout: JavaLayout{
				GenericServices:  true,
				TopLevelMessages: []string{"Entry"},
			},
			want: []string{
				"com.example.ExampleLookupServiceGrpc",
				"com.example.Service",
				"com.example.Service.ExampleLookupService",
			},
		},
		"multiple_files_with_non_generic_service": {
			fileInfo: gazelleproto.FileInfo{
				Name:     "commerce.proto",
				Services: []string{"OrderService"},
			},
			layout: JavaLayout{
				MultipleFiles:    true,
				TopLevelMessages: []string{"Order"},
				TopLevelEnums:    []string{"Status"},
			},
			want: []string{
				"com.example.Commerce",
				"com.example.Order",
				"com.example.OrderOrBuilder",
				"com.example.OrderServiceGrpc",
				"com.example.Status",
			},
		},
		"multiple_files_with_generic_service": {
			fileInfo: gazelleproto.FileInfo{
				Name:     "admin_service.proto",
				Services: []string{"AdminService"},
			},
			layout: JavaLayout{
				MultipleFiles:   true,
				GenericServices: true,
			},
			want: []string{
				"com.example.AdminService",
				"com.example.AdminServiceGrpc",
				"com.example.AdminServiceOuterClass",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			classes := GeneratedClasses(tc.fileInfo, tc.layout, packageName)
			got := make([]string, 0, classes.Len())
			for _, class := range classes.SortedSlice() {
				got = append(got, class.FullyQualifiedClassName())
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Fatalf("GeneratedClasses() diff (-want +got):\n%s", diff)
			}
		})
	}
}
