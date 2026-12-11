package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	approvedURL = "https://github.com/acme/app/pull/55"
	otherSHA    = "fedcba9876543210fedcba9876543210fedcba98"
)

func approvalNote(url, head, by string, at time.Time) string {
	return fmt.Sprintf("%s %s at %s by %s on %s — green CI, reviewed", headApprovalTag, url, head, by, at.UTC().Format(time.RFC3339))
}

func TestHeadApprovalFor(t *testing.T) {
	cfg := Config{Operator: "SEB"}
	now := time.Now()
	for _, tc := range []struct {
		name, notes, head, want string
	}{
		{"exact head", approvalNote(approvedURL, sha, "coordinator", now), sha, ""},
		{"operator", approvalNote(approvedURL, sha, "SEB", now), sha, ""},
		{"none recorded", "PR: " + approvedURL, sha, "no coordinator approval recorded"},
		{"new head voids it", approvalNote(approvedURL, otherSHA, "coordinator", now), sha, "a new head voids it"},
		{"another PR", approvalNote("https://github.com/acme/app/pull/56", sha, "coordinator", now), sha, "no coordinator approval recorded"},
		{"worker can't record one", approvalNote(approvedURL, sha, "worker", now), sha, "no coordinator approval recorded"},
		{"too old", approvalNote(approvedURL, sha, "coordinator", now.Add(-8*24*time.Hour)), sha, "older than 7 days"},
		{"latest approval wins", approvalNote(approvedURL, sha, "coordinator", now.Add(-time.Hour)) + "\n" + approvalNote(approvedURL, otherSHA, "coordinator", now), sha, "a new head voids it"},
		{"mid-line text isn't a record", "note: " + approvalNote(approvedURL, sha, "coordinator", now), sha, "no coordinator approval recorded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, why := cfg.headApprovalFor(tc.notes, approvedURL, tc.head, now)
			if tc.want == "" {
				if got != tc.head || why != "" {
					t.Fatalf("got %q, %q; want approval of %s", got, why, tc.head)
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

func TestCoordinatorHeadApprovalLetsMergeProceed(t *testing.T) {
	for _, auto := range []bool{false, true} {
		t.Run(fmt.Sprint("auto=", auto), func(t *testing.T) {
			op := "github.pr.merge"
			if auto {
				op = "github.pr.automerge"
			}
			step := mergeStep(op)
			g := &fakeGH{pr: unreviewedPR()}
			m := headApprovalRunner(g, auto, approvalNote(approvedURL, sha, "coordinator", time.Now()))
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

func TestCoordinatorHeadApprovalRefusesAnotherHead(t *testing.T) {
	for _, tc := range []struct {
		name, notes, want string
		edit              func(*PR)
	}{
		{"approval for an older head", approvalNote(approvedURL, otherSHA, "coordinator", time.Now()), "a new head voids it", nil},
		{"no approval", "", "no coordinator approval recorded", nil},
		{"approval doesn't waive open threads", approvalNote(approvedURL, sha, "coordinator", time.Now()), "1 open thread", func(p *PR) { p.Gate.OpenThreads = 1 }},
		{"approval doesn't waive wrong owner", approvalNote(approvedURL, sha, "coordinator", time.Now()), "not owned", func(p *PR) { p.Gate.Author = "other" }},
	} {
		for _, auto := range []bool{false, true} {
			t.Run(fmt.Sprint(tc.name, " auto=", auto), func(t *testing.T) {
				op := "github.pr.merge"
				if auto {
					op = "github.pr.automerge"
				}
				step := mergeStep(op)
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
	p := unreviewedPR()
	p.Checks = []Check{{Name: "build", Status: "IN_PROGRESS"}}
	g := &fakeGH{pr: p}
	m := headApprovalRunner(g, true, approvalNote(approvedURL, sha, "coordinator", time.Now()))
	if err := m.pre(context.Background(), mergeStep("github.pr.automerge")); err == nil || !strings.Contains(err.Error(), "pending") {
		t.Fatalf("pre = %v; want pending checks refusal", err)
	}
}

func TestTickerReadyToMergeWithHeadApproval(t *testing.T) {
	cfg := Config{BranchPrefix: "tj/"}
	b := bead(StatusInProgress)
	p := unreviewedPR()
	p.URL = approvedURL
	b.Notes = "PR: " + approvedURL
	pol := mergeTaskPolicy(cfg, b, p, true)
	p.Policy = &pol
	c := summarizeChecks(p.Checks)
	if readyToMerge(&p, c) {
		t.Fatal("unreviewed PR ready without approval")
	}
	if got := strings.Join(mergeBlockers(&p), "; "); !strings.Contains(got, "no coordinator approval recorded for "+approvedURL) {
		t.Fatalf("refusal doesn't name the missing approval: %s", got)
	}
	b.Notes += "\n" + approvalNote(approvedURL, sha, "coordinator", time.Now())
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

func fakeHeadApprovalEnv(b *Bead, notes *[]string) headApprovalEnv {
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
		enforce: func(Bead, string) (string, error) { return "AUTO: [coordinator L4 C4]", nil },
		getenv:  func(string) string { return "" },
		now:     time.Now,
	}
}

func TestHeadApprovalCmd(t *testing.T) {
	cfg := Config{Operator: "SEB"}
	b := bead(StatusInProgress)
	b.Notes = "PR: " + approvedURL
	var notes []string
	env := fakeHeadApprovalEnv(&b, &notes)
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
		{"own worker", headApprovalOpts{PR: approvedURL, Head: sha, By: "coordinator"}, func(e headApprovalEnv) headApprovalEnv {
			e.getenv = func(k string) string {
				if k == "QUARTERMASTER_BEAD" {
					return b.ID
				}
				return ""
			}
			return e
		}, "can't approve its own"},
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
			before := len(notes)
			err := recordOrCheckHeadApproval(cfg, e, "approve", []string{b.ID}, tc.o, &out)
			if err == nil || !strings.Contains(err.Error(), tc.want) || len(notes) != before {
				t.Fatalf("err = %v, notes %d→%d; want %q and no note", err, before, len(notes), tc.want)
			}
		})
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
