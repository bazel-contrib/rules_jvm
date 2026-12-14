package bazel

import "strings"

func CleanupLabel(in string) string {
	var out strings.Builder
	start := 0
	for i := 0; i < len(in); {
		c := in[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' {
			i++
			continue
		}
		out.WriteString(in[start:i])
		out.WriteByte('_')
		for i < len(in) {
			c = in[i]
			if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' {
				break
			}
			i++
		}
		start = i
	}
	if start == 0 {
		return in
	}
	out.WriteString(in[start:])
	return out.String()
}
