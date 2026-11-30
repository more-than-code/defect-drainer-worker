package worker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	dexec "github.com/more-than-code/defect-drainer-worker/exec"
	"github.com/more-than-code/defect-drainer-worker/git"
	"github.com/more-than-code/defect-drainer-worker/workerproto"
)

// DEF-…-2svt: ship pushes only what the reviewers saw. An edit to the
// worktree after the review refuses the ship; put back, it ships, and a
// retried ship on top of its own commit still matches.
func TestShipRefusesAWorktreeChangedSinceReview(t *testing.T) {
	fakeGH(t)
	agent := fixArtifacts(testDefect) + "echo changed >> ../worktrees/app/README.md\n" +
		"cat '" + claudeFixture(t, "c1-basic") + "'\nexit 0\n"
	h := newHarness(t, harnessOpts{agent: agent})
	id := "bjob_reviewed"
	h.offerJob(fixSpec(id), nil)
	h.waitDone(id, 60*time.Second)

	// The harness runs with review off; record what a clean review would
	// have, as exec's Reviewed hook does.
	j := h.w.job(id)
	j.mu.Lock()
	b, _ := binding(j.meta, "app")
	j.mu.Unlock()
	gitDir, ok := git.WorktreeAdminDir(b.PrimaryAbs, b.WorktreeAbs)
	if !ok {
		t.Fatal("no admin dir")
	}
	tree, err := dexec.CaptureReviewedTree(b, gitDir)
	if err != nil {
		t.Fatal(err)
	}
	j.recordReviewed(j.gen, map[string]dexec.ReviewedTree{"app": tree})

	readme := filepath.Join(b.WorktreeAbs, "README.md")
	reviewed, err := os.ReadFile(readme)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(readme, append(append([]byte(nil), reviewed...), "sneaked in\n"...), 0o644); err != nil {
		t.Fatal(err)
	}
	ship := dexec.Control{Kind: dexec.ControlShip, Repos: []dexec.ShipRepo{{Repo: "app", Files: []string{"README.md"}, Message: "Fix", Title: "Fix", Body: "b"}}}
	res := shipOnce(t, h, id, "rq_ship1", ship)
	if res.Pushed || !strings.Contains(res.Error, "worktree changed since review") {
		t.Fatalf("changed worktree shipped: %+v", res)
	}

	if err := os.WriteFile(readme, reviewed, 0o644); err != nil {
		t.Fatal(err)
	}
	if res := shipOnce(t, h, id, "rq_ship2", ship); !res.Pushed {
		t.Fatalf("reviewed worktree refused: %+v", res)
	}
	// A retry finds HEAD on ship's own commit, not the reviewed one.
	if res := shipOnce(t, h, id, "rq_ship3", ship); !res.Pushed {
		t.Fatalf("retried ship refused: %+v", res)
	}
}

func shipOnce(t *testing.T, h *harness, id, rq string, ship dexec.Control) workerproto.ShipPushRepo {
	t.Helper()
	r := h.controlAndWait(id, rq, ship, 1)
	var res workerproto.ShipPushResult
	if !r.OK || json.Unmarshal(r.Result, &res) != nil || len(res.Repos) != 1 {
		t.Fatalf("ship %+v %s", r, r.Result)
	}
	return res.Repos[0]
}
