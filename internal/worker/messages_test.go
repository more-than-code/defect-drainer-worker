package worker

import (
	"context"
	"encoding/json"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	dexec "github.com/more-than-code/defect-drainer-worker/exec"
	"github.com/more-than-code/defect-drainer-worker/internal/cgroup"
	"github.com/more-than-code/defect-drainer-worker/workerproto"
)

// §21: an interactive job asks, waits, gets the answer through a message
// control at the turn boundary, and finishes. The agent's messages come
// back as message events, their images as blobs.
func TestInteractiveJobAsksAndGetsAnAnswer(t *testing.T) {
	fixture := claudeFixture(t, "c1-basic")
	agent := "n=$(cat .iter 2>/dev/null || echo 0); n=$((n+1)); echo $n > .iter\n" +
		"if [ $n = 1 ]; then\n" +
		"  grep -q 'This job is interactive' MESSAGES.md || exit 4\n" +
		"  printf '{\"text\":\"Which button do you mean?\",\"ask\":true}\\n' >> OUTBOX.jsonl\n" +
		"  cat '" + fixture + "'; exit 0\nfi\n" +
		"grep -q 'the blue one' INBOX.md || exit 3\n" +
		"grep -q 'answered' \"$HOME/../argv.log\" 2>/dev/null; \n" +
		fixArtifacts(testDefect) +
		"printf '{\"text\":\"Fixed the blue button.\",\"images\":[\"fix-evidence/" + testDefect + "/fix-01.png\"],\"links\":[{\"url\":\"javascript:alert(1)\"}]}\\n' >> OUTBOX.jsonl\n" +
		"cat '" + fixture + "'\nexit 0\n"
	h := newHarness(t, harnessOpts{agent: agent})
	id := "bjob_ask1"
	spec := fixSpec(id)
	spec.Caps.AgentMaxIters = 3
	spec.Messaging = &dexec.MessagingSpec{Autonomy: dexec.AutonomyInteractive, AskTimeoutSec: 60}
	h.offerJob(spec, nil)

	var ask *dexec.AgentMessage
	eventually(t, 60*time.Second, "the agent's question", func() bool {
		for _, e := range h.fs.jobEvents(id) {
			if e.Message != nil && e.Message.Ask {
				ask = e.Message
			}
		}
		return ask != nil
	})
	if ask.Text != "Which button do you mean?" {
		t.Fatalf("ask = %+v", ask)
	}
	eventually(t, 30*time.Second, "waiting event", func() bool {
		for _, e := range h.fs.jobEvents(id) {
			if e.Waiting != nil && e.Waiting.Until != "" {
				return true
			}
		}
		return false
	})
	r := h.controlAndWait(id, "rq_msg1", dexec.Control{Kind: dexec.ControlMessage, Messages: []dexec.InboxMessage{
		{ID: "jmsg_1", Author: "Joe", Text: "the blue one, on the totals page"},
	}}, 1)
	if !r.OK {
		t.Fatalf("message control %+v", r)
	}
	d := h.waitDone(id, 60*time.Second)
	events := h.fs.jobEvents(id)
	if d.State != "completed" {
		t.Fatalf("done = %+v\n%s", d, joinLines(events))
	}
	var delivered, answered bool
	var final *dexec.AgentMessage
	for _, e := range events {
		if e.Delivered != nil && len(e.Delivered.IDs) == 1 && e.Delivered.IDs[0] == "jmsg_1" {
			delivered = true
		}
		if e.Waiting != nil && e.Waiting.Answered {
			answered = true
		}
		if e.Message != nil && !e.Message.Ask {
			final = e.Message
		}
	}
	if !delivered || !answered {
		t.Fatalf("delivered=%v answered=%v\n%s", delivered, answered, joinLines(events))
	}
	if final == nil || final.Text != "Fixed the blue button." || len(final.Images) != 1 || final.Images[0].Data != nil || !workerproto.ValidSHA256(final.Images[0].SHA256) {
		t.Fatalf("final message %+v", final)
	}
	if len(final.Links) != 0 || len(final.Dropped) != 1 {
		t.Fatalf("a javascript: link must be dropped: %+v", final)
	}
	inbox, err := os.ReadFile(filepath.Join(h.paths.Handoff(id), "INBOX.md"))
	if err != nil || !strings.Contains(string(inbox), "> the blue one") || !strings.Contains(string(inbox), "from Joe") {
		t.Fatalf("INBOX.md: %v\n%s", err, inbox)
	}
	argv, _ := os.ReadFile(h.argv)
	if !strings.Contains(string(argv), "Your question was answered") {
		t.Fatalf("iteration 2 did not get the answer prompt:\n%s", argv)
	}
	// A message to a job with no live run is refused, for the server to
	// answer it with a chat run instead.
	r = h.controlAndWait(id, "rq_msg2", dexec.Control{Kind: dexec.ControlMessage, Messages: []dexec.InboxMessage{{ID: "jmsg_2", Text: "thanks"}}}, 1)
	if r.OK || r.Detail != workerproto.DetailJobNotRunning {
		t.Fatalf("message to a finished job %+v", r)
	}
}

