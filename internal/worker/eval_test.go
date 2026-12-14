package worker

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	dexec "github.com/more-than-code/defect-drainer-worker/exec"
	"github.com/more-than-code/defect-drainer-worker/git"
	"github.com/more-than-code/defect-drainer-worker/workerproto"
)

const evalKey = "sk-ant-test-eval-0123456789abcdef"

const evalPolicy = defaultPolicy + "allow_eval = true\n"

// evalAgent fixes pager.js only when the skill is installed (cwd is the
// run's workspace).
const evalAgent = `if [ -f "$CLAUDE_CONFIG_DIR/skills/demo/SKILL.md" ]; then
  echo 'var pages = Math.ceil(total / size)' > pager.js
else
  echo 'var pages = total / size' > pager.js
  echo extra > extra.js
fi
printf '%s\n' '{"type":"assistant","message":{"content":[{"type":"text","text":"Fixed."}]}}'
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"num_turns":2,"session_id":"023759b8-8496-44f8-9ef8-e6fb4e1e08e4","result":"Fixed.","total_cost_usd":0.05}'
exit 0
`

const evalSuiteJSON = `{"schema": 1, "repeats": 1, "caps": {"turns": 5, "wall_sec": 60, "cost_usd": 0.5}, "network": [], "baselines": ["none"],
 "tasks": [{"id": "pager", "fixture": "fixtures/pager/", "prompt": "Fix the page count.",
  "assert": [{"type": "command", "run": "grep -q ceil pager.js"}, {"type": "diff-files-max", "value": 1}, {"type": "llm-rubric", "value": "Only the count changed."}]}]}`

// pushEvalSuite adds the suite, a fixture and the skill to the test origin.
func pushEvalSuite(t *testing.T, tmp string) {
	t.Helper()
	src := filepath.Join(tmp, "src")
	writeFile(t, filepath.Join(src, "evals/demo/suite.json"), evalSuiteJSON, 0o644)
	writeFile(t, filepath.Join(src, "evals/demo/fixtures/pager/pager.js"), "var pages = total / size\n", 0o644)
	writeFile(t, filepath.Join(src, "skills/demo/SKILL.md"), "---\nname: demo\n---\nBe careful.\n", 0o644)
	for _, args := range [][]string{{"add", "."}, {"commit", "-q", "-m", "suite"}, {"push", "-q", filepath.Join(tmp, "origin", "app.git"), "main"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = src
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

func evalJobSpec(jobID string) dexec.JobSpec {
	return dexec.JobSpec{
		JobID: jobID, Kind: dexec.KindEval, ProjectID: "app1", Label: jobID, Mode: dexec.ModeFresh, Model: "sonnet",
		Worktrees: []git.WorktreeBinding{{Repo: "app", RepoURL: testRepo, BaseSource: "origin", BaseBranch: "main"}},
		Project:   dexec.ProjectSettings{Sandbox: "strict", RepoEntries: []dexec.RepoEntry{{Name: "app", URL: testRepo, BaseSource: "origin", BaseBranch: "main"}}},
		Eval: &dexec.EvalSpec{Suite: "evals/demo/suite.json", Artifact: "skills/demo", Name: "demo", MaxCostUSD: 5,
			JudgePrice: dexec.EvalPrice{InputPerMTokUSD: 3, OutputPerMTokUSD: 15}},
	}
}

func TestEvalJobRunsOnTheWorker(t *testing.T) {
	judge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != evalKey {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"content": []map[string]string{{"type": "text", "text": `{"pass": true, "reason": "fine"}`}},
			"usage":   map[string]int{"input_tokens": 100, "output_tokens": 10},
		})
	}))
	defer judge.Close()
	h := newHarness(t, harnessOpts{policy: evalPolicy, secrets: "ANTHROPIC_API_KEY=" + evalKey + "\n", agent: evalAgent, evalAPI: judge.URL, noStart: true})
	pushEvalSuite(t, h.tmp)
	h.start(Timing{})
	hello := mustDecode[workerproto.Hello](h.fs, h.fs.frames(workerproto.TypeHello)[0].raw)
	if !slices.Contains(hello.Capabilities, workerproto.CapEvalV1) || !hello.Policy.AllowEval {
		t.Fatalf("hello caps %v, allow_eval %v", hello.Capabilities, hello.Policy.AllowEval)
	}
	spec := evalJobSpec("bjob_eval_run1")
	h.offerJob(spec, nil)
	d := h.waitDone(spec.JobID, 30*time.Second)
	if d.State != "completed" || !strings.HasPrefix(d.Line, "eval: 2 of 2 runs") {
		t.Fatalf("done %+v\n%s", d, h.log.String())
	}
	var recs []*dexec.EvalRecord
	var sum *dexec.EvalSummary
	for _, e := range h.fs.jobEvents(spec.JobID) {
		if e.Kind == dexec.EventEval && e.Eval != nil {
			if e.Eval.Record != nil {
				recs = append(recs, e.Eval.Record)
			}
			if e.Eval.Summary != nil {
				sum = e.Eval.Summary
			}
		}
	}
	if len(recs) != 2 || sum == nil || sum.Runs != 2 {
		t.Fatalf("records %+v summary %+v", recs, sum)
	}
	for _, r := range recs {
		if r.Passed != (r.Config == dexec.EvalCandidate) {
			t.Errorf("run %d %s: passed %v, asserts %+v", r.N, r.Config, r.Passed, r.Asserts)
		}
		if r.Asserts[0].Error != "" {
			t.Errorf("command assertion: %+v", r.Asserts[0])
		}
	}
	// The command ran in the (fake) verify sandbox, in the run's workspace.
	b, _ := os.ReadFile(h.bwrapLog)
	if !strings.Contains(string(b), "grep -q ceil pager.js") || !strings.Contains(string(b), "/eval/001/ws") {
		t.Fatalf("bwrap log:\n%s", b)
	}
	raw, _ := json.Marshal(h.fs.jobEvents(spec.JobID))
	if strings.Contains(string(raw), evalKey) || strings.Contains(h.log.String(), evalKey) {
		t.Fatal("key in events or the worker log")
	}
	// No git token with write access was asked for.
	for _, m := range h.fs.mints() {
		if m.access != workerproto.GitAccessRead {
			t.Fatalf("mint %+v", m)
		}
	}
}

