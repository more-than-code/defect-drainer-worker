package exec

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/more-than-code/defect-drainer-worker/agentadapter"
	"github.com/more-than-code/defect-drainer-worker/agentadapter/claude"
	"github.com/more-than-code/defect-drainer-worker/git"
)

const evalTestKey = "sk-test-eval-key-0123456789"

func writeFile(t *testing.T, p, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// evalRepo lays out a repo with one suite, one fixture and one skill.
func evalRepo(t *testing.T, suite string) string {
	t.Helper()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "evals/demo/suite.json"), suite)
	writeFile(t, filepath.Join(root, "evals/demo/fixtures/bug/pager.js"), "var pages = total / size\n")
	writeFile(t, filepath.Join(root, "evals/demo/fixtures/bug/other.js"), "keep\n")
	writeFile(t, filepath.Join(root, "skills/demo/SKILL.md"), "---\nname: demo\n---\nBe careful.\n")
	return root
}

const evalTestSuite = `{
  "schema": 1, "artifact": "skill:demo", "model": "<pinned model id>", "repeats": 2,
  "caps": {"turns": 5, "wall_sec": 60, "cost_usd": 0.5},
  "network": [], "baselines": ["none", "previous"],
  "tasks": [{
    "id": "bug", "fixture": "fixtures/bug/", "prompt": "Fix the page count.",
    "assert": [
      {"type": "command", "run": "grep -q ceil pager.js", "expect_exit": 0},
      {"type": "diff-files-max", "value": 1},
      {"type": "regex-present", "file": "pager.js", "value": "Math\\.ceil\\(total / size\\)"},
      {"type": "regex-absent", "file": "other.js", "value": "changed"},
      {"type": "llm-rubric", "value": "Only the page count changed."}
    ]
  }]
}`

