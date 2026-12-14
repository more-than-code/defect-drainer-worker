package exec

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/more-than-code/defect-drainer-worker/agentadapter"
	"github.com/more-than-code/defect-drainer-worker/git"
)

// Eval jobs (worker protocol v1 §24). Each run copies a task's fixture into
// a fresh workspace, starts Claude Code there from an empty configuration
// (the skill installed for the candidate, nothing for "none"), then grades
// the workspace out of the agent's reach. Spend is the agent's cost from
// the CLI plus the judge's from the API's usage; a run starts only while
// its own cap is still left of the job's budget.

// Suite limits (§24).
const (
	evalMaxSuiteBytes   = 256 << 10
	evalMaxTasks        = 20
	evalMaxRepeats      = 5
	evalMaxAsserts      = 10
	evalMaxPrompt       = 8 << 10
	evalMaxRubric       = 4 << 10
	evalMaxCapTurns     = 100
	evalMinCapWall      = 30
	evalMaxCapWall      = 3600
	evalMaxCapCost      = 10.0
	evalMaxTreeFiles    = 2000
	evalMaxTreeBytes    = 10 << 20
	evalMaxRegexFile    = 1 << 20
	evalMaxReply        = 8 << 10
	evalMaxDiffText     = 32 << 10
	evalMaxFileText     = 16 << 10
	evalMaxWalk         = 20000
	evalMaxReason       = 300
	evalJudgeMinBudget  = 0.05
	evalJudgeMaxTokens  = 512
	evalJudgeTimeout    = 2 * time.Minute
	evalCommandTimeout  = 20 * time.Minute
	evalAgentTextLimit  = 64 << 10
	evalCommandOutLimit = 64 << 10
)

// EvalAPIBase is the model API the judge calls.
const EvalAPIBase = "https://api.anthropic.com"

// evalIDRe is a task id or skill name.
var evalIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// ValidEvalName reports a task id or skill name.
func ValidEvalName(s string) bool { return evalIDRe.MatchString(s) }

// evalSuite is a suite.json (schema 1). Unknown fields are ignored.
type evalSuite struct {
	Schema  int `json:"schema"`
	Repeats int `json:"repeats"`
	Caps    struct {
		Turns   int     `json:"turns"`
		WallSec int     `json:"wall_sec"`
		CostUSD float64 `json:"cost_usd"`
	} `json:"caps"`
	Network   []string   `json:"network"`
	Baselines []string   `json:"baselines"`
	Tasks     []evalTask `json:"tasks"`
}

type evalTask struct {
	ID      string       `json:"id"`
	Fixture string       `json:"fixture"`
	Prompt  string       `json:"prompt"`
	Assert  []evalAssert `json:"assert"`
	// fixtureAbs is set by loadEvalSuite.
	fixtureAbs string
}

type evalAssert struct {
	Type       string          `json:"type"`
	Run        string          `json:"run"`
	ExpectExit *int            `json:"expect_exit"`
	File       string          `json:"file"`
	Value      json.RawMessage `json:"value"`
	// Parsed values.
	max  int
	text string
	re   *regexp.Regexp
}

// Assertion types.
const (
	evalAssertCommand  = "command"
	evalAssertDiffMax  = "diff-files-max"
	evalAssertPresent  = "regex-present"
	evalAssertAbsent   = "regex-absent"
	evalAssertRubric   = "llm-rubric"
	evalBaselineNone   = "none"
	evalBaselinePrev   = "previous"
	evalSkipCacheDir   = ".cache"
	evalAssertErrQuota = "budget"
)

// EvalSuiteError is a suite the worker refuses: the job fails bad_suite.
type EvalSuiteError struct{ What string }

func (e *EvalSuiteError) Error() string { return "bad_suite: " + e.What }

func badSuite(format string, a ...any) error {
	return &EvalSuiteError{What: fmt.Sprintf(format, a...)}
}

// cleanRel reports a clean relative slash path inside its root: no "..",
// no leading "/", not ".".
func cleanRel(p string) bool {
	p = strings.TrimSuffix(p, "/")
	if p == "" || p == "." || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || strings.ContainsRune(p, 0) {
		return false
	}
	return path.Clean(p) == p && p != ".." && !strings.HasPrefix(p, "../")
}

