package gazelle

import (
	"fmt"
	"testing"

	"github.com/bazelbuild/bazel-gazelle/rule"
	"github.com/bazelbuild/buildtools/build"
)

func TestKotlinSourceClassificationUsesLiteralStrings(t *testing.T) {
	for _, tc := range []struct {
		name string
		srcs string
		want bool
	}{
		{"absent", "", false},
		{"empty", "[]", false},
		{"Java", `["Main.java"]`, false},
		{"Kotlin", `["Main.kt"]`, true},
		{"mixed", `["Main.java", "Main.kt"]`, true},
		{"source label", `[":generated.kt"]`, true},
		{"case sensitive", `["Main.KT", "Main.kt.java"]`, false},
		{"non-string elements", `[SOURCE, ["Nested.kt"], "Main.java"]`, false},
		{"mixed expressions", `[SOURCE, "Main.kt"]`, true},
		{"scalar", `"Main.kt"`, false},
		{"glob", `glob(["*.kt"])`, false},
		{"select", `select({"//conditions:default": ["Main.kt"]})`, false},
		{"concatenation", `["Main.kt"] + SOURCES`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attribute := ""
			if tc.srcs != "" {
				attribute = ", srcs = " + tc.srcs
			}
			for _, kind := range []string{"java_library", "kt_jvm_library", "java_test", "custom_library"} {
				file, err := rule.LoadData("BUILD.bazel", "", []byte(kind+`(name = "test"`+attribute+")"))
				if err != nil {
					t.Fatal(err)
				}
				if got := ruleHasKotlinSources(file.Rules[0]); got != tc.want {
					t.Errorf("%s: has Kotlin sources = %v, want %v", kind, got, tc.want)
				}
			}
		})
	}
}

func TestKotlinSourceClassificationObservesSourceChanges(t *testing.T) {
	r := rule.NewRule("java_library", "test")
	r.SetAttr("srcs", []string{"Main.java"})
	if ruleHasKotlinSources(r) {
		t.Fatal("Java source classified as Kotlin")
	}
	r.SetAttr("srcs", []string{"Main.kt"})
	if !ruleHasKotlinSources(r) {
		t.Fatal("replacement Kotlin source was ignored")
	}
	r.Attr("srcs").(*build.ListExpr).List[0].(*build.StringExpr).Value = "Main.java"
	if ruleHasKotlinSources(r) {
		t.Fatal("in-place source change was ignored")
	}
	r.SetAttr("srcs", []string{"Main.kt"})
	if !ruleHasKotlinSources(r) {
		t.Fatal("second replacement Kotlin source was ignored")
	}
	r.DelAttr("srcs")
	if ruleHasKotlinSources(r) {
		t.Fatal("removed source was retained")
	}
}

func TestKotlinSourceClassificationDoesNotAllocate(t *testing.T) {
	for _, kotlin := range []bool{false, true} {
		r := sourceClassificationRule(256, kotlin)
		var got bool
		allocations := testing.AllocsPerRun(100, func() { got = ruleHasKotlinSources(r) })
		if got != kotlin {
			t.Fatalf("has Kotlin sources = %v, want %v", got, kotlin)
		}
		if allocations != 0 {
			t.Errorf("Kotlin=%v: classification allocated %g times, want 0", kotlin, allocations)
		}
	}
}

func BenchmarkKotlinSourceClassification(b *testing.B) {
	for _, count := range []int{1, 32, 256} {
		for _, kotlin := range []bool{false, true} {
			b.Run(fmt.Sprintf("sources=%d/Kotlin=%v", count, kotlin), func(b *testing.B) {
				r := sourceClassificationRule(count, kotlin)
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					if ruleHasKotlinSources(r) != kotlin {
						b.Fatal("incorrect source classification")
					}
				}
			})
		}
	}
}

func sourceClassificationRule(count int, kotlin bool) *rule.Rule {
	srcs := make([]string, count)
	for i := range srcs {
		srcs[i] = fmt.Sprintf("Source%d.java", i)
	}
	if kotlin {
		srcs[len(srcs)-1] = "Last.kt"
	}
	r := rule.NewRule("java_library", "library")
	r.SetAttr("srcs", srcs)
	return r
}