// §21: an unanswered question times out and the agent is told to go on.
func TestInteractiveQuestionTimesOut(t *testing.T) {
	fixture := claudeFixture(t, "c1-basic")
	agent := "n=$(cat .iter 2>/dev/null || echo 0); n=$((n+1)); echo $n > .iter\n" +
		"if [ $n = 1 ]; then printf '{\"text\":\"Which one?\",\"ask\":true}\\n' >> OUTBOX.jsonl; cat '" + fixture + "'; exit 0; fi\n" +
		fixArtifacts(testDefect) + "cat '" + fixture + "'\nexit 0\n"
	h := newHarness(t, harnessOpts{agent: agent})
	id := "bjob_ask2"
	spec := fixSpec(id)
	spec.Caps.AgentMaxIters = 3
	spec.Messaging = &dexec.MessagingSpec{Autonomy: dexec.AutonomyInteractive, AskTimeoutSec: 1}
	h.offerJob(spec, nil)
	d := h.waitDone(id, 60*time.Second)
	events := h.fs.jobEvents(id)
	if d.State != "completed" {
		t.Fatalf("done = %+v\n%s", d, joinLines(events))
	}
	timedOut := false
	for _, e := range events {
		if e.Waiting != nil && e.Waiting.TimedOut {
			timedOut = true
		}
	}
	argv, _ := os.ReadFile(h.argv)
	if !timedOut || !strings.Contains(string(argv), "No answer came") {
		t.Fatalf("timedOut=%v argv:\n%s", timedOut, argv)
	}
}

// §21: an autonomous job never waits: an ask is a plain message.
func TestAutonomousJobDoesNotWait(t *testing.T) {
	fixture := claudeFixture(t, "c1-basic")
	agent := "grep -q 'This job is autonomous' MESSAGES.md || exit 4\n" +
		"printf '{\"text\":\"Which one?\",\"ask\":true}\\n' >> OUTBOX.jsonl\n" +
		fixArtifacts(testDefect) + "cat '" + fixture + "'\nexit 0\n"
	h := newHarness(t, harnessOpts{agent: agent})
	id := "bjob_auto1"
	spec := fixSpec(id)
	spec.Messaging = &dexec.MessagingSpec{}
	h.offerJob(spec, nil)
	d := h.waitDone(id, 60*time.Second)
	events := h.fs.jobEvents(id)
	if d.State != "completed" {
		t.Fatalf("done = %+v\n%s", d, joinLines(events))
	}
	for _, e := range events {
		if e.Waiting != nil {
			t.Fatalf("an autonomous job waited:\n%s", joinLines(events))
		}
	}
}

// §21: a chat run on a finished job resumes the session with no shell and
// no edits, answers, and reports a worktree it changed. It reads the fix's
// own worktrees: the base branch moving meanwhile changes neither the
// job's diff nor its stored spec.
func TestChatRunAnswersReadOnly(t *testing.T) {
	h, id, session, fj, spec := chatJob(t, harnessOpts{}, "")
	diffBefore := chatDiff(t, h, id, "rq_diff_before")
	moveBase(t, h)
	cr, answer := runChat(t, h, id, session, fj, spec)
	if cr.Error != "" || answer == nil || answer.Text == "" || len(answer.ReplyTo) != 1 || answer.ReplyTo[0] != "jmsg_c1" {
		t.Fatalf("chat run %+v answer %+v\n%s", cr, answer, joinLines(h.fs.jobEvents(id)))
	}
	if cr.Changed {
		t.Fatal("a read-only chat run reported changed worktrees")
	}
	argv, _ := os.ReadFile(h.argv)
	if !strings.Contains(string(argv), "--resume "+session) {
		t.Fatalf("chat run did not resume the session:\n%s", argv)
	}
	if after := chatDiff(t, h, id, "rq_diff_after"); after != diffBefore {
		t.Fatalf("the diff changed across a chat run:\nbefore %q\nafter  %q", diffBefore, after)
	}
	meta, err := readMeta(h.w.opts.Paths.JobMeta(id))
	if err != nil {
		t.Fatal(err)
	}
	if meta.Spec.IsChat() || meta.Spec.Chat != nil {
		t.Fatalf("job.json holds the chat spec: mode %q", meta.Spec.Mode)
	}
}

