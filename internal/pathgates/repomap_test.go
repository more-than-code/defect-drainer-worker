package pathgates

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// The repository's own map (.github/path-gates.json) against its tracked
// files and the pr workflow that reads the decision.

func repoRoot(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Fatalf("git rev-parse --show-toplevel: %v (these tests need the git checkout)", err)
	}
	return strings.TrimSpace(string(out))
}

func repoMap(t *testing.T, root string) *Map {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, ".github", "path-gates.json"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func trackedFiles(t *testing.T, root string) []string {
	t.Helper()
	cmd := exec.Command("git", "ls-files", "-z")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}
	var files []string
	for _, f := range strings.Split(string(out), "\x00") {
		if f != "" {
			files = append(files, f)
		}
	}
	if len(files) == 0 {
		t.Fatal("git ls-files listed no files")
	}
	return files
}

// Every tracked file belongs to a group: a new file outside them fails here
// until the map says which checks it may skip (or puts it in "everything").
func TestEveryTrackedFileHasAGroup(t *testing.T) {
	root := repoRoot(t)
	m := repoMap(t, root)
	var orphans []string
	for _, f := range trackedFiles(t, root) {
		if m.GroupOf(f) == nil {
			orphans = append(orphans, f)
		}
	}
	if len(orphans) > 0 {
		t.Fatalf("%d tracked files are in no group of .github/path-gates.json (add them to a group, AGENTS.md → CI path map):\n%s",
			len(orphans), strings.Join(orphans, "\n"))
	}
}

// Every glob still matches a tracked file and is the first match for at
// least one, so a stale or shadowed glob shows up instead of silently
// covering nothing.
func TestEveryGlobCoversAFile(t *testing.T) {
	root := repoRoot(t)
	m := repoMap(t, root)
	files := trackedFiles(t, root)
	for gi, g := range m.Groups {
		for _, p := range g.Paths {
			used := false
			for _, f := range files {
				if Match(p, f) && m.GroupOf(f) == &m.Groups[gi] {
					used = true
					break
				}
			}
			if !used {
				t.Errorf("group %q: glob %q is the first match for no tracked file", g.Name, p)
			}
		}
	}
}

// The map and the classifier are in "everything", so changing how checks
// are chosen runs every check.
func TestMapAndClassifierRunEverything(t *testing.T) {
	root := repoRoot(t)
	m := repoMap(t, root)
	for _, f := range []string{".github/path-gates.json", ".github/workflows/pr.yml", "internal/pathgates/pathgates.go"} {
		if g := m.GroupOf(f); g == nil || len(g.Skip) != 0 {
			t.Errorf("%s must be in a group that skips nothing, got %+v", f, g)
		}
	}
}

// The checks the map names are the ones pr.yml reads from the gates step,
// so a renamed step or check cannot drift into "skipped" or "never skipped".
func TestMapChecksMatchWorkflow(t *testing.T) {
	root := repoRoot(t)
	m := repoMap(t, root)
	raw, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "pr.yml"))
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, mm := range regexp.MustCompile(`steps\.gates\.outputs\.([A-Za-z0-9_-]+)`).FindAllStringSubmatch(string(raw), -1) {
		seen[mm[1]] = true
	}
	var used []string
	for c := range seen {
		used = append(used, c)
	}
	sort.Strings(used)
	want := append([]string(nil), m.Checks...)
	sort.Strings(want)
	if strings.Join(used, ",") != strings.Join(want, ",") {
		t.Fatalf("pr.yml reads gates outputs %v, the map's checks are %v", used, want)
	}
}
