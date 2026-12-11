package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A head approval is the coordinator's (or the operator's) approval of one PR
// at one exact head commit. `review approve` records it in quartermaster's
// journal on this host (the record that counts) and mirrors it to the bead as
// a note for people to read:
//
//	REVIEW APPROVED: <pr url> at <40-hex sha> by <who> on <RFC3339> — <reason>
//
// A note alone, such as one a worker writes with bd note, never counts.
// On a base branch that requires no approving review the approval stands in
// for the independent current-head review the merge gate otherwise demands, so
// a worker can merge a coordinator-approved PR without a forge review. It
// never waives anything else: threads, ownership, checks, task association and
// the autonomy dial all still apply, and where the forge requires a review it
// counts for nothing. A new head voids it, as does age past approvalMaxAge.
// `review approve` refuses a worker session: QUARTERMASTER_BEAD set on the
// process or on any ancestor, so `env -u` in a worker's shell doesn't hide it.
// It needs Linux /proc to see ancestors, and refuses where it can't read them.
// It always runs the bead's merge check on the dial, even for --by the
// operator, since a claimed name proves nothing. All of this guards against
// mistakes and casual misuse, not a worker running as the same Unix user
// that sets out to forge one: detaching from its process tree takes one
// command (setsid, systemd-run --user, at), and so does appending to the
// journal. A real boundary needs an identity
// the worker doesn't hold, such as the coordinator reviewing through its own
// forge account.

const (
	headApprovalTag     = "REVIEW APPROVED:"
	journalHeadApproval = "head-approval"
)

type headApproval struct {
	PR, Head, By string
	At           time.Time
}

// headApprovalBy reports whether by may record a head approval: the
// coordinator, or the operator.
func (c Config) headApprovalBy(by string) bool {
	return by == "coordinator" || c.isOperator(by)
}

var prURLParts = regexp.MustCompile(`^https?://([^/\s]+)/([^/\s]+)/([^/\s]+)/pulls?/(\d+)/?$`)

// canonicalPR names a PR as host/owner/repo#N, lower-cased, so GitHub's
// /pull/ and Gitea's /pulls/ URLs, and host or owner case, compare equal.
// It returns "" for anything that isn't a PR URL.
func canonicalPR(url string) string {
	m := prURLParts.FindStringSubmatch(strings.TrimSpace(url))
	if m == nil {
		return ""
	}
	return strings.ToLower(m[1]+"/"+m[2]+"/"+m[3]) + "#" + m[4]
}

// headApprovalsFrom picks bead's head approvals out of journal records, in
// the order they were written.
func (c Config) headApprovalsFrom(recs []journalRecord, bead string) []headApproval {
	var out []headApproval
	for _, r := range recs {
		if r.Kind != journalHeadApproval || r.Bead != bead || !r.Pass {
			continue
		}
		f := strings.Fields(r.Text)
		if len(f) != 3 || canonicalPR(f[0]) == "" || !fullSHA.MatchString(f[1]) || !c.headApprovalBy(f[2]) {
			continue
		}
		out = append(out, headApproval{PR: canonicalPR(f[0]), Head: f[1], By: f[2], At: r.At})
	}
	return out
}

// loadHeadApprovals reads bead's head approvals from the journal. Tests
// replace it.
var loadHeadApprovals = func(c Config, bead string, now time.Time) []headApproval {
	recs, err := readJournalCached(now.Add(-approvalMaxAge - time.Hour))
	if err != nil {
		return nil
	}
	return c.headApprovalsFrom(recs, bead)
}

var journalCache struct {
	sync.Mutex
	size  int64
	mod   time.Time
	since time.Time
	recs  []journalRecord
}

// readJournalCached is readJournal, reusing the last read while the file is
// unchanged: the ticker asks once per PR per tick.
func readJournalCached(since time.Time) ([]journalRecord, error) {
	fi, err := os.Stat(journalPath())
	if err != nil {
		return readJournal(since)
	}
	journalCache.Lock()
	defer journalCache.Unlock()
	if fi.Size() == journalCache.size && fi.ModTime().Equal(journalCache.mod) && !since.Before(journalCache.since) && journalCache.recs != nil {
		return journalCache.recs, nil
	}
	recs, err := readJournal(since)
	if err != nil {
		return nil, err
	}
	journalCache.size, journalCache.mod, journalCache.since, journalCache.recs = fi.Size(), fi.ModTime(), since, recs
	return recs, nil
}

// headApprovalFor returns the head that the latest approval of url (by the
// order recorded, not by any claimed time) approves, or "" and why there is
// none for head: none recorded, one for a different head (a new head voids
// it), or one too old. A record dated in the future is ignored.
func headApprovalFor(approvals []headApproval, url, head string, now time.Time) (string, string) {
	want := canonicalPR(url)
	var latest *headApproval
	for i := range approvals {
		a := approvals[i]
		if want == "" || a.PR != want || a.At.After(now.Add(time.Minute)) {
			continue
		}
		latest = &a
	}
	switch {
	case latest == nil:
		return "", fmt.Sprintf("no coordinator approval recorded for %s at %s", url, short(head))
	case head == "" || latest.Head != head:
		return "", fmt.Sprintf("the coordinator approved %s at %s, not the current head %s; a new head voids it", url, short(latest.Head), short(head))
	case now.Sub(latest.At) > approvalMaxAge:
		return "", fmt.Sprintf("the coordinator's approval of %s at %s is older than 7 days", url, short(head))
	}
	return latest.Head, ""
}