// §21 with per-job limits: the chat agent starts in the run's own cgroup,
// like the implementer and reviewers, and its fd is closed after the run.
func TestChatRunInJobCgroup(t *testing.T) {
	dir := scratchCgroup(t)
	seen := filepath.Join(t.TempDir(), "chat-cgroup.txt")
	h, id, session, fj, spec := chatJob(t, harnessOpts{cgroups: func() (*cgroup.Manager, error) { return cgroup.OpenDir(dir) }},
		"cat /proc/self/cgroup > '"+seen+"'; ")
	cr, _ := runChat(t, h, id, session, fj, spec)
	if cr.Error != "" {
		t.Fatalf("chat run %+v", cr)
	}
	got, err := os.ReadFile(seen)
	if err != nil || !strings.Contains(string(got), "/job-"+id+"-2-") {
		t.Fatalf("chat agent's cgroup: %q %v", got, err)
	}
	// A chat run sends no PhaseExited: its fd is closed once Start returns.
	eventually(t, 10*time.Second, "chat run's cgroup fd closed", func() bool { return cgroupFDsHeld(h.w.job(id)) == 0 })
}

// chatJob runs a batch fix to completion with an agent that, when started
// as a chat (no shell, no edits), runs chatPre and answers.
func chatJob(t *testing.T, opts harnessOpts, chatPre string) (*harness, string, string, *fakeJob, dexec.JobSpec) {
	t.Helper()
	fixture := claudeFixture(t, "c1-basic")
	opts.agent = "case \"$*\" in *'--disallowedTools Bash,Edit'*)\n" +
		"  grep -q 'why the rounding' INBOX.md || exit 5\n" +
		"  " + chatPre + "cat '" + fixture + "'; exit 0;;\nesac\n" +
		fixArtifacts(testDefect) + "echo fixed >> ../worktrees/app/README.md\ncat '" + fixture + "'\nexit 0\n"
	h := newHarness(t, opts)
	id := "bjob_chat1"
	spec := fixSpec(id)
	fj := h.offerJob(spec, nil)
	h.waitDone(id, 60*time.Second)
	var session string
	for _, e := range h.fs.jobEvents(id) {
		if e.AgentRun != nil && e.AgentRun.SessionID != "" {
			session = e.AgentRun.SessionID
		}
	}
	if session == "" {
		t.Fatal("no session id recorded")
	}
	return h, id, session, fj, spec
}

func runChat(t *testing.T, h *harness, id, session string, fj *fakeJob, spec dexec.JobSpec) (*dexec.ChatRun, *dexec.AgentMessage) {
	t.Helper()
	chat := spec
	chat.Mode = dexec.ModeChat
	chat.PriorAgentRun = &dexec.AgentRun{SessionID: session}
	chat.Chat = &dexec.ChatSpec{Messages: []dexec.InboxMessage{{ID: "jmsg_c1", Author: "Joe", Text: "why the rounding change?"}}, MaxTurns: 5}
	h.fs.mu.Lock()
	fj.spec = chat
	h.fs.mu.Unlock()
	before := len(h.fs.jobEvents(id))
	h.fs.lease(id)
	r := h.controlAndWait(id, "rq_chat1", dexec.Control{Kind: dexec.ControlResume, SpecURL: workerproto.PathPrefix + "jobs/" + id + "/spec"}, 1)
	if !r.OK {
		t.Fatalf("resume for chat %+v", r)
	}
	var cr *dexec.ChatRun
	var answer *dexec.AgentMessage
	eventually(t, 60*time.Second, "chat run", func() bool {
		evs := h.fs.jobEvents(id)
		for _, e := range evs[before:] {
			if e.ChatRun != nil {
				cr = e.ChatRun
			}
			if e.Message != nil && e.Message.Chat {
				answer = e.Message
			}
		}
		return cr != nil || (len(evs) > before+1 && evs[len(evs)-1].Kind == dexec.EventDone)
	})
	if cr == nil {
		t.Fatalf("no chat run:\n%s", joinLines(h.fs.jobEvents(id)[before:]))
	}
	return cr, answer
}