// loadEvalSuite reads and checks the suite at root/rel.
func loadEvalSuite(root, rel string) (*evalSuite, error) {
	if !cleanRel(rel) || !strings.HasSuffix(rel, ".json") {
		return nil, badSuite("suite path %q", rel)
	}
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := noLinkBelow(root, abs); err != nil {
		return nil, badSuite("suite: %v", err)
	}
	fi, err := os.Lstat(abs)
	if err != nil || !fi.Mode().IsRegular() {
		return nil, badSuite("suite %s not found", rel)
	}
	if fi.Size() > evalMaxSuiteBytes {
		return nil, badSuite("suite over %d KiB", evalMaxSuiteBytes>>10)
	}
	raw, err := os.ReadFile(abs)
	if err != nil {
		return nil, badSuite("suite: %v", err)
	}
	var s evalSuite
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, badSuite("suite json: %v", err)
	}
	switch {
	case s.Schema != 1:
		return nil, badSuite("schema %d (want 1)", s.Schema)
	case len(s.Tasks) < 1 || len(s.Tasks) > evalMaxTasks:
		return nil, badSuite("tasks: %d (1 to %d)", len(s.Tasks), evalMaxTasks)
	case s.Repeats < 1 || s.Repeats > evalMaxRepeats:
		return nil, badSuite("repeats: %d (1 to %d)", s.Repeats, evalMaxRepeats)
	case s.Caps.Turns < 1 || s.Caps.Turns > evalMaxCapTurns:
		return nil, badSuite("caps.turns: %d (1 to %d)", s.Caps.Turns, evalMaxCapTurns)
	case s.Caps.WallSec < evalMinCapWall || s.Caps.WallSec > evalMaxCapWall:
		return nil, badSuite("caps.wall_sec: %d (%d to %d)", s.Caps.WallSec, evalMinCapWall, evalMaxCapWall)
	case !(s.Caps.CostUSD > 0) || s.Caps.CostUSD > evalMaxCapCost:
		return nil, badSuite("caps.cost_usd: %v (above 0, at most %v)", s.Caps.CostUSD, evalMaxCapCost)
	case len(s.Network) > 0:
		return nil, badSuite("network hosts are not supported yet")
	}
	for _, b := range s.Baselines {
		if b != evalBaselineNone && b != evalBaselinePrev {
			return nil, badSuite("baseline %q", b)
		}
	}
	suiteDir := path.Dir(rel)
	seen := map[string]bool{}
	for i := range s.Tasks {
		t := &s.Tasks[i]
		if !ValidEvalName(t.ID) || seen[t.ID] {
			return nil, badSuite("task id %q", t.ID)
		}
		seen[t.ID] = true
		if n := len(t.Prompt); n < 1 || n > evalMaxPrompt {
			return nil, badSuite("task %s: prompt length %d", t.ID, n)
		}
		if !cleanRel(t.Fixture) {
			return nil, badSuite("task %s: fixture %q", t.ID, t.Fixture)
		}
		fixture := path.Join(suiteDir, strings.TrimSuffix(t.Fixture, "/"))
		t.fixtureAbs = filepath.Join(root, filepath.FromSlash(fixture))
		if err := noLinkBelow(root, t.fixtureAbs); err != nil {
			return nil, badSuite("task %s: fixture: %v", t.ID, err)
		}
		if fi, err := os.Lstat(t.fixtureAbs); err != nil || !fi.IsDir() {
			return nil, badSuite("task %s: fixture %s not found", t.ID, fixture)
		}
		if len(t.Assert) < 1 || len(t.Assert) > evalMaxAsserts {
			return nil, badSuite("task %s: %d assertions (1 to %d)", t.ID, len(t.Assert), evalMaxAsserts)
		}
		rubrics := 0
		for j := range t.Assert {
			if err := checkEvalAssert(&t.Assert[j]); err != nil {
				return nil, badSuite("task %s: assertion %d: %v", t.ID, j+1, err)
			}
			if t.Assert[j].Type == evalAssertRubric {
				rubrics++
			}
		}
		if rubrics > 1 {
			return nil, badSuite("task %s: more than one llm-rubric", t.ID)
		}
	}
	return &s, nil
}

