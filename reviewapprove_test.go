package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	approvedURL = "https://github.com/acme/app/pull/55"
	otherSHA    = "fedcba9876543210fedcba9876543210fedcba98"
)

func approvalRec(bead, url, head, by string, at time.Time) journalRecord {
	return journalRecord{At: at, Kind: journalHeadApproval, Bead: bead, Class: -1, Action: "merge", Pass: true, Text: url + " " + head + " " + by}
}

// approvalNote is the bead-note mirror, which on its own must never count.
func approvalNote(url, head, by string, at time.Time) string {
	return fmt.Sprintf("%s %s at %s by %s on %s — green CI, reviewed", headApprovalTag, url, head, by, at.UTC().Format(time.RFC3339))
}

// withJournal makes recs the journal that merge policy reads.
func withJournal(t *testing.T, recs ...journalRecord) {
	t.Helper()
	old := loadHeadApprovals
	loadHeadApprovals = func(c Config, bead string, _ time.Time) []headApproval { return c.headApprovalsFrom(recs, bead) }
	t.Cleanup(func() { loadHeadApprovals = old })
}

func TestCanonicalPR(t *testing.T) {
	want := "github.com/acme/app#55"
	for _, u := range []string{approvedURL, "https://GitHub.com/Acme/App/pull/55", "https://github.com/acme/app/pulls/55/"} {
		if got := canonicalPR(u); got != want {
			t.Fatalf("canonicalPR(%q) = %q", u, got)
		}
	}
	for _, u := range []string{"https://github.com/acme/app/pull/5", "https://github.com/acme/app/pull/555", "https://github.com/acme/app2/pull/55", "https://evil.example/acme/app/pull/55"} {
		if canonicalPR(u) == want {
			t.Fatalf("%q matched %s", u, want)
		}
	}
	if canonicalPR("https://github.com/acme/app/pull/55x") != "" || canonicalPR("PR: "+approvedURL) != "" {
		t.Fatal("non-URL accepted")
	}
}

func TestHeadApprovalFor(t *testing.T) {
	cfg := Config{Operator: "SEB"}
	now := time.Now()
	const id = "backend-ab12"
	for _, tc := range []struct {
		name string
		recs []journalRecord
		want string
	}{
		{"exact head", []journalRecord{approvalRec(id, approvedURL, sha, "coordinator", now)}, ""},
		{"operator", []journalRecord{approvalRec(id, approvedURL, sha, "SEB", now)}, ""},
		{"Gitea-style URL of the same PR", []journalRecord{approvalRec(id, "https://GITHUB.com/acme/app/pulls/55", sha, "coordinator", now)}, ""},
		{"none recorded", nil, "no coordinator approval recorded"},
		{"new head voids it", []journalRecord{approvalRec(id, approvedURL, otherSHA, "coordinator", now)}, "a new head voids it"},
		{"short head never matches", []journalRecord{approvalRec(id, approvedURL, sha[:12], "coordinator", now)}, "no coordinator approval recorded"},
		{"another PR", []journalRecord{approvalRec(id, "https://github.com/acme/app/pull/56", sha, "coordinator", now)}, "no coordinator approval recorded"},
		{"another bead", []journalRecord{approvalRec("other-bead", approvedURL, sha, "coordinator", now)}, "no coordinator approval recorded"},
		{"worker can't record one", []journalRecord{approvalRec(id, approvedURL, sha, "worker", now)}, "no coordinator approval recorded"},
		{"too old", []journalRecord{approvalRec(id, approvedURL, sha, "coordinator", now.Add(-8*24*time.Hour))}, "older than 7 days"},
		{"latest by record order", []journalRecord{approvalRec(id, approvedURL, sha, "coordinator", now), approvalRec(id, approvedURL, otherSHA, "coordinator", now.Add(-time.Hour))}, "a new head voids it"},
		{"future-dated record is ignored, not latest", []journalRecord{approvalRec(id, approvedURL, sha, "coordinator", now), approvalRec(id, approvedURL, otherSHA, "coordinator", now.Add(48*time.Hour))}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, why := headApprovalFor(cfg.headApprovalsFrom(tc.recs, id), approvedURL, sha, now)
			if tc.want == "" {
				if got != sha || why != "" {
					t.Fatalf("got %q, %q; want approval of %s", got, why, sha)
				}
				return
			}
			if got != "" || !strings.Contains(why, tc.want) {
				t.Fatalf("got %q, %q; want refusal containing %q", got, why, tc.want)
			}
		})
	}
}