func chatDiff(t *testing.T, h *harness, id, req string) string {
	t.Helper()
	r := h.controlAndWait(id, req, dexec.Control{Kind: dexec.ControlDiff, Repo: "app"}, 1)
	var d workerproto.DiffResult
	if !r.OK || json.Unmarshal(r.Result, &d) != nil || !strings.Contains(d.Diff, "fixed") {
		t.Fatalf("diff %+v %s", r, r.Result)
	}
	return d.Diff
}

// moveBase pushes a new commit to the origin's main.
func moveBase(t *testing.T, h *harness) {
	t.Helper()
	src := filepath.Join(h.tmp, "src")
	for _, args := range [][]string{{"commit", "-q", "--allow-empty", "-m", "base moved"}, {"push", "-q", filepath.Join(h.tmp, "origin", "app.git"), "main"}} {
		cmd := osexec.Command("git", args...)
		cmd.Dir = src
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

// §21: Send now stops the agent mid-step; the next iteration takes the
// message, and the stopped iteration is not a failure.
func TestInterruptDeliversAtOnce(t *testing.T) {
	fixture := claudeFixture(t, "c1-basic")
	agent := "n=$(cat .iter 2>/dev/null || echo 0); n=$((n+1)); echo $n > .iter\n" +
		"if [ $n = 1 ]; then cat '" + fixture + "'; touch started; sleep 30; exit 0; fi\n" +
		"grep -q 'stop that' INBOX.md || exit 3\n" +
		fixArtifacts(testDefect) + "cat '" + fixture + "'\nexit 0\n"
	h := newHarness(t, harnessOpts{agent: agent})
	id := "bjob_int1"
	spec := fixSpec(id)
	spec.Caps.AgentMaxIters = 3
	spec.Messaging = &dexec.MessagingSpec{}
	h.offerJob(spec, nil)
	eventually(t, 30*time.Second, "agent started", func() bool {
		_, err := os.Stat(filepath.Join(h.paths.Handoff(id), "started"))
		return err == nil
	})
	t0 := time.Now()
	r := h.controlAndWait(id, "rq_int1", dexec.Control{Kind: dexec.ControlInterrupt, Messages: []dexec.InboxMessage{{ID: "jmsg_i1", Text: "stop that, wrong file"}}}, 1)
	if !r.OK {
		t.Fatalf("interrupt %+v", r)
	}
	d := h.waitDone(id, 60*time.Second)
	events := h.fs.jobEvents(id)
	if d.State != "completed" || time.Since(t0) > 20*time.Second {
		t.Fatalf("done = %+v after %s\n%s", d, time.Since(t0), joinLines(events))
	}
	interrupted := false
	for _, e := range events {
		if e.Delivered != nil && e.Delivered.Interrupted {
			interrupted = true
		}
	}
	argv, _ := os.ReadFile(h.argv)
	if !interrupted || !strings.Contains(string(argv), "stopped you mid-step") {
		t.Fatalf("interrupted=%v argv:\n%s", interrupted, argv)
	}
}

// dqww 1: a Send now that arrives after the implementer has exited (before
// the loop untracks it) sets no interrupt, so a real exit error is not taken
// for one. A live implementer is still interrupted.
func TestInterruptOnlyALiveImplementer(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	ctl := workerproto.Control{Control: dexec.Control{Kind: dexec.ControlInterrupt, Messages: []dexec.InboxMessage{{ID: "jmsg_x", Text: "stop"}}}}

	exited := &dexec.Proc{Cmd: osexec.Command("true")}
	if err := exited.Cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = exited.Reap()
	j := &job{id: "bjob_intx", w: h.w, live: true, proc: exited, msgSig: make(chan struct{}, 1)}
	if r := h.w.takeMessages(context.Background(), j, ctl); !r.OK {
		t.Fatalf("take %+v", r)
	}
	if j.interrupt || len(j.inbox) != 1 {
		t.Fatalf("after exit: interrupt=%v inbox=%d", j.interrupt, len(j.inbox))
	}

	live := &dexec.Proc{Cmd: osexec.Command("sleep", "30")}
	if err := live.Cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { live.Kill(); _ = live.Reap() })
	j = &job{id: "bjob_inty", w: h.w, live: true, proc: live, msgSig: make(chan struct{}, 1)}
	if r := h.w.takeMessages(context.Background(), j, ctl); !r.OK {
		t.Fatalf("take %+v", r)
	}
	if !j.interrupt {
		t.Fatal("live implementer not interrupted")
	}
}

// 24fs: a Send now whose child ends with an exit status of its own (here
// it traps SIGINT and exits 3, as one that had already exited while Wait
// drained its output would) is not taken for the interrupt: the child's
// exit status fails the run instead of resuming it.
func TestInterruptKeepsTheChildsOwnExitStatus(t *testing.T) {
	fixture := claudeFixture(t, "c1-basic")
	agent := "n=$(cat .iter 2>/dev/null || echo 0); n=$((n+1)); echo $n > .iter\n" +
		"if [ $n = 1 ]; then cat '" + fixture + "'; trap 'exit 3' INT; touch started; sleep 30 & wait; exit 0; fi\n" +
		fixArtifacts(testDefect) + "cat '" + fixture + "'\nexit 0\n"
	h := newHarness(t, harnessOpts{agent: agent})
	id := "bjob_int24"
	spec := fixSpec(id)
	spec.Caps.AgentMaxIters = 3
	spec.Messaging = &dexec.MessagingSpec{}
	h.offerJob(spec, nil)
	eventually(t, 30*time.Second, "agent started", func() bool {
		_, err := os.Stat(filepath.Join(h.paths.Handoff(id), "started"))
		return err == nil
	})
	r := h.controlAndWait(id, "rq_int24", dexec.Control{Kind: dexec.ControlInterrupt, Messages: []dexec.InboxMessage{{ID: "jmsg_24", Text: "one more thing"}}}, 1)
	if !r.OK {
		t.Fatalf("interrupt %+v", r)
	}
	d := h.waitDone(id, 60*time.Second)
	events := h.fs.jobEvents(id)
	for _, e := range events {
		if e.Delivered != nil && e.Delivered.Interrupted {
			t.Fatalf("exit 3 taken for an interrupt:\n%s", joinLines(events))
		}
	}
	if d.State == "completed" {
		t.Fatalf("done = %+v: the failed iteration was resumed\n%s", d, joinLines(events))
	}
}

// 24fs review: Claude in print mode handles Send now's SIGINT by writing an
// is_error result (error_during_execution) and exiting 0. That is still the
// interrupt: the loop resumes with the inbox instead of failing the job.
func TestInterruptResumesAClaudeThatExitsZero(t *testing.T) {
	fixture := claudeFixture(t, "c1-basic")
	result := `{"type":"result","subtype":"error_during_execution","is_error":true,"session_id":"504d6a57-e6de-43e7-ab1f-b75a2abc5655"}`
	agent := "n=$(cat .iter 2>/dev/null || echo 0); n=$((n+1)); echo $n > .iter\n" +
		"if [ $n = 1 ]; then grep -v '\"type\":\"result\"' '" + fixture + "'; trap 'echo '\\''" + result + "'\\''; exit 0' INT; touch started; sleep 30 & wait; exit 0; fi\n" +
		"grep -q 'one more thing' INBOX.md || exit 3\n" +
		fixArtifacts(testDefect) + "cat '" + fixture + "'\nexit 0\n"
	h := newHarness(t, harnessOpts{agent: agent})
	id := "bjob_int24c"
	spec := fixSpec(id)
	spec.Caps.AgentMaxIters = 3
	spec.Messaging = &dexec.MessagingSpec{}
	h.offerJob(spec, nil)
	eventually(t, 30*time.Second, "agent started", func() bool {
		_, err := os.Stat(filepath.Join(h.paths.Handoff(id), "started"))
		return err == nil
	})
	r := h.controlAndWait(id, "rq_int24c", dexec.Control{Kind: dexec.ControlInterrupt, Messages: []dexec.InboxMessage{{ID: "jmsg_24c", Text: "one more thing"}}}, 1)
	if !r.OK {
		t.Fatalf("interrupt %+v", r)
	}
	d := h.waitDone(id, 60*time.Second)
	events := h.fs.jobEvents(id)
	interrupted := false
	for _, e := range events {
		if e.Delivered != nil && e.Delivered.Interrupted {
			interrupted = true
		}
	}
	if d.State != "completed" || !interrupted {
		t.Fatalf("done = %+v interrupted=%v\n%s", d, interrupted, joinLines(events))
	}
}