func checkEvalAssert(a *evalAssert) error {
	str := func() (string, error) {
		var v string
		if err := json.Unmarshal(a.Value, &v); err != nil {
			return "", errors.New("value must be a string")
		}
		return v, nil
	}
	switch a.Type {
	case evalAssertCommand:
		if strings.TrimSpace(a.Run) == "" || len(a.Run) > 1024 || strings.ContainsAny(a.Run, "\x00\r\n") {
			return errors.New("command needs a one-line run")
		}
	case evalAssertDiffMax:
		var n int
		if err := json.Unmarshal(a.Value, &n); err != nil || n < 0 {
			return errors.New("diff-files-max needs a whole number")
		}
		a.max = n
	case evalAssertPresent, evalAssertAbsent:
		if !cleanRel(a.File) {
			return fmt.Errorf("file %q", a.File)
		}
		v, err := str()
		if err != nil {
			return err
		}
		re, err := regexp.Compile(v)
		if err != nil {
			return fmt.Errorf("regex: %v", err)
		}
		a.text, a.re = v, re
	case evalAssertRubric:
		v, err := str()
		if err != nil {
			return err
		}
		if v == "" || len(v) > evalMaxRubric {
			return errors.New("rubric length")
		}
		a.text = v
	default:
		return fmt.Errorf("unknown type %q", a.Type)
	}
	return nil
}

// noLinkBelow refuses a symlink at p or between root and p.
func noLinkBelow(root, p string) error {
	rel, err := filepath.Rel(root, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return errors.New("outside the repo")
	}
	cur := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "." || part == "" {
			continue
		}
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if err != nil {
			return nil // missing: the caller's stat says so
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink %s", part)
		}
	}
	return nil
}

// copyEvalTree copies the regular files and dirs of src into dst (made
// fresh). A symlink, device or other special file is refused, and so is a
// tree over the file or byte limit.
func copyEvalTree(src, dst string) error {
	files, size := 0, int64(0)
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		out := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			if rel == "." {
				return os.MkdirAll(out, 0o755)
			}
			return os.Mkdir(out, 0o755)
		case d.Type().IsRegular():
		default:
			return fmt.Errorf("%s is not a regular file", filepath.ToSlash(rel))
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		files++
		size += fi.Size()
		if files > evalMaxTreeFiles || size > evalMaxTreeBytes {
			return fmt.Errorf("over %d files or %d MiB", evalMaxTreeFiles, evalMaxTreeBytes>>20)
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		mode := os.FileMode(0o644)
		if fi.Mode()&0o111 != 0 {
			mode = 0o755
		}
		f, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if err != nil {
			return err
		}
		if _, err := io.Copy(f, in); err != nil {
			_ = f.Close()
			return err
		}
		return f.Close()
	})
}

// evalTreeFiles maps each file under root (slash paths) to an identity
// of its bytes (sha256), leaving out the agent's cache dir. A symlink's
// identity is its target; a special file, or a file with more than one
// link (the agent may not smuggle another file's bytes into the grade),
// is "special" and never read. At most evalMaxWalk entries are looked at.
func evalTreeFiles(root string) (map[string]string, error) {
	out := map[string]string{}
	seen := 0
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if seen++; seen > evalMaxWalk {
			return fmt.Errorf("over %d entries", evalMaxWalk)
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel == evalSkipCacheDir {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			t, _ := os.Readlink(p)
			out[rel] = "link:" + t
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if !fi.Mode().IsRegular() || linkCount(fi) > 1 {
			out[rel] = "special"
			return nil
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		h := sha256.New()
		_, err = io.Copy(h, f)
		_ = f.Close()
		if err != nil {
			return err
		}
		out[rel] = hex.EncodeToString(h.Sum(nil))
		return nil
	})
	return out, err
}

// linkCount is a file's hard link count (1 where the system has none).
func linkCount(fi os.FileInfo) uint64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Nlink)
	}
	return 1
}

// evalFileText is a file's text for the judge: a regular, singly linked
// file of the tree, cut to evalMaxFileText.
func evalFileText(root, rel string, identity string) string {
	if identity == "special" || strings.HasPrefix(identity, "link:") {
		return "(" + identity + ")"
	}
	p := filepath.Join(root, filepath.FromSlash(rel))
	if noLinkBelow(root, p) != nil {
		return "(unreadable)"
	}
	f, err := os.Open(p)
	if err != nil {
		return "(unreadable)"
	}
	defer f.Close()
	b, _ := io.ReadAll(io.LimitReader(f, evalMaxFileText+1))
	if len(b) > evalMaxFileText {
		return string(b[:evalMaxFileText]) + "\n[cut]"
	}
	return string(b)
}

