package pathgates

import (
	"reflect"
	"sort"
	"testing"
)

const testMap = `{
  "checks": ["unit", "ui"],
  "groups": [
    {"name": "everything", "paths": [".github/**", "ui/package.json"], "skip": []},
    {"name": "docs", "paths": ["docs/**", "*.md"], "skip": ["unit", "ui"]},
    {"name": "ui", "paths": ["ui/**"], "skip": ["unit"]},
    {"name": "go", "paths": ["internal/**", "cmd/*/main.go"], "skip": ["ui"]}
  ]
}`

func mustParse(t *testing.T, s string) *Map {
	t.Helper()
	m, err := Parse([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func skipped(d Decision) []string {
	var out []string
	for c, ok := range d.Skip {
		if ok {
			out = append(out, c)
		}
	}
	sort.Strings(out)
	return out
}

func TestMatch(t *testing.T) {
	for _, c := range []struct {
		glob, file string
		want       bool
	}{
		{"*.md", "README.md", true},
		{"*.md", "docs/a.md", false},
		{"docs/**", "docs/a.md", true},
		{"docs/**", "docs/x/y/z.png", true},
		{"docs/**", "docs", true},
		{"docs/**", "docsx/a.md", false},
		{"**/*.md", "a/b/c.md", true},
		{"**/*.md", "c.md", true},
		{"cmd/*/main.go", "cmd/x/main.go", true},
		{"cmd/*/main.go", "cmd/x/y/main.go", false},
		{"go.mod", "go.mod", true},
		{"go.mod", "x/go.mod", false},
	} {
		if got := Match(c.glob, c.file); got != c.want {
			t.Errorf("Match(%q, %q) = %v, want %v", c.glob, c.file, got, c.want)
		}
	}
}

func TestDecide(t *testing.T) {
	m := mustParse(t, testMap)
	for _, c := range []struct {
		name       string
		files      []string
		skip       []string
		everything bool
	}{
		{"inside one group", []string{"docs/a.md", "README.md"}, []string{"ui", "unit"}, false},
		{"ui only", []string{"ui/src/app.ts"}, []string{"unit"}, false},
		{"mixed change keeps what either needs", []string{"docs/a.md", "ui/src/app.ts", "internal/x.go"}, nil, false},
		{"docs and go skip only ui", []string{"docs/a.md", "internal/x.go"}, []string{"ui"}, false},
		{"file in no group runs everything", []string{"docs/a.md", "Dockerfile"}, nil, true},
		{"workflow change runs everything", []string{"docs/a.md", ".github/workflows/pr.yml"}, nil, false},
		{"first group wins: manifest is not ui", []string{"ui/package.json"}, nil, false},
		{"empty change runs everything", nil, nil, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := m.Decide(c.files)
			if got := skipped(d); !reflect.DeepEqual(got, c.skip) {
				t.Fatalf("skip %v, want %v", got, c.skip)
			}
			if (d.Everything != "") != c.everything {
				t.Fatalf("everything %q, want %v", d.Everything, c.everything)
			}
		})
	}
}

func TestParseRefusesBadMaps(t *testing.T) {
	for name, s := range map[string]string{
		"not json":        `{`,
		"unknown field":   `{"checks":["a"],"groups":[{"name":"g","paths":["x"],"skip":[],"runs":["a"]}]}`,
		"no checks":       `{"checks":[],"groups":[{"name":"g","paths":["x"],"skip":[]}]}`,
		"no groups":       `{"checks":["a"],"groups":[]}`,
		"unknown skip":    `{"checks":["a"],"groups":[{"name":"g","paths":["x"],"skip":["b"]}]}`,
		"group no paths":  `{"checks":["a"],"groups":[{"name":"g","paths":[],"skip":[]}]}`,
		"duplicate group": `{"checks":["a"],"groups":[{"name":"g","paths":["x"]},{"name":"g","paths":["y"]}]}`,
		"absolute glob":   `{"checks":["a"],"groups":[{"name":"g","paths":["/x"]}]}`,
		"broken glob":     `{"checks":["a"],"groups":[{"name":"g","paths":["x/["]}]}`,
	} {
		if _, err := Parse([]byte(s)); err == nil {
			t.Errorf("%s: Parse accepted %s", name, s)
		}
	}
}