// unreviewedPR is green on a base branch that requires no approving review,
// with no forge review at all: only a coordinator approval can let it merge.
func unreviewedPR() PR {
	p := greenPR()
	p.ReviewDecision = ""
	p.Gate.Reviews = nil
	p.Reviews = nil
	return p
}

func headApprovalRunner(g *fakeGH, auto bool, notes string) mergeRunner {
	cfg := Config{BranchPrefix: "tj/", Operator: "SEB"}
	b := bead(StatusInProgress)
	b.Notes = "PR: " + approvedURL + "\n" + notes
	return mergeRunner{auto: auto, gh: g.run, policy: func(pr PR) MergePolicy { return mergeTaskPolicy(cfg, b, pr, true) }}
}

func mergeOp(auto bool) Step {
	if auto {
		return mergeStep("github.pr.automerge")
	}
	return mergeStep("github.pr.merge")
}

func TestCoordinatorHeadApprovalLetsMergeProceed(t *testing.T) {
	withJournal(t, approvalRec("backend-ab12", approvedURL, sha, "coordinator", time.Now()))
	for _, auto := range []bool{false, true} {
		t.Run(fmt.Sprint("auto=", auto), func(t *testing.T) {
			step := mergeOp(auto)
			g := &fakeGH{pr: unreviewedPR()}
			m := headApprovalRunner(g, auto, "")
			if err := m.pre(context.Background(), step); err != nil {
				t.Fatalf("approved head refused: %v", err)
			}
			if _, err := m.do(context.Background(), step, ""); err != nil {
				t.Fatalf("do: %v", err)
			}
			if len(g.calls) != 1 || !slices.Contains(g.calls[0], "--match-head-commit") || !slices.Contains(g.calls[0], sha) {
				t.Fatalf("merge not pinned to the approved head: %v", g.calls)
			}
			if auto != slices.Contains(g.calls[0], "--auto") {
				t.Fatalf("--auto mismatch: %v", g.calls)
			}
		})
	}
}

func TestCoordinatorHeadApprovalRefusals(t *testing.T) {
	now := time.Now()
	good := approvalRec("backend-ab12", approvedURL, sha, "coordinator", now)
	for _, tc := range []struct {
		name, notes, want string
		recs              []journalRecord
		edit              func(*PR)
	}{
		{"approval for an older head", "", "a new head voids it", []journalRecord{approvalRec("backend-ab12", approvedURL, otherSHA, "coordinator", now)}, nil},
		{"no approval", "", "no coordinator approval recorded", nil, nil},
		{"a worker's note alone never counts", approvalNote(approvedURL, sha, "coordinator", now), "no coordinator approval recorded", nil, nil},
		{"approval doesn't waive open threads", "", "1 open thread", []journalRecord{good}, func(p *PR) { p.Gate.OpenThreads = 1 }},
		{"approval doesn't waive wrong owner", "", "not owned", []journalRecord{good}, func(p *PR) { p.Gate.Author = "other" }},
		{"approval doesn't stand in where the forge requires review", "", "missing or stale current-head approval", []journalRecord{good}, func(p *PR) {
			// Approved at an older head with stale approvals kept: GitHub
			// says APPROVED, but no one reviewed this head.
			p.ReviewDecision = "APPROVED"
			p.Gate.Reviews = []Review{approvalOf(otherSHA, now.Add(-time.Hour))}
		}},
	} {
		for _, auto := range []bool{false, true} {
			t.Run(fmt.Sprint(tc.name, " auto=", auto), func(t *testing.T) {
				withJournal(t, tc.recs...)
				step := mergeOp(auto)
				p := unreviewedPR()
				if tc.edit != nil {
					tc.edit(&p)
				}
				g := &fakeGH{pr: p}
				m := headApprovalRunner(g, auto, tc.notes)
				err := m.pre(context.Background(), step)
				if err == nil || !errors.Is(err, errUnmet) || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("pre = %v; want errUnmet naming %q", err, tc.want)
				}
				if _, err := m.do(context.Background(), step, ""); err == nil || len(g.calls) != 0 {
					t.Fatalf("do wrote: %v %v", err, g.calls)
				}
			})
		}
	}
}

// On a no-review base branch, --auto merges at once: an approved head with
// checks still running must wait rather than arm it.
func TestCoordinatorHeadApprovalAutoWaitsForChecks(t *testing.T) {
	withJournal(t, approvalRec("backend-ab12", approvedURL, sha, "coordinator", time.Now()))
	p := unreviewedPR()
	p.Checks = []Check{{Name: "build", Status: "IN_PROGRESS"}}
	g := &fakeGH{pr: p}
	m := headApprovalRunner(g, true, "")
	if err := m.pre(context.Background(), mergeStep("github.pr.automerge")); err == nil || !strings.Contains(err.Error(), "pending") {
		t.Fatalf("pre = %v; want pending checks refusal", err)
	}
}