// evalChanged lists the files added, removed or changed in ws against the
// fixture, sorted.
func evalChanged(before, after map[string]string) []string {
	var out []string
	for k, v := range after {
		if b, ok := before[k]; !ok || b != v {
			out = append(out, k)
		}
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			out = append(out, k)
		}
	}
	sortStrings(out)
	return out
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// evalDiffText is the changed files for the judge: each file's new text
// (or "(removed)"), cut to evalMaxDiffText in all.
func evalDiffText(changed []string, fixture, ws string, before, after map[string]string) string {
	var b strings.Builder
	for _, f := range changed {
		if b.Len() >= evalMaxDiffText {
			b.WriteString("\n[more files cut]\n")
			break
		}
		a, inAfter := after[f]
		bf, inBefore := before[f]
		switch {
		case !inAfter:
			fmt.Fprintf(&b, "=== %s (removed)\n", f)
		case !inBefore:
			fmt.Fprintf(&b, "=== %s (added)\n%s\n", f, evalFileText(ws, f, a))
		default:
			fmt.Fprintf(&b, "=== %s (before)\n%s\n=== %s (after)\n%s\n", f, evalFileText(fixture, f, bf), f, evalFileText(ws, f, a))
		}
	}
	return clip(b.String(), evalMaxDiffText)
}

// clip cuts s to n bytes on a rune boundary.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8Start(s[n]) {
		n--
	}
	return s[:n]
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

// startEval is a KindEval run.
func (r *run) startEval() (Outcome, error) {
	s := r.spec
	log := func(line, level string) { r.log(line, level, "DefectDrainer") }
	if s.Eval == nil || len(s.Worktrees) != 1 {
		return Outcome{}, fmt.Errorf("eval run without its spec")
	}
	if r.host.Credential.Mode != agentadapter.APIKey || r.host.Credential.Key == "" {
		return Outcome{}, fmt.Errorf("policy_denied: eval needs claude with an API key")
	}
	if err := r.status(PhaseHandoff); err != nil {
		return stopOn(err)
	}
	wt := s.Worktrees[0].WorktreeAbs
	suite, err := loadEvalSuite(wt, s.Eval.Suite)
	if err != nil {
		return Outcome{}, err
	}
	if !cleanRel(s.Eval.Artifact) {
		return Outcome{}, badSuite("artifact path %q", s.Eval.Artifact)
	}
	artifact := filepath.Join(wt, filepath.FromSlash(strings.TrimSuffix(s.Eval.Artifact, "/")))
	if err := noLinkBelow(wt, artifact); err != nil {
		return Outcome{}, badSuite("artifact: %v", err)
	}
	if fi, err := os.Lstat(filepath.Join(artifact, "SKILL.md")); err != nil || !fi.Mode().IsRegular() {
		return Outcome{}, badSuite("artifact %s has no SKILL.md", s.Eval.Artifact)
	}
	var skipped []string
	for _, b := range suite.Baselines {
		if b == evalBaselinePrev {
			skipped = append(skipped, evalBaselinePrev)
			log("eval: the previous baseline is not supported yet; skipped", "warn")
		}
	}
	total := suite.Repeats * len(suite.Tasks) * 2
	prep := LogLine{Text: fmt.Sprintf("eval: %s, %d task(s) x %d repeat(s) x 2 configurations = %d runs, budget $%.2f, per run %d turns, %ds, $%.2f",
		s.Eval.Name, len(suite.Tasks), suite.Repeats, total, s.Eval.MaxCostUSD, suite.Caps.Turns, suite.Caps.WallSec, suite.Caps.CostUSD), Level: "info", Source: "DefectDrainer"}
	if err := r.status(PhasePrepared, prep); err != nil {
		return stopOn(err)
	}
	if err := r.host.CheckReady(r.ctx, s.JobID, s.Handoff, s.StripEnv); err != nil {
		return Outcome{}, err
	}
	if err := r.status(PhaseReady); err != nil {
		if err == ErrParked {
			return Outcome{Parked: true}, nil
		}
		return stopOn(err)
	}
	if err := r.emit(Event{Kind: EventStatus, Status: &Status{Phase: PhaseRunning, DiffBase: map[string]string{}}}); err != nil {
		return stopOn(err)
	}
	root := filepath.Join(s.Handoff, "eval")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return Outcome{}, err
	}
	sum := &EvalSummary{Total: total, Skipped: skipped}
	counts := map[[2]string]*EvalTaskSummary{}
	for _, t := range suite.Tasks {
		for _, c := range []string{EvalCandidate, EvalNone} {
			ts := EvalTaskSummary{Task: t.ID, Config: c}
			sum.Tasks = append(sum.Tasks, ts)
		}
	}
	for i := range sum.Tasks {
		counts[[2]string{sum.Tasks[i].Task, sum.Tasks[i].Config}] = &sum.Tasks[i]
	}
	n := 0
