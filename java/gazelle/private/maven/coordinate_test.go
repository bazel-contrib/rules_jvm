package maven

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParse(t *testing.T) {
	type testCase struct {
		wantCoordinate *coordinate
		wantErr        error
	}
	for coord, want := range map[string]testCase{
		"com.google.guava:guava:31.1-jre": {
			wantCoordinate: &coordinate{
				GroupID:    "com.google.guava",
				ArtifactID: "guava",
				Version:    "31.1-jre",
			},
		},
		"com.google.guava:guava:jar:sources:31.1-jre": {
			wantCoordinate: &coordinate{
				GroupID:    "com.google.guava",
				ArtifactID: "guava",
				Type:       "jar",
				Classifier: "sources",
				Version:    "31.1-jre",
			},
		},
		"com.google.guava:guava": {
			wantErr: fmt.Errorf("invalid Maven coordinate \"com.google.guava:guava\" - needed at least 2 :s"),
		},
	} {
		t.Run(coord, func(t *testing.T) {
			got, err := ParseCoordinate(coord)
			require.Equal(t, want.wantErr, err)
			require.Equal(t, want.wantCoordinate, got)
		})
	}
}

func TestParseExternalCoordinate(t *testing.T) {
	tests := []struct {
		input          string
		wantCoord      *coordinate
		wantIdentity   string
		wantMavenCoord string
		wantArtifact   string
		wantErr        bool
	}{
		{
			input: "com.google.guava:guava:31.1-jre",
			wantCoord: &coordinate{
				GroupID:    "com.google.guava",
				ArtifactID: "guava",
				Version:    "31.1-jre",
			},
			wantIdentity:   "com.google.guava:guava",
			wantMavenCoord: "com.google.guava:guava:31.1-jre",
			wantArtifact:   "com.google.guava:guava",
		},
		{
			input: "android.arch.core:runtime:1.1.1@aar",
			wantCoord: &coordinate{
				GroupID:    "android.arch.core",
				ArtifactID: "runtime",
				Type:       "aar",
				Version:    "1.1.1",
			},
			wantIdentity:   "android.arch.core:runtime:aar",
			wantMavenCoord: "android.arch.core:runtime:aar:1.1.1",
			wantArtifact:   "android.arch.core:runtime",
		},
		{
			input: "com.squareup.misk:misk-feature:2026.07.11:test-fixtures",
			wantCoord: &coordinate{
				GroupID:    "com.squareup.misk",
				ArtifactID: "misk-feature",
				Classifier: "test-fixtures",
				Version:    "2026.07.11",
			},
			wantIdentity:   "com.squareup.misk:misk-feature:jar:test-fixtures",
			wantMavenCoord: "com.squareup.misk:misk-feature:jar:test-fixtures:2026.07.11",
			wantArtifact:   "com.squareup.misk:misk-feature:test-fixtures",
		},
		{
			input: "com.google.protobuf:protoc:3.21.12:linux-x86_64@exe",
			wantCoord: &coordinate{
				GroupID:    "com.google.protobuf",
				ArtifactID: "protoc",
				Type:       "exe",
				Classifier: "linux-x86_64",
				Version:    "3.21.12",
			},
			wantIdentity:   "com.google.protobuf:protoc:exe:linux-x86_64",
			wantMavenCoord: "com.google.protobuf:protoc:exe:linux-x86_64:3.21.12",
			wantArtifact:   "com.google.protobuf:protoc:linux-x86_64",
		},
		{input: "", wantErr: true},
		{input: "g:a", wantErr: true},
		{input: "g:a:1:c:extra", wantErr: true},
		{input: "g:a:1@", wantErr: true},
		{input: "g:a:1@aar@jar", wantErr: true},
		{input: "g:a:1@aar:foo", wantErr: true},
		{input: "g::1", wantErr: true},
		{input: ":a:1", wantErr: true},
		{input: "g:a:", wantErr: true},
		{input: "g:a:1:", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			got, err := parseExternalCoordinate(tc.input)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantCoord, got)
			require.Equal(t, tc.wantIdentity, got.identityKey())
			require.Equal(t, tc.wantMavenCoord, got.mavenCoordinate())

			reparsed, err := ParseCoordinate(got.mavenCoordinate())
			require.NoError(t, err)
			require.Equal(t, tc.wantArtifact, reparsed.ArtifactString())
		})
	}
}