func TestTickerReadyToMergeWithHeadApproval(t *testing.T) {
	cfg := Config{BranchPrefix: "tj/"}
	b := bead(StatusInProgress)
	p := unreviewedPR()
	p.URL = approvedURL
	b.Notes = "PR: " + approvedURL + "\n" + approvalNote(approvedURL, sha, "coordinator", time.Now())
	withJournal(t)
	pol := mergeTaskPolicy(cfg, b, p, true)
	p.Policy = &pol
	c := summarizeChecks(p.Checks)
	if readyToMerge(&p, c) {
		t.Fatal("unreviewed PR ready on a note alone")
	}
	if got := strings.Join(mergeBlockers(&p), "; "); !strings.Contains(got, "no coordinator approval recorded for "+approvedURL) {
		t.Fatalf("refusal doesn't name the missing approval: %s", got)
	}
	withJournal(t, approvalRec(b.ID, approvedURL, sha, "coordinator", time.Now()))
	pol = mergeTaskPolicy(cfg, b, p, true)
	p.Policy = &pol
	if !readyToMerge(&p, c) {
		t.Fatalf("approved head not ready: %v", mergeBlockers(&p))
	}
	p.AutoMerge = &AutoMerge{}
	if k := unsafeAutoKey(Thread{Bead: b, PR: &p, Checks: c}); k != "" {
		t.Fatalf("approved, ready head flagged as unsafe auto-merge: %s", k)
	}
	p.HeadSHA, p.Gate.Head = otherSHA, otherSHA
	pol = mergeTaskPolicy(cfg, b, p, true)
	p.Policy = &pol
	if readyToMerge(&p, c) {
		t.Fatal("a new head kept the approval")
	}
}

func fakeHeadApprovalEnv(cfg Config, b *Bead, notes *[]string, recs *[]journalRecord) headApprovalEnv {
	return headApprovalEnv{
		show: func(id string) (Bead, error) {
			if id != b.ID {
				return Bead{}, fmt.Errorf("no bead %s", id)
			}
			return *b, nil
		},
		note: func(id, text string) error {
			*notes = append(*notes, text)
			b.Notes += "\n" + text
			return nil
		},
		enforce:       func(Bead, string) (string, error) { return "AUTO: [coordinator L4 C4]", nil },
		workerSession: func() (string, error) { return "", nil },
		now:           time.Now,
		approvals:     func(bead string, _ time.Time) []headApproval { return cfg.headApprovalsFrom(*recs, bead) },
		record: func(r journalRecord) error {
			*recs = append(*recs, r)
			return nil
		},
	}
}

