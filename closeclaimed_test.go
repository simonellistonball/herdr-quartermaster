package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeAssigneeBD puts a bd on PATH that, like the real one, refuses to close
// a bead whose assignee ($FAKE_ASSIGNEE) is not the acting $BEADS_ACTOR. It
// logs "<actor> <argv>" per call to bd.log and answers show with $FAKE_BEAD.
func fakeAssigneeBD(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
echo "$BEADS_ACTOR $*" >> "$LOG/bd.log"
case "$1" in
show) printf "%s\n" "$FAKE_BEAD" ;;
close)
  if [ -n "$FAKE_ASSIGNEE" ] && [ "$FAKE_ASSIGNEE" != "$BEADS_ACTOR" ]; then
    echo "Error: cannot close $2: assignee is \"$FAKE_ASSIGNEE\", actor is \"$BEADS_ACTOR\"; reclaim or use --force" >&2
    exit 1
  fi ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "bd"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOG", dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	t.Setenv("BEADS_DIR", "")
	return dir
}

func bdLog(t *testing.T, dir string) string {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(dir, "bd.log"))
	return string(b)
}

// A bead dispatch claimed as the agent kind ("claude") closes through
// `quartermaster close --by worker` from a pane whose BEADS_ACTOR is the
// workspace pane, without a needs_me or --force.
func TestCloseDispatchClaimedFromPaneWithOtherActor(t *testing.T) {
	dir := fakeAssigneeBD(t)
	t.Setenv("BEADS_ACTOR", "basis/herdr-wQ9:p1")
	t.Setenv("FAKE_ASSIGNEE", "claude")
	b := noPRBead()
	b.Notes = "PR: https://github.com/o/r/pull/7"
	b.Assignee = "claude"
	js, _ := json.Marshal([]Bead{b})
	t.Setenv("FAKE_BEAD", string(js))

	env := liveCloseEnv(defaultConfig())
	env.enforce = func(Bead, string) (string, error) { return "", nil }
	if err := closeBead(defaultConfig(), env, b.ID, "merged", "worker", io.Discard); err != nil {
		t.Fatalf("close as worker from a pane with another actor: %v\nbd log:\n%s", err, bdLog(t, dir))
	}
	log := bdLog(t, dir)
	if !strings.Contains(log, "claude close "+b.ID+" --reason merged") {
		t.Fatalf("bd close should run as the dispatch claimer, log:\n%s", log)
	}
	if strings.Contains(log, "--force") || strings.Contains(log, "needs_me") {
		t.Fatalf("close must not force or escalate, log:\n%s", log)
	}
}

// A bead claimed by someone who is not a dispatch actor keeps bd's guard: the
// worker cannot close a person's claim by going through quartermaster.
func TestCloseKeepsGuardForNonDispatchAssignee(t *testing.T) {
	dir := fakeAssigneeBD(t)
	t.Setenv("BEADS_ACTOR", "basis/herdr-wQ9:p1")
	t.Setenv("FAKE_ASSIGNEE", "seb")
	b := noPRBead()
	b.Assignee = "seb"
	if err := (Beads{}).CloseClaimed(b, "merged"); err == nil || !strings.Contains(err.Error(), `assignee is "seb"`) {
		t.Fatalf("want bd's assignee refusal, got %v\nlog:\n%s", err, bdLog(t, dir))
	}
	if log := bdLog(t, dir); !strings.HasPrefix(log, "basis/herdr-wQ9:p1 close ") {
		t.Fatalf("a non-dispatch claim closes as the caller, log:\n%s", log)
	}
}

func TestCloseActor(t *testing.T) {
	for assignee, want := range map[string]string{
		"claude": "claude", "codex": "codex", "pi": "pi",
		"": "", "seb": "", "basis/herdr-wQ9:p1": "",
	} {
		if got := closeActor(Bead{Assignee: assignee}); got != want {
			t.Errorf("closeActor(%q) = %q, want %q", assignee, got, want)
		}
	}
}
