// Package pathgates decides which checks of a required CI job a change may
// skip, from the changed paths and the repository's path map
// (.github/path-gates.json). The map lists groups of paths and, for each
// group, the checks it may skip. A file belongs to the first group, in map
// order, with a path that matches it, so a narrow group listed early (the
// workflow, the map, the manifests) takes its files out of a broad one listed
// later. A check is skipped only when every changed file is in a group that
// may skip it; a file in no group, an empty change or a map that does not
// load runs every check. See AGENTS.md → CI path map.
package pathgates

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path"
	"strings"
)

// Map is the parsed path map.
type Map struct {
	// Checks names every check the workflow may skip, in the order the
	// decision prints them.
	Checks []string `json:"checks"`
	Groups []Group  `json:"groups"`
}

// Group is a set of paths and the checks a change inside it may skip.
type Group struct {
	Name  string   `json:"name"`
	Paths []string `json:"paths"`
	Skip  []string `json:"skip"`
}

// Parse reads a map and checks its shape: named groups with paths, and skip
// names that are all listed in checks.
func Parse(b []byte) (*Map, error) {
	var m Map
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("path map: %w", err)
	}
	if len(m.Checks) == 0 || len(m.Groups) == 0 {
		return nil, fmt.Errorf("path map: checks and groups must not be empty")
	}
	known := map[string]bool{}
	for _, c := range m.Checks {
		if c == "" || known[c] {
			return nil, fmt.Errorf("path map: check %q is empty or listed twice", c)
		}
		known[c] = true
	}
	names := map[string]bool{}
	for _, g := range m.Groups {
		if g.Name == "" || names[g.Name] {
			return nil, fmt.Errorf("path map: group name %q is empty or used twice", g.Name)
		}
		names[g.Name] = true
		if len(g.Paths) == 0 {
			return nil, fmt.Errorf("path map: group %q has no paths", g.Name)
		}
		for _, p := range g.Paths {
			if !validGlob(p) {
				return nil, fmt.Errorf("path map: group %q has a bad glob %q", g.Name, p)
			}
		}
		for _, s := range g.Skip {
			if !known[s] {
				return nil, fmt.Errorf("path map: group %q skips %q, which is not in checks", g.Name, s)
			}
		}
	}
	return &m, nil
}

// validGlob accepts a relative glob with no empty segment, whose segments
// path.Match can read.
func validGlob(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == "" {
			return false
		}
		if _, err := path.Match(seg, ""); err != nil {
			return false
		}
	}
	return true
}

// Match reports whether a slash-separated path relative to the repository
// root matches glob: `*` (and `?`, `[…]`) within one segment, `**` across any
// number of segments, including none.
func Match(glob, file string) bool {
	return matchSegs(strings.Split(glob, "/"), strings.Split(file, "/"))
}

func matchSegs(g, f []string) bool {
	for len(g) > 0 {
		if g[0] == "**" {
			for i := 0; i <= len(f); i++ {
				if matchSegs(g[1:], f[i:]) {
					return true
				}
			}
			return false
		}
		if len(f) == 0 {
			return false
		}
		if ok, _ := path.Match(g[0], f[0]); !ok {
			return false
		}
		g, f = g[1:], f[1:]
	}
	return len(f) == 0
}

// GroupOf returns the first group, in map order, with a path that matches
// file, or nil when none does.
func (m *Map) GroupOf(file string) *Group {
	for i := range m.Groups {
		for _, p := range m.Groups[i].Paths {
			if Match(p, file) {
				return &m.Groups[i]
			}
		}
	}
	return nil
}

// FileGroup is one changed file and its group's name ("" for none).
type FileGroup struct {
	File  string
	Group string
}

// Decision is what a change may skip, and why.
type Decision struct {
	Files []FileGroup
	// Skip holds the checks the change may skip; every other check runs.
	Skip map[string]bool
	// Everything is set, with its reason, when every check runs whatever
	// the groups say.
	Everything string
}

// Decide applies the map to the changed files.
func (m *Map) Decide(files []string) Decision {
	d := Decision{Skip: map[string]bool{}}
	if len(files) == 0 {
		d.Everything = "the change lists no files"
		return d
	}
	skip := map[string]bool{}
	for _, c := range m.Checks {
		skip[c] = true
	}
	for _, f := range files {
		g := m.GroupOf(f)
		if g == nil {
			d.Files = append(d.Files, FileGroup{File: f})
			if d.Everything == "" {
				d.Everything = f + " is in no group"
			}
			continue
		}
		d.Files = append(d.Files, FileGroup{File: f, Group: g.Name})
		for c := range skip {
			if !contains(g.Skip, c) {
				delete(skip, c)
			}
		}
	}
	if d.Everything == "" {
		d.Skip = skip
	}
	return d
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
