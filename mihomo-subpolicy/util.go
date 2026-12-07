package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// yamlString renders s as a double-quoted YAML scalar.
func yamlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString("\\\"")
		case '\\':
			b.WriteString("\\\\")
		case '\n':
			b.WriteString("\\n")
		case '\r':
			b.WriteString("\\r")
		case '\t':
			b.WriteString("\\t")
		default:
			if r < 0x20 {
				b.WriteString(fmt.Sprintf("\\u%04x", r))
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// yamlScalar renders a decoded YAML value as a scalar (strings quoted,
// numbers/booleans plain, complex values re-marshaled inline-safe).
func yamlScalar(v any) string {
	switch t := v.(type) {
	case nil:
		return "null"
	case string:
		return yamlString(t)
	case bool, int, int32, int64, uint64, float32, float64:
		return fmt.Sprintf("%v", t)
	default:
		out, err := yaml.Marshal(map[string]any{"v": v})
		if err != nil {
			return yamlString(fmt.Sprintf("%v", v))
		}
		s := strings.TrimSpace(string(out))
		s = strings.TrimPrefix(s, "v: ")
		return yamlString(s)
	}
}

// yamlFieldLines renders one `key: value` (or block) YAML field at the given
// indent, keeping value order deterministic. Nested map keys come from parsed
// subscription documents: they are always double-quoted so a crafted key
// (e.g. "a: [b") cannot corrupt the structure of the generated YAML.
func yamlFieldLines(indent int, key string, v any) []string {
	pad := strings.Repeat(" ", indent)
	switch t := v.(type) {
	case map[string]any:
		lines := []string{pad + key + ":"}
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			lines = append(lines, yamlFieldLines(indent+2, yamlString(k), t[k])...)
		}
		return lines
	case []any:
		lines := []string{pad + key + ":"}
		for _, item := range t {
			lines = append(lines, pad+"  - "+yamlScalar(item))
		}
		return lines
	default:
		return []string{pad + key + ": " + yamlScalar(v)}
	}
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:6])
}

func safeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	return b.String()
}

// providerOrder gives subscriptions a deterministic priority: SUB<n> first by
// numeric index, everything else alphabetically after them. This is the
// deterministic priority the issue asks for when policies differ.
func providerOrder(name string) string {
	if m := subIndexRe.FindStringSubmatch(name); m != nil {
		n, _ := strconv.Atoi(m[1])
		return fmt.Sprintf("0:%06d", n)
	}
	return "1:" + name
}

func sortProviders(providers []httpProvider) {
	sort.Slice(providers, func(i, j int) bool {
		return providerOrder(providers[i].name) < providerOrder(providers[j].name)
	})
}