loop:
	for rep := 1; rep <= suite.Repeats; rep++ {
		for _, t := range suite.Tasks {
			order := []string{EvalCandidate, EvalNone}
			if rep%2 == 0 {
				order = []string{EvalNone, EvalCandidate}
			}
			for _, cfg := range order {
				if r.sink.Cancelled() || r.ctx.Err() != nil {
					return Outcome{Launched: true}, nil
				}
				left := s.Eval.MaxCostUSD - sum.CostUSD
				if left < suite.Caps.CostUSD {
					sum.StoppedBy = EvalStoppedCostCap
					log(fmt.Sprintf("eval: stopped: $%.2f left of $%.2f, a run may spend $%.2f", left, s.Eval.MaxCostUSD, suite.Caps.CostUSD), "warn")
					break loop
				}
				n++
				rec, fatal := r.evalOne(suite, t, cfg, rep, n, artifact, filepath.Join(root, fmt.Sprintf("%03d", n)), sum.CostUSD)
				if r.sink.Cancelled() || r.ctx.Err() != nil {
					return Outcome{Launched: true}, nil
				}
				sum.CostUSD += rec.CostUSD + rec.JudgeCostUSD
				sum.Runs++
				c := counts[[2]string{t.ID, cfg}]
				c.Runs++
				if rec.Passed {
					c.Passed++
				}
				line := fmt.Sprintf("eval: run %d/%d %s %s #%d: %s, %d turn(s), $%.2f", n, total, t.ID, cfg, rep, passWord(rec.Passed), rec.Turns, rec.CostUSD+rec.JudgeCostUSD)
				if rec.Error != "" {
					line += " (" + rec.Error + ")"
				}
				if err := r.emit(Event{Kind: EventEval, Eval: &EvalEvent{Record: rec}, Lines: []LogLine{guarded(line, "info")}}); err != nil {
					return stopOn(err)
				}
				if fatal != nil {
					return Outcome{}, fatal
				}
			}
		}
	}
	doneLine := fmt.Sprintf("eval: %d of %d runs, $%.2f", sum.Runs, sum.Total, sum.CostUSD)
	if sum.StoppedBy == EvalStoppedCostCap {
		doneLine += ", stopped at the cost cap"
	}
	if err := r.emit(Event{Kind: EventEval, Eval: &EvalEvent{Summary: sum}}); err != nil {
		return stopOn(err)
	}
	_ = r.emit(Event{Kind: EventDone, Done: &Done{State: "completed", Line: doneLine}})
	return Outcome{Launched: true}, nil
}

func passWord(ok bool) string {
	if ok {
		return "PASS"
	}
	return "FAIL"
}