// headApproved reports whether a coordinator approval stands in for the
// independent review on pr: only where the forge requires no approving
// review, and only for exactly the head its current evidence is for.
func headApproved(pr *PR) bool {
	if pr == nil || pr.Policy == nil || !pr.Policy.Allowed || pr.Policy.HeadApproval == "" {
		return false
	}
	if requiresGitHubReview(pr) || pr.Policy.HeadApproval != pr.HeadSHA {
		return false
	}
	return pr.Gate == nil || pr.Gate.Head == pr.HeadSHA
}

// workerSessionOf returns the QUARTERMASTER_BEAD of this process or its
// nearest ancestor that has one, reading /proc. It fails closed: an error
// when the process tree can't be read to its root (no /proc, as on macOS, an
// unreadable or unparsable stat, or more than 64 hops), since "no worker
// found" must mean the walk finished. PID 1 is checked too, for containers
// whose agent runs as PID 1.
func workerSessionOf(getenv func(string) string, procRoot string, pid int) (string, error) {
	if v := getenv("QUARTERMASTER_BEAD"); v != "" {
		return v, nil
	}
	for range 64 {
		if pid < 1 {
			return "", nil // past the root
		}
		dir := filepath.Join(procRoot, strconv.Itoa(pid))
		if env, err := os.ReadFile(filepath.Join(dir, "environ")); err == nil {
			for _, kv := range strings.Split(string(env), "\x00") {
				if v, ok := strings.CutPrefix(kv, "QUARTERMASTER_BEAD="); ok && v != "" {
					return v, nil
				}
			}
		}
		if pid == 1 {
			return "", nil
		}
		stat, err := os.ReadFile(filepath.Join(dir, "stat"))
		if err != nil {
			return "", fmt.Errorf("can't read process %d's parent: %w", pid, err)
		}
		// pid (comm) state ppid ...: comm may hold spaces and parentheses.
		i := strings.LastIndexByte(string(stat), ')')
		if i < 0 {
			return "", fmt.Errorf("can't parse /proc/%d/stat", pid)
		}
		f := strings.Fields(string(stat[i+1:]))
		if len(f) < 2 {
			return "", fmt.Errorf("can't parse /proc/%d/stat", pid)
		}
		next, err := strconv.Atoi(f[1])
		if err != nil || next == pid {
			return "", fmt.Errorf("can't follow process %d's parent", pid)
		}
		pid = next
	}
	return "", errors.New("process tree deeper than 64")
}

type headApprovalEnv struct {
	show    func(id string) (Bead, error)
	note    func(id, text string) error
	enforce func(b Bead, by string) (string, error)
	// workerSession is the bead of the worker session this runs in, if
	// any; an error when that can't be told.
	workerSession func() (string, error)
	now           func() time.Time
	// approvals reads a bead's recorded approvals; record journals one.
	approvals func(bead string, now time.Time) []headApproval
	record    func(journalRecord) error
}

func liveHeadApprovalEnv(cfg Config) headApprovalEnv {
	bd := Beads{}
	return headApprovalEnv{
		show:          bd.Show,
		note:          bd.Note,
		enforce:       func(b Bead, by string) (string, error) { return cfg.enforce(b, "merge", by) },
		workerSession: func() (string, error) { return workerSessionOf(os.Getenv, "/proc", os.Getppid()) },
		now:           time.Now,
		approvals:     func(bead string, now time.Time) []headApproval { return loadHeadApprovals(cfg, bead, now) },
		record:        appendJournal,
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
	if canonicalPR(url) == "" {
		return fmt.Errorf("--pr must be a pull request URL, not %q", url)
	}
	b, err := env.show(id)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(NotedPRs(b.Notes), func(n string) bool { return canonicalPR(n) == canonicalPR(url) }) {
		return fmt.Errorf("%s is not noted on %s (`PR: <url>`)", url, id)
	}
	now := env.now()
	if sub == "check" {
		if _, why := headApprovalFor(env.approvals(id, now), url, head, now); why != "" {
			return fmt.Errorf("%s: merge refused: %s (`quartermaster review approve %s --pr %s --head %s --by coordinator`)", id, why, id, url, head)
		}
		fmt.Fprintf(w, "%s: coordinator approval of %s at %s holds\n", id, url, short(head))
		return nil
	}
	by := strings.TrimSpace(o.By)
	if !cfg.headApprovalBy(by) {
		return fmt.Errorf("--by must be coordinator or %s, not %q", cfg.operatorName(), by)
	}
	worker, err := env.workerSession()
	if err != nil {
		return fmt.Errorf("can't tell whether this is a worker session (%v), so no approval is recorded; review approve needs Linux /proc", err)
	}
	if worker != "" {
		return fmt.Errorf("a worker (%s) can't record a merge approval: %s's comes from the coordinator or %s", worker, id, cfg.operatorName())
	}
	// The dial runs whoever is named: --by the operator would otherwise skip
	// it, and anyone can type the operator's name.
	prefix, err := env.enforce(b, "coordinator")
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
	// The note first: a note without a record counts for nothing, while a
	// record without its note would be an approval no one can see.
	if err := env.note(id, text); err != nil {
		return err
	}
	if err := env.record(journalRecord{At: now, Kind: journalHeadApproval, Bead: id, Class: -1, Action: "merge", Pass: true, Text: url + " " + head + " " + by}); err != nil {
		return fmt.Errorf("noted on %s but not recorded, so it doesn't count: %w", id, err)
	}
	fmt.Fprintf(w, "%s: recorded approval of %s at %s by %s; a new head voids it\n", id, url, short(head), by)
	return nil
}
