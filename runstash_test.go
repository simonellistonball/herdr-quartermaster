package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
)

func testStash(t *testing.T) cmdStash {
	at := time.Date(2026, 12, 28, 13, 0, 0, 0, time.UTC)
	return cmdStash{dir: t.TempDir() + "/commands", now: func() time.Time { return at }}
}

func TestIsStoredCmdRun(t *testing.T) {
	for _, c := range []struct {
		args []string
		want bool
	}{
		{[]string{"7"}, true},
		{[]string{"7", "--again"}, true},
		{[]string{"--again", "12"}, true},
		{[]string{"--", "gh", "pr", "merge", "5"}, false},
		{[]string{"gh", "api", "x"}, false},
		{[]string{"7", "8"}, false},
		{[]string{"--again"}, false},
		{nil, false},
	} {
		if got := isStoredCmdRun(c.args); got != c.want {
			t.Errorf("%v: %v, want %v", c.args, got, c.want)
		}
	}
}

func TestCmdAddListShow(t *testing.T) {
	s := testStash(t)
	var out bytes.Buffer
	long := "cd ~/projects/homelab && git show x:secrets/config.sops.yaml | ssh k8s 'sops -d /dev/stdin >/dev/null && echo MAC-OK'\n"
	if err := cmdCmd(s, []string{"add", "--bead", "hub-bl60a"}, strings.NewReader(long), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "stored as 1") || !strings.Contains(out.String(), "! qm run 1") {
		t.Fatalf("add said %q", out.String())
	}
	out.Reset()
	if err := cmdCmd(s, []string{"add", "--", "echo", "two"}, strings.NewReader(""), &out); err != nil || !strings.Contains(out.String(), "stored as 2") {
		t.Fatalf("add args: %v %q", err, out.String())
	}
	out.Reset()
	if err := cmdCmd(s, []string{"show", "1"}, nil, &out); err != nil || out.String() != strings.TrimSpace(long)+"\n" {
		t.Fatalf("show: %v %q", err, out.String())
	}
	out.Reset()
	if err := cmdCmd(s, nil, nil, &out); err != nil || !strings.Contains(out.String(), "hub-bl60a") || !strings.Contains(out.String(), "echo two") {
		t.Fatalf("list: %v %q", err, out.String())
	}
	if err := cmdCmd(s, []string{"add"}, strings.NewReader("  \n"), &out); err == nil {
		t.Fatal("an empty command was stored")
	}
}

func TestRunStoredCmd(t *testing.T) {
	s := testStash(t)
	if _, err := s.add(`printf 'it ran %s' "$(echo ok)"`, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.add("exit 3", "", ""); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if err := runStoredCmd(s, []string{"1"}, strings.NewReader(""), &out, &errb); err != nil {
		t.Fatal(err)
	}
	if out.String() != "it ran ok" || !strings.Contains(errb.String(), `$ printf 'it ran %s'`) {
		t.Fatalf("out %q err %q", out.String(), errb.String())
	}
	// A success does not run again by accident; --again does.
	if err := runStoredCmd(s, []string{"1"}, strings.NewReader(""), &out, &errb); err == nil || !strings.Contains(err.Error(), "--again") {
		t.Fatalf("rerun: %v", err)
	}
	out.Reset()
	if err := runStoredCmd(s, []string{"1", "--again"}, strings.NewReader(""), &out, &errb); err != nil || out.String() != "it ran ok" {
		t.Fatalf("--again: %v %q", err, out.String())
	}
	// A failure passes its exit code through, is recorded, and may be retried.
	err := runStoredCmd(s, []string{"2"}, strings.NewReader(""), &out, &errb)
	var ee *exitError
	if !errors.As(err, &ee) || ee.code != 3 {
		t.Fatalf("exit: %v", err)
	}
	c, _ := s.get(2)
	if len(c.Runs) != 1 || c.Runs[0].Exit != 3 {
		t.Fatalf("runs %+v", c.Runs)
	}
	if err := runStoredCmd(s, []string{"2"}, strings.NewReader(""), &out, &errb); !errors.As(err, &ee) {
		t.Fatalf("retry after failure: %v", err)
	}
	if err := runStoredCmd(s, []string{"9"}, strings.NewReader(""), &out, &errb); err == nil {
		t.Fatal("ran a command that was never stored")
	}
}
