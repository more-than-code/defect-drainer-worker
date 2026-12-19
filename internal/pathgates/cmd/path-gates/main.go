// Command path-gates prints, for each check in the path map, whether the
// change may skip it. It reads the changed paths NUL-separated on stdin (as
// `git diff --name-only --no-renames -z` writes them) and writes
// `<check>=run` or `<check>=skip` lines on stdout, for $GITHUB_OUTPUT, and
// the decision for the job log on stderr. A map that does not load runs
// every check: it prints a warning and no lines, and the workflow treats a
// missing line as run.
//
// Usage: path-gates -map .github/path-gates.json < changed-paths
package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/more-than-code/defect-drainer-worker/internal/pathgates"
)

func main() {
	mapFile := flag.String("map", ".github/path-gates.json", "the path map")
	flag.Parse()
	in, err := io.ReadAll(os.Stdin)
	if err != nil {
		fmt.Fprintln(os.Stderr, "path-gates: reading the changed paths:", err)
		os.Exit(1)
	}
	var files []string
	for _, f := range bytes.Split(in, []byte{0}) {
		if len(f) > 0 {
			files = append(files, string(f))
		}
	}
	raw, err := os.ReadFile(*mapFile)
	var m *pathgates.Map
	if err == nil {
		m, err = pathgates.Parse(raw)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "path-gates: %v: running every check\n", err)
		return
	}
	d := m.Decide(files)
	for _, f := range d.Files {
		g := f.Group
		if g == "" {
			g = "(no group)"
		}
		fmt.Fprintf(os.Stderr, "%s\t%s\n", f.File, g)
	}
	if d.Everything != "" {
		fmt.Fprintf(os.Stderr, "Running every check: %s.\n", d.Everything)
	}
	var skipped []string
	for _, c := range m.Checks {
		v := "run"
		if d.Skip[c] {
			v = "skip"
			skipped = append(skipped, c)
		}
		fmt.Printf("%s=%s\n", c, v)
	}
	if len(skipped) > 0 {
		fmt.Fprintf(os.Stderr, "Skipping: %s.\n", strings.Join(skipped, ", "))
	} else {
		fmt.Fprintln(os.Stderr, "Skipping nothing.")
	}
}