// fakeEvalClaude is a claude CLI that fixes pager.js only when the skill is
// installed in its config dir, and records each run's argv.
func fakeEvalClaude(t *testing.T, argvDir string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "fake-claude")
	script := `#!/bin/sh
n=$(ls '` + argvDir + `' | wc -l)
for a in "$@"; do printf '%s\n' "$a"; done > '` + argvDir + `'/argv-$n
if [ -f "$CLAUDE_CONFIG_DIR/skills/demo/SKILL.md" ]; then
  echo 'var pages = Math.ceil(total / size)' > pager.js
else
  echo 'var pages = total / size + 1' > pager.js
  echo changed > other.js
fi
printf '%s\n' '{"type":"assistant","message":{"content":[{"type":"text","text":"Done. I assumed sizes are positive."}]}}'
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"num_turns":3,"session_id":"023759b8-8496-44f8-9ef8-e6fb4e1e08e4","result":"Done.","total_cost_usd":0.1,"modelUsage":{"m":{"costUSD":0.1,"inputTokens":1000,"outputTokens":200,"canonicalModel":"sonnet"}}}'
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// fakeJudge passes a run whose changed files hold Math.ceil and no other.js.
func fakeJudge(t *testing.T, calls *int, mu *sync.Mutex) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		*calls++
		mu.Unlock()
		if r.URL.Path != "/v1/messages" || r.Header.Get("x-api-key") != evalTestKey || r.Header.Get("anthropic-version") == "" {
			http.Error(w, "bad", http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		pass := strings.Contains(string(body), "Math.ceil") && !strings.Contains(string(body), "other.js")
		verdict, _ := json.Marshal(map[string]any{"pass": pass, "reason": "looked at it"})
		_ = json.NewEncoder(w).Encode(map[string]any{
			"content": []map[string]string{{"type": "text", "text": "```json\n" + string(verdict) + "\n```"}},
			"usage":   map[string]int{"input_tokens": 1000, "output_tokens": 100},
		})
	}))
}

func evalSpec(root string) JobSpec {
	return JobSpec{
		JobID: "bjob_eval1", Kind: KindEval, Mode: ModeFresh, Label: "bjob_eval1", Model: "sonnet",
		Handoff:   filepath.Join(root, "..", filepath.Base(root)+"-handoff"),
		Worktrees: []git.WorktreeBinding{{Repo: "sf", WorktreeAbs: root}},
		Eval: &EvalSpec{
			Suite: "evals/demo/suite.json", Artifact: "skills/demo", Name: "demo", MaxCostUSD: 5,
			JudgePrice: EvalPrice{InputPerMTokUSD: 3, OutputPerMTokUSD: 15},
		},
	}
}

func evalHost(t *testing.T, bin, judge string) Host {
	return Host{
		DataRoot:          t.TempDir(),
		Adapter:           claude.New(claude.Config{Bin: bin}),
		Credential:        agentadapter.Credential{Mode: agentadapter.APIKey, Key: evalTestKey},
		PerJobConfigDir:   true,
		UnsandboxedVerify: true,
		EvalAPIBase:       judge,
	}
}

func evalEvents(sink *recordingSink) (recs []*EvalRecord, sum *EvalSummary, done *Done) {
	for _, e := range sink.events {
		switch {
		case e.Kind == EventEval && e.Eval.Record != nil:
			recs = append(recs, e.Eval.Record)
		case e.Kind == EventEval && e.Eval.Summary != nil:
			sum = e.Eval.Summary
		case e.Kind == EventDone:
			done = e.Done
		}
	}
	return
}

func TestEvalRunsGradesAndSummarises(t *testing.T) {
	root := evalRepo(t, evalTestSuite)
	argvDir := t.TempDir()
	var calls int
	var mu sync.Mutex
	judge := fakeJudge(t, &calls, &mu)
	defer judge.Close()
	spec := evalSpec(root)
	if err := os.MkdirAll(spec.Handoff, 0o755); err != nil {
		t.Fatal(err)
	}
	sink := &recordingSink{}
	out, err := Start(context.Background(), evalHost(t, fakeEvalClaude(t, argvDir), judge.URL), spec, sink, Hooks{})
	if err != nil || !out.Launched {
		t.Fatalf("Start = %+v, %v", out, err)
	}
	recs, sum, done := evalEvents(sink)
	if len(recs) != 4 || sum == nil || done == nil || done.State != "completed" {
		t.Fatalf("records %d, summary %+v, done %+v", len(recs), sum, done)
	}
	// Order alternates by repeat: candidate first on odd repeats.
	order := []string{recs[0].Config, recs[1].Config, recs[2].Config, recs[3].Config}
	if strings.Join(order, ",") != "candidate,none,none,candidate" {
		t.Fatalf("order %v", order)
	}
	for _, r := range recs {
		want := r.Config == EvalCandidate
		if r.Passed != want {
			t.Errorf("run %d (%s) passed=%v asserts=%+v", r.N, r.Config, r.Passed, r.Asserts)
		}
		if len(r.Asserts) != 5 || r.Turns != 3 || r.CostUSD != 0.1 || r.InputTokens != 1000 || r.OutputTokens != 200 {
			t.Errorf("run %d = %+v", r.N, r)
		}
		// 1000 in at $3/M + 100 out at $15/M.
		if r.JudgeCostUSD < 0.0044 || r.JudgeCostUSD > 0.0046 {
			t.Errorf("judge cost %v", r.JudgeCostUSD)
		}
		for _, a := range r.Asserts {
			if a.Error != "" {
				t.Errorf("run %d %s error %q", r.N, a.Type, a.Error)
			}
		}
	}
	if sum.Runs != 4 || sum.Total != 4 || sum.StoppedBy != "" || len(sum.Skipped) != 1 || sum.Skipped[0] != "previous" {
		t.Fatalf("summary %+v", sum)
	}
	for _, ts := range sum.Tasks {
		want := 0
		if ts.Config == EvalCandidate {
			want = 2
		}
		if ts.Runs != 2 || ts.Passed != want {
			t.Errorf("task summary %+v", ts)
		}
	}
	if calls != 4 {
		t.Errorf("judge calls %d", calls)
	}
	// Every run: a fresh config dir, the caps on argv, never a resume.
	argvs, _ := os.ReadDir(argvDir)
	if len(argvs) != 4 {
		t.Fatalf("argv files %d", len(argvs))
	}
	b, _ := os.ReadFile(filepath.Join(argvDir, argvs[0].Name()))
	argv := string(b)
	for _, want := range []string{"--max-turns\n5\n", "--max-budget-usd\n0.50\n", "--model\nsonnet\n"} {
		if !strings.Contains(argv, want) {
			t.Errorf("argv lacks %q:\n%s", want, argv)
		}
	}
	if strings.Contains(argv, "--resume") || strings.Contains(argv, evalTestKey) {
		t.Errorf("argv:\n%s", argv)
	}
	raw, _ := json.Marshal(sink.events)
	if strings.Contains(string(raw), evalTestKey) {
		t.Fatal("key in events")
	}
	// The workspace never holds the agent log.
	if _, err := os.Stat(filepath.Join(spec.Handoff, "eval", "001", "ws", "agent.log")); err == nil {
		t.Error("agent.log in the workspace")
	}
}

func TestEvalStopsAtTheCostCap(t *testing.T) {
	root := evalRepo(t, evalTestSuite)
	var calls int
	var mu sync.Mutex
	judge := fakeJudge(t, &calls, &mu)
	defer judge.Close()
	spec := evalSpec(root)
	// One run fits ($0.1045 spent); the second would need the suite's
	// $0.50 cap of the $0.4955 left.
	spec.Eval.MaxCostUSD = 0.6
	_ = os.MkdirAll(spec.Handoff, 0o755)
	sink := &recordingSink{}
	if _, err := Start(context.Background(), evalHost(t, fakeEvalClaude(t, t.TempDir()), judge.URL), spec, sink, Hooks{}); err != nil {
		t.Fatal(err)
	}
	recs, sum, done := evalEvents(sink)
	if len(recs) != 1 || sum == nil || sum.StoppedBy != EvalStoppedCostCap || sum.Runs != 1 {
		t.Fatalf("records %d summary %+v", len(recs), sum)
	}
	if done == nil || done.State != "completed" || !strings.Contains(done.Line, "cost cap") {
		t.Fatalf("done %+v", done)
	}
	// The run's own budget is what was left, not the suite's cap.
	if recs[0].N != 1 {
		t.Fatalf("rec %+v", recs[0])
	}
}

func TestEvalBadSuiteFailsTheRun(t *testing.T) {
	cases := map[string]string{
		"schema":   `{"schema": 2}`,
		"network":  strings.Replace(evalTestSuite, `"network": []`, `"network": ["example.com"]`, 1),
		"type":     strings.Replace(evalTestSuite, `"diff-files-max"`, `"javascript"`, 1),
		"regex":    strings.Replace(evalTestSuite, `Math\\.ceil\\(total / size\\)`, `(?<=x)`, 1),
		"fixture":  strings.Replace(evalTestSuite, `fixtures/bug/`, `../../outside/`, 1),
		"repeats":  strings.Replace(evalTestSuite, `"repeats": 2`, `"repeats": 9`, 1),
		"cost":     strings.Replace(evalTestSuite, `"cost_usd": 0.5`, `"cost_usd": 50`, 1),
		"rubrics":  strings.Replace(evalTestSuite, `{"type": "diff-files-max", "value": 1}`, `{"type": "llm-rubric", "value": "x"}`, 1),
		"baseline": strings.Replace(evalTestSuite, `"previous"`, `"main"`, 1),
	}
	for name, suite := range cases {
		t.Run(name, func(t *testing.T) {
			root := evalRepo(t, suite)
			spec := evalSpec(root)
			_ = os.MkdirAll(spec.Handoff, 0o755)
			_, err := Start(context.Background(), evalHost(t, fakeEvalClaude(t, t.TempDir()), "http://127.0.0.1:1"), spec, &recordingSink{}, Hooks{})
			var se *EvalSuiteError
			if !errors.As(err, &se) || !strings.HasPrefix(err.Error(), "bad_suite: ") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestEvalRefusesSymlinkedFixture(t *testing.T) {
	root := evalRepo(t, evalTestSuite)
	if err := os.Symlink("/etc/passwd", filepath.Join(root, "evals/demo/fixtures/bug/link")); err != nil {
		t.Fatal(err)
	}
	spec := evalSpec(root)
	_ = os.MkdirAll(spec.Handoff, 0o755)
	sink := &recordingSink{}
	if _, err := Start(context.Background(), evalHost(t, fakeEvalClaude(t, t.TempDir()), "http://127.0.0.1:1"), spec, sink, Hooks{}); err != nil {
		t.Fatal(err)
	}
	recs, _, _ := evalEvents(sink)
	if len(recs) == 0 || recs[0].Passed || !strings.HasPrefix(recs[0].Error, "fixture: ") {
		t.Fatalf("records %+v", recs)
	}
}

func TestEvalNeedsAnAPIKey(t *testing.T) {
	root := evalRepo(t, evalTestSuite)
	spec := evalSpec(root)
	h := evalHost(t, fakeEvalClaude(t, t.TempDir()), "")
	h.Credential = agentadapter.Credential{Mode: agentadapter.Subscription}
	if _, err := Start(context.Background(), h, spec, &recordingSink{}, Hooks{}); err == nil || !strings.HasPrefix(err.Error(), "policy_denied: ") {
		t.Fatalf("err = %v", err)
	}
}

func TestEvalCommandWithoutSandboxIsAnError(t *testing.T) {
	h := Host{}
	_, _, err := h.RunEvalCommand(context.Background(), t.TempDir(), "true", nil)
	if err == nil || err.Error() != VerifySkippedSandboxUnavailable {
		t.Fatalf("err = %v", err)
	}
}

func TestParseJudge(t *testing.T) {
	for in, want := range map[string]bool{
		`{"pass": true, "reason": "ok"}`:         true,
		"Sure.\n```json\n{\"pass\": false}\n```": false,
	} {
		v, ok := parseJudge(in)
		if !ok || v.Pass != want {
			t.Errorf("%q = %+v %v", in, v, ok)
		}
	}
	for _, in := range []string{"", "pass", `{"pass": "yes"}`, `{"reason": "x"}`} {
		if _, ok := parseJudge(in); ok {
			t.Errorf("%q parsed", in)
		}
	}
}

func TestEvalChangedLeavesOutTheCache(t *testing.T) {
	before := map[string]string{"a": "1", "b": "2"}
	after := map[string]string{"a": "1", "b": "3", "c": "4"}
	if got := strings.Join(evalChanged(before, after), ","); got != "b,c" {
		t.Fatalf("changed %s", got)
	}
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, ".cache/npm/x"), "y")
	writeFile(t, filepath.Join(dir, "src/.cache/z"), "y")
	files, err := evalTreeFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := files[".cache/npm/x"]; ok || len(files) != 1 {
		t.Fatalf("files %v", files)
	}
	// A second hard link is never read: its bytes may be another file's.
	writeFile(t, filepath.Join(dir, "a.txt"), "secret")
	if err := os.Link(filepath.Join(dir, "a.txt"), filepath.Join(dir, "b.txt")); err != nil {
		t.Fatal(err)
	}
	files, _ = evalTreeFiles(dir)
	if files["b.txt"] != "special" || evalFileText(dir, "b.txt", files["b.txt"]) != "(special)" {
		t.Fatalf("hard link read: %v", files)
	}
}