func TestHeadApprovalCmd(t *testing.T) {
	cfg := Config{Operator: "SEB"}
	b := bead(StatusInProgress)
	b.Notes = "PR: " + approvedURL
	var notes []string
	var recs []journalRecord
	env := fakeHeadApprovalEnv(cfg, &b, &notes, &recs)
	var out bytes.Buffer
	check := func(head string) error {
		return headApprovalCmd(cfg, env, "check", []string{b.ID, "--pr", approvedURL, "--head", head}, &out)
	}
	if err := check(sha); err == nil || !strings.Contains(err.Error(), "merge refused: no coordinator approval recorded") {
		t.Fatalf("check before approval = %v", err)
	}
	if err := headApprovalCmd(cfg, env, "approve", []string{b.ID, "--pr", approvedURL, "--head", sha, "--by", "coordinator", "--reason", "green CI"}, &out); err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 || recs[0].Kind != journalHeadApproval || recs[0].Bead != b.ID {
		t.Fatalf("journal = %+v", recs)
	}
	if len(notes) != 1 || !strings.HasPrefix(notes[0], headApprovalTag+" "+approvedURL+" at "+sha+" by coordinator on ") || !strings.Contains(notes[0], "AUTO: [coordinator L4 C4]") {
		t.Fatalf("note = %q", notes)
	}
	if err := check(sha); err != nil {
		t.Fatalf("check approved head: %v", err)
	}
	if err := check(otherSHA); err == nil || !strings.Contains(err.Error(), "a new head voids it") {
		t.Fatalf("check other head = %v", err)
	}

	for _, tc := range []struct {
		name string
		o    headApprovalOpts
		env  func(headApprovalEnv) headApprovalEnv
		want string
	}{
		{"worker by", headApprovalOpts{PR: approvedURL, Head: sha, By: "worker"}, nil, "--by must be coordinator"},
		{"short sha", headApprovalOpts{PR: approvedURL, Head: "0123456", By: "coordinator"}, nil, "full 40-character"},
		{"PR not on bead", headApprovalOpts{PR: "https://github.com/acme/app/pull/56", Head: sha, By: "coordinator"}, nil, "is not noted"},
		{"any worker session", headApprovalOpts{PR: approvedURL, Head: sha, By: "SEB"}, func(e headApprovalEnv) headApprovalEnv {
			e.workerSession = func() (string, error) { return "some-other-bead", nil }
			return e
		}, "can't record a merge approval"},
		{"dial refuses", headApprovalOpts{PR: approvedURL, Head: sha, By: "coordinator"}, func(e headApprovalEnv) headApprovalEnv {
			e.enforce = func(Bead, string) (string, error) { return "", errors.New("level 2 below class 4") }
			return e
		}, "level 2 below class 4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := env
			if tc.env != nil {
				e = tc.env(e)
			}
			before, beforeRecs := len(notes), len(recs)
			err := recordOrCheckHeadApproval(cfg, e, "approve", []string{b.ID}, tc.o, &out)
			if err == nil || !strings.Contains(err.Error(), tc.want) || len(notes) != before || len(recs) != beforeRecs {
				t.Fatalf("err = %v, notes %d→%d, recs %d→%d; want %q and nothing recorded", err, before, len(notes), beforeRecs, len(recs), tc.want)
			}
		})
	}
}

// --by the operator is only a claimed name: the dial still runs, as the
// coordinator's check, and a refusal records nothing.
func TestHeadApprovalOperatorStillRunsDial(t *testing.T) {
	cfg := Config{Operator: "SEB"}
	b := bead(StatusInProgress)
	b.Notes = "PR: " + approvedURL
	var notes []string
	var recs []journalRecord
	env := fakeHeadApprovalEnv(cfg, &b, &notes, &recs)
	var asked []string
	env.enforce = func(_ Bead, by string) (string, error) {
		asked = append(asked, by)
		return "", errors.New("level 2 below class 4")
	}
	err := headApprovalCmd(cfg, env, "approve", []string{b.ID, "--pr", approvedURL, "--head", sha, "--by", "SEB"}, &bytes.Buffer{})
	if err == nil || !slices.Equal(asked, []string{"coordinator"}) || len(recs) != 0 || len(notes) != 0 {
		t.Fatalf("err %v, dial asked as %v, recs %d, notes %d", err, asked, len(recs), len(notes))
	}
}

// A failed note records nothing: no approval exists that no one can see.
func TestHeadApprovalNoteBeforeRecord(t *testing.T) {
	cfg := Config{Operator: "SEB"}
	b := bead(StatusInProgress)
	b.Notes = "PR: " + approvedURL
	var notes []string
	var recs []journalRecord
	env := fakeHeadApprovalEnv(cfg, &b, &notes, &recs)
	env.note = func(string, string) error { return errors.New("bd down") }
	if err := headApprovalCmd(cfg, env, "approve", []string{b.ID, "--pr", approvedURL, "--head", sha, "--by", "coordinator"}, &bytes.Buffer{}); err == nil || len(recs) != 0 {
		t.Fatalf("err %v, recs %v", err, recs)
	}
}