func TestEvalDeclines(t *testing.T) {
	t.Run("policy off", func(t *testing.T) {
		h := newHarness(t, harnessOpts{secrets: "ANTHROPIC_API_KEY=" + evalKey + "\n"})
		if d := h.w.applyPolicy(evalJobSpec("bjob_eval_off"), "", "", ""); d.reason != workerproto.DeclinePolicyDenied || d.detail != workerproto.DetailEvalOff {
			t.Fatalf("%+v", d)
		}
	})
	t.Run("no key", func(t *testing.T) {
		h := newHarness(t, harnessOpts{policy: evalPolicy})
		if d := h.w.applyPolicy(evalJobSpec("bjob_eval_nokey"), "", "", ""); d.reason != workerproto.DeclinePolicyDenied || d.detail != workerproto.DetailEvalNeedsKey {
			t.Fatalf("%+v", d)
		}
	})
	h := newHarness(t, harnessOpts{policy: evalPolicy, secrets: "ANTHROPIC_API_KEY=" + evalKey + "\n"})
	if d := h.w.applyPolicy(evalJobSpec("bjob_eval_ok"), "", "", ""); d.reason != "" || len(d.domains) != 0 {
		t.Fatalf("good spec: %+v", d)
	}
	bad := map[string]func(*dexec.JobSpec){
		"branch":  func(s *dexec.JobSpec) { s.Worktrees[0].Branch = "dd/x/app" },
		"model":   func(s *dexec.JobSpec) { s.Model = "" },
		"two":     func(s *dexec.JobSpec) { s.Worktrees = append(s.Worktrees, s.Worktrees[0]) },
		"suite":   func(s *dexec.JobSpec) { s.Eval.Suite = "../x.json" },
		"name":    func(s *dexec.JobSpec) { s.Eval.Name = "Demo Skill" },
		"cost":    func(s *dexec.JobSpec) { s.Eval.MaxCostUSD = 500 },
		"price":   func(s *dexec.JobSpec) { s.Eval.JudgePrice.OutputPerMTokUSD = 0 },
		"defects": func(s *dexec.JobSpec) { s.DefectIDs = []string{testDefect} },
		"verify": func(s *dexec.JobSpec) {
			s.Project.VerifyCommands = []dexec.VerifyCommand{{Repo: "app", Command: "make"}}
		},
		"mode":     func(s *dexec.JobSpec) { s.Mode = dexec.ModeResume },
		"no eval":  func(s *dexec.JobSpec) { s.Eval = nil },
		"fix eval": func(s *dexec.JobSpec) { *s = fixSpec(s.JobID); s.Eval = &dexec.EvalSpec{} },
	}
	for name, mutate := range bad {
		spec := evalJobSpec("bjob_eval_bad")
		mutate(&spec)
		if d := h.w.applyPolicy(spec, "", "", ""); d.reason != workerproto.DeclineBadSpec {
			t.Errorf("%s: %+v", name, d)
		}
	}
}