// evalOne is one run: workspace, agent, grade. A non-nil error ends the
// job (the key was refused).
func (r *run) evalOne(suite *evalSuite, t evalTask, cfg string, rep, n int, artifact, dir string, spent float64) (*EvalRecord, error) {
	s := r.spec
	rec := &EvalRecord{N: n, Task: t.ID, Config: cfg, Repeat: rep, Asserts: []EvalAssert{}}
	failAll := func(why string) *EvalRecord {
		for _, a := range t.Assert {
			rec.Asserts = append(rec.Asserts, EvalAssert{Type: a.Type, Error: why})
		}
		return rec
	}
	ws, conf, state := filepath.Join(dir, "ws"), filepath.Join(dir, "config"), filepath.Join(dir, "state")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		rec.Error = "setup: " + err.Error()
		return failAll("setup"), nil
	}
	if err := copyEvalTree(t.fixtureAbs, ws); err != nil {
		rec.Error = "fixture: " + err.Error()
		return failAll("setup"), nil
	}
	if err := os.MkdirAll(conf, 0o700); err != nil {
		rec.Error = "setup: " + err.Error()
		return failAll("setup"), nil
	}
	var readOnly []string
	if cfg == EvalCandidate {
		skills := filepath.Join(conf, "skills")
		if err := copyEvalTree(artifact, filepath.Join(skills, s.Eval.Name)); err != nil {
			rec.Error = "artifact: " + err.Error()
			return failAll("setup"), nil
		}
		readOnly = append(readOnly, skills)
	}
	before, err := evalTreeFiles(ws)
	if err != nil {
		rec.Error = "setup: " + err.Error()
		return failAll("setup"), nil
	}
	budget := suite.Caps.CostUSD
	if left := s.Eval.MaxCostUSD - spent; left < budget {
		budget = left
	}
	cred := agentadapter.Credential{Mode: agentadapter.APIKey, Key: r.host.Credential.Key, ConfigDir: conf}
	var installed *Proc
	started := time.Now()
	res, err := git.StartReviewAgent(git.ReviewAgentOpts{
		Eval:         true,
		Adapter:      r.host.AgentAdapter(),
		Model:        s.Model,
		Worktrees:    []string{ws},
		ReadOnly:     readOnly,
		Credential:   cred,
		StateDir:     state,
		DenyRead:     r.host.DenyRead(),
		DenyWrite:    r.host.DenyWrite,
		CgroupFD:     r.host.CgroupFD,
		Cwd:          ws,
		LogDir:       dir,
		Prompt:       t.Prompt,
		MaxTurns:     suite.Caps.Turns,
		MaxBudgetUSD: budget,
		TextLimit:    evalAgentTextLimit,
		Wall:         time.Duration(suite.Caps.WallSec) * time.Second,
		StripEnv:     s.StripEnv,
		Register: func(cmd *exec.Cmd) func() error {
			proc := &Proc{Cmd: cmd, Group: true}
			if !r.sink.Track(proc) {
				git.KillReviewProcess(cmd)
				return proc.Reap
			}
			installed = proc
			return proc.Reap
		},
	})
	if installed != nil {
		r.sink.Untrack(installed)
	}
	rec.WallMs = time.Since(started).Milliseconds()
	if err != nil {
		rec.Error = "agent: " + err.Error()
		return failAll("agent"), nil
	}
	rec.Turns, rec.CostUSD = res.End.NumTurns, res.End.TotalCostUSD
	for _, mc := range res.End.CostByModel {
		rec.InputTokens += mc.InputTokens
		rec.OutputTokens += mc.OutputTokens
	}
	switch {
	case res.End.AuthFailed:
		rec.Error = "agent_auth: " + r.redactKey(res.End.Message)
		return failAll("agent"), errors.New(rec.Error)
	case res.Deadline:
		rec.Error = "wall"
	case res.End.IsError:
		rec.Error = clip(r.redactKey(res.End.Message), evalMaxReason)
		if rec.Error == "" {
			rec.Error = "the agent reported an error"
		}
	}
	if r.sink.Cancelled() || r.ctx.Err() != nil {
		return rec, nil
	}
	after, err := evalTreeFiles(ws)
	if err != nil {
		return failAll("workspace: " + err.Error()), nil
	}
	changed := evalChanged(before, after)
	reply := clip(strings.TrimSpace(res.Text), evalMaxReply)
	rec.Passed = true
	for _, a := range t.Assert {
		var out EvalAssert
		switch a.Type {
		case evalAssertCommand:
			out = r.evalCommand(ws, a)
		case evalAssertDiffMax:
			out = EvalAssert{Type: a.Type, Pass: len(changed) <= a.max, Reason: fmt.Sprintf("%d file(s) changed", len(changed))}
		case evalAssertPresent, evalAssertAbsent:
			out = evalRegex(ws, a)
		case evalAssertRubric:
			left := s.Eval.MaxCostUSD - spent - rec.CostUSD
			if left < evalJudgeMinBudget {
				out = EvalAssert{Type: a.Type, Error: evalAssertErrQuota}
				break
			}
			var cost float64
			out, cost = r.evalJudge(a, t.Prompt, reply, evalDiffText(changed, t.fixtureAbs, ws, before, after))
			rec.JudgeCostUSD += cost
		}
		out.Reason = clip(r.redactKey(out.Reason), evalMaxReason)
		out.Error = clip(r.redactKey(out.Error), evalMaxReason)
		if !out.Pass {
			rec.Passed = false
		}
		rec.Asserts = append(rec.Asserts, out)
	}
	return rec, nil
}