// writeProc fakes /proc entries: pid's parent and environment.
func writeProc(t *testing.T, root string, pid, ppid int, env ...string) {
	t.Helper()
	dir := filepath.Join(root, strconv.Itoa(pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	stat := fmt.Sprintf("%d (we ird) name) S %d 0 0", pid, ppid)
	if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "environ"), []byte(strings.Join(env, "\x00")+"\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// `env -u QUARTERMASTER_BEAD` in a worker's shell drops it from this
// process, not from the worker's agent above it.
func TestWorkerSessionFromAncestors(t *testing.T) {
	root := t.TempDir()
	none := func(string) string { return "" }
	writeProc(t, root, 30, 20, "PATH=/bin")                                      // env -u'd shell
	writeProc(t, root, 20, 10, "QUARTERMASTER_BEAD=hub-x", "BEADS_ACTOR=claude") // the worker's agent
	writeProc(t, root, 10, 1)
	ws := func(getenv func(string) string, pid int) (string, error) { return workerSessionOf(getenv, root, pid) }
	if got, err := ws(none, 30); got != "hub-x" || err != nil {
		t.Fatalf("ancestor worker not found: %q %v", got, err)
	}
	writeProc(t, root, 40, 10, "PATH=/bin") // the coordinator: no worker above
	if got, err := ws(none, 40); got != "" || err != nil {
		t.Fatalf("coordinator taken for a worker: %q %v", got, err)
	}
	if got, _ := ws(func(k string) string { return map[string]string{"QUARTERMASTER_BEAD": "hub-y"}[k] }, 40); got != "hub-y" {
		t.Fatalf("own env ignored: %q", got)
	}
	// A container whose agent is PID 1.
	root1 := t.TempDir()
	writeProc(t, root1, 1, 0, "QUARTERMASTER_BEAD=hub-c")
	writeProc(t, root1, 7, 1, "PATH=/bin")
	if got, err := workerSessionOf(none, root1, 7); got != "hub-c" || err != nil {
		t.Fatalf("PID 1 worker missed: %q %v", got, err)
	}
	// Fails closed: no /proc (macOS), a loop, a broken stat.
	for name, c := range map[string]struct {
		root string
		pid  int
	}{"no /proc": {filepath.Join(root, "absent"), 30}, "self loop": {root, 50}, "missing parent": {root, 60}} {
		if name == "self loop" {
			writeProc(t, root, 50, 50)
		}
		if name == "missing parent" {
			writeProc(t, root, 60, 999)
		}
		if got, err := workerSessionOf(none, c.root, c.pid); err == nil {
			t.Fatalf("%s: walk didn't fail closed (got %q)", name, got)
		}
	}
}

// An unreadable process tree refuses the approval.
func TestHeadApprovalRefusesWhenTreeUnreadable(t *testing.T) {
	cfg := Config{Operator: "SEB"}
	b := bead(StatusInProgress)
	b.Notes = "PR: " + approvedURL
	var notes []string
	var recs []journalRecord
	env := fakeHeadApprovalEnv(cfg, &b, &notes, &recs)
	env.workerSession = func() (string, error) { return "", errors.New("no /proc") }
	err := headApprovalCmd(cfg, env, "approve", []string{b.ID, "--pr", approvedURL, "--head", sha, "--by", "SEB"}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "can't tell whether this is a worker session") || len(recs)+len(notes) != 0 {
		t.Fatalf("err %v, recs %d, notes %d", err, len(recs), len(notes))
	}
}

// The live wiring walks the real tree: this test process isn't a worker
// unless the test runs inside one.
func TestWorkerSessionLive(t *testing.T) {
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("no /proc")
	}
	got, err := liveHeadApprovalEnv(Config{}).workerSession()
	if err != nil {
		t.Fatalf("live walk: %v", err)
	}
	if want := os.Getenv("QUARTERMASTER_BEAD"); want != "" && got == "" {
		t.Fatalf("worker env %q not seen", want)
	}
}

// Where the forge requires a review, the ticker never treats a coordinator
// approval as one.
func TestTickerHeadApprovalIgnoredWhereReviewRequired(t *testing.T) {
	cfg := Config{BranchPrefix: "tj/"}
	b := bead(StatusInProgress)
	b.Notes = "PR: " + approvedURL
	withJournal(t, approvalRec(b.ID, approvedURL, sha, "coordinator", time.Now()))
	for _, decision := range []string{"APPROVED", "REVIEW_REQUIRED"} {
		p := unreviewedPR()
		p.URL = approvedURL
		p.ReviewDecision = decision
		p.Gate.Reviews = []Review{approvalOf(otherSHA, time.Now().Add(-time.Hour))}
		pol := mergeTaskPolicy(cfg, b, p, true)
		p.Policy = &pol
		if headApproved(&p) || readyToMerge(&p, summarizeChecks(p.Checks)) {
			t.Fatalf("%s: coordinator approval stood in for a required review", decision)
		}
	}
}

func TestBriefStatesHeadApprovalRule(t *testing.T) {
	s := brief(bead(StatusInProgress), "tj/x", "/wt", "", "")
	for _, want := range []string{"requires no approving review, the coordinator's approval of the exact current head", "quartermaster review check backend-ab12 --pr <url> --head <sha>", "never you; a new push voids it"} {
		if !strings.Contains(s, want) {
			t.Fatalf("brief lacks %q", want)
		}
	}
	if g := giteaCommands(s); !strings.Contains(g, "quartermaster review check backend-ab12") {
		t.Fatal("Gitea brief lost the rule")
	}
}
