package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

// A head approval is the coordinator's (or the operator's) approval of one PR
// at one exact head commit, recorded on the PR's bead as a note:
//
//	REVIEW APPROVED: <pr url> at <40-hex sha> by <who> on <RFC3339> — <reason>
//
// On a base branch that requires no approving review it stands in for the
// independent current-head review the merge gate otherwise demands, so a
// worker can merge a coordinator-approved PR without a forge review. It never
// waives anything else: the forge's own required reviews and checks, threads,
// ownership, task association and the autonomy dial all still apply. A new
// head voids it, as does age past approvalMaxAge. Like every bead note it is
// advisory task scoping, not a security boundary against a forged note.

const headApprovalTag = "REVIEW APPROVED:"

var headApprovalLine = regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(headApprovalTag) + ` (\S+) at ([0-9a-f]{40}) by (\S+) on (\S+)`)

type headApproval struct {
	URL, Head, By string
	At            time.Time
}

// headApprovalBy reports whether by may record a head approval: the
// coordinator, or the operator.
func (c Config) headApprovalBy(by string) bool {
	return by == "coordinator" || c.isOperator(by)
}

// headApprovals parses the head approvals in a bead's notes, oldest first.
// Lines by anyone other than the coordinator or operator are ignored.
func (c Config) headApprovals(notes string) []headApproval {
	var out []headApproval
	for _, m := range headApprovalLine.FindAllStringSubmatch(notes, -1) {
		at, err := time.Parse(time.RFC3339, m[4])
		if err != nil || !c.headApprovalBy(m[3]) {
			continue
		}
		out = append(out, headApproval{URL: m[1], Head: m[2], By: m[3], At: at})
	}
	return out
}

// headApprovalFor returns the head that the latest recorded approval of url
// approves, or "" and why there is none for head: none recorded, one for a
// different head (a new head voids it), or one too old.
func (c Config) headApprovalFor(notes, url, head string, now time.Time) (string, string) {
	var latest *headApproval
	for _, a := range c.headApprovals(notes) {
		if a.URL == url && (latest == nil || !a.At.Before(latest.At)) {
			latest = &a
		}
	}
	switch {
	case latest == nil:
		return "", fmt.Sprintf("no coordinator approval recorded for %s at %s", url, short(head))
	case head == "" || latest.Head != head:
		return "", fmt.Sprintf("the coordinator approved %s at %s, not the current head %s; a new head voids it", url, short(latest.Head), short(head))
	case now.Sub(latest.At) > approvalMaxAge || latest.At.After(now.Add(time.Hour)):
		return "", fmt.Sprintf("the coordinator's approval of %s at %s is older than 7 days", url, short(head))
	}
	return latest.Head, ""
}

// headApproved reports whether pr's policy carries a coordinator approval of
// exactly the head its current evidence is for.
func headApproved(pr *PR) bool {
	if pr == nil || pr.Policy == nil || !pr.Policy.Allowed || pr.Policy.HeadApproval == "" {
		return false
	}
	if pr.Policy.HeadApproval != pr.HeadSHA {
		return false
	}
	return pr.Gate == nil || pr.Gate.Head == pr.HeadSHA
}

type headApprovalEnv struct {
	show    func(id string) (Bead, error)
	note    func(id, text string) error
	enforce func(b Bead, by string) (string, error)
	getenv  func(string) string
	now     func() time.Time
}

func liveHeadApprovalEnv(cfg Config) headApprovalEnv {
	bd := Beads{}
	return headApprovalEnv{
		show:    bd.Show,
		note:    bd.Note,
		enforce: func(b Bead, by string) (string, error) { return cfg.enforce(b, "merge", by) },
		getenv:  os.Getenv,
		now:     time.Now,
	}
}

const headApprovalUsage = `usage:
  quartermaster review approve <bead> --pr <url> --head <40-sha> --by coordinator [--reason "..."]
  quartermaster review check <bead> --pr <url> --head <40-sha>`

type headApprovalOpts struct {
	PR, Head, By, Reason string
}

// headApprovalCmd runs review approve and review check.
func headApprovalCmd(cfg Config, env headApprovalEnv, sub string, args []string, w io.Writer) error {
	fs := flag.NewFlagSet("review "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var o headApprovalOpts
	fs.StringVar(&o.PR, "pr", "", "pull request URL")
	fs.StringVar(&o.Head, "head", "", "full head commit SHA")
	if sub == "approve" {
		fs.StringVar(&o.By, "by", "", "coordinator or the operator")
		fs.StringVar(&o.Reason, "reason", "", "the evidence for the approval")
	}
	pos, err := interspersed(fs, args)
	if err != nil {
		return fmt.Errorf("%w\n%s", err, headApprovalUsage)
	}
	return recordOrCheckHeadApproval(cfg, env, sub, pos, o, w)
}

func recordOrCheckHeadApproval(cfg Config, env headApprovalEnv, sub string, pos []string, o headApprovalOpts, w io.Writer) error {
	if len(pos) != 1 || (sub != "approve" && sub != "check") {
		return errors.New(headApprovalUsage)
	}
	id := pos[0]
	url := strings.TrimSpace(o.PR)
	head := strings.ToLower(strings.TrimSpace(o.Head))
	if url == "" || head == "" {
		return errors.New(headApprovalUsage)
	}
	if !fullSHA.MatchString(head) {
		return fmt.Errorf("--head must be the full 40-character commit SHA, not %q", o.Head)
	}
	if !prURL.MatchString(url) {
		return fmt.Errorf("--pr must be a pull request URL, not %q", url)
	}
	b, err := env.show(id)
	if err != nil {
		return err
	}
	if !slices.Contains(NotedPRs(b.Notes), url) {
		return fmt.Errorf("%s is not noted on %s (`PR: <url>`)", url, id)
	}
	now := env.now()
	if sub == "check" {
		if _, why := cfg.headApprovalFor(b.Notes, url, head, now); why != "" {
			return fmt.Errorf("%s: merge refused: %s (`quartermaster review approve %s --pr %s --head %s --by coordinator`)", id, why, id, url, head)
		}
		fmt.Fprintf(w, "%s: coordinator approval of %s at %s holds\n", id, url, short(head))
		return nil
	}
	by := strings.TrimSpace(o.By)
	if !cfg.headApprovalBy(by) {
		return fmt.Errorf("--by must be coordinator or %s, not %q", cfg.operatorName(), by)
	}
	if env.getenv("QUARTERMASTER_BEAD") == id {
		return fmt.Errorf("a worker can't approve its own bead's PR: %s's approval comes from the coordinator or %s", id, cfg.operatorName())
	}
	prefix, err := env.enforce(b, by)
	if err != nil {
		return err
	}
	text := fmt.Sprintf("%s %s at %s by %s on %s", headApprovalTag, url, head, by, now.UTC().Format(time.RFC3339))
	if r := strings.TrimSpace(o.Reason); r != "" {
		text += " — " + strings.ReplaceAll(r, "\n", " ")
	}
	if prefix != "" {
		text += "\n" + prefix + " approved merge of " + url + " at " + short(head)
	}
	if err := env.note(id, text); err != nil {
		return err
	}
	fmt.Fprintf(w, "%s: recorded approval of %s at %s by %s; a new head voids it\n", id, url, short(head), by)
	return nil
}