// redactKey removes the host key from text bound for an event.
func (r *run) redactKey(s string) string {
	if k := r.host.Credential.Key; k != "" {
		s = strings.ReplaceAll(s, k, "[redacted]")
	}
	return s
}

// evalCommand runs a command assertion in the verify sandbox.
func (r *run) evalCommand(ws string, a evalAssert) EvalAssert {
	want := 0
	if a.ExpectExit != nil {
		want = *a.ExpectExit
	}
	out := EvalAssert{Type: a.Type}
	code, tail, err := r.host.RunEvalCommand(r.ctx, ws, a.Run, func(line, level string) { r.log(line, level, "DefectDrainer") })
	if err != nil {
		out.Error = err.Error()
		return out
	}
	out.Pass = code == want
	out.Reason = fmt.Sprintf("exit %d (want %d)", code, want)
	if !out.Pass && tail != "" {
		out.Reason += ": " + lastLine(tail)
	}
	return out
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	return s
}

// evalRegex is regex-present or regex-absent on one file of ws. A missing
// file, or one that is no regular file, counts as no match.
func evalRegex(ws string, a evalAssert) EvalAssert {
	out := EvalAssert{Type: a.Type}
	p := filepath.Join(ws, filepath.FromSlash(a.File))
	match := false
	if noLinkBelow(ws, p) == nil {
		if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() && linkCount(fi) == 1 {
			if fi.Size() > evalMaxRegexFile {
				out.Error = "file over 1 MiB"
				return out
			}
			if b, err := os.ReadFile(p); err == nil {
				match = a.re.Match(b)
			}
		}
	}
	if a.Type == evalAssertPresent {
		out.Pass = match
	} else {
		out.Pass = !match
	}
	if match {
		out.Reason = a.File + ": matches"
	} else {
		out.Reason = a.File + ": no match"
	}
	return out
}

// RunEvalCommand runs command in dir in the verify sandbox, with no
// network, and returns its exit code and output tail. err is set when it
// could not run at all (no sandbox, a signal, the timeout): no result.
func (h Host) RunEvalCommand(ctx context.Context, dir, command string, onLog VerifyLog) (int, string, error) {
	cctx, cancel := context.WithTimeout(ctx, evalCommandTimeout)
	defer cancel()
	var proc verifyProc
	switch {
	case h.Verify == nil && h.UnsandboxedVerify:
		cmd := exec.CommandContext(cctx, "sh", "-c", command)
		cmd.Dir = dir
		cmd.Env = mergeVerifyEnv(nil, nil)
		proc = verifyProc{cmd: cmd}
	case h.Verify == nil:
		return 0, "", errors.New(VerifySkippedSandboxUnavailable)
	default:
		if onLog == nil {
			onLog = func(string, string) {}
		}
		hn := h
		hn.AllowedDomains = nil
		box, err := h.Verify.openLayout(hn, nil, []string{dir}, nil, nil, onLog)
		if err != nil {
			return 0, "", errors.New(VerifySkippedSandboxUnavailable)
		}
		defer box.close()
		proc, err = box.command(cctx, command, dir)
		if err != nil {
			return 0, "", errors.New(VerifySkippedSandboxUnavailable)
		}
	}
	var out cappedBuffer
	proc.cmd.Stdout = &out
	proc.cmd.Stderr = &out
	err := proc.run()
	if proc.reached != nil && !proc.reached() && ctx.Err() == nil {
		return 0, "", errors.New(VerifySkippedSandboxUnavailable)
	}
	if cctx.Err() == context.DeadlineExceeded {
		return 0, "", errors.New("timeout")
	}
	if err == nil {
		return 0, tailOutput(out.buf.String()), nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ProcessState != nil {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 0, "", errors.New("killed by " + UnixSignalName(ws.Signal()))
		}
		return ee.ExitCode(), tailOutput(out.buf.String()), nil
	}
	return 0, "", err
}

// ValidEvalPath reports a suite or artifact path the worker reads: clean,
// relative, inside the repo.
func ValidEvalPath(p string) bool { return len(p) <= 512 && cleanRel(p) }
