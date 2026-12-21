package main

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// claudeJSONFixture is a .claude.json with settings trustRoleDir must keep: a
// declined repo, a number past float64, characters Go escapes by default.
const claudeJSONFixture = `{
  "numStartups": 12345678901234567890,
  "tip": "a <b> & c",
  "projects": {
    "/home/u/src/infra": {"hasTrustDialogAccepted": false, "allowedTools": ["Bash(ls:*)"]},
    "/home/u/src/other": {"hasTrustDialogAccepted": true}
  },
  "mcpServers": {"x": {"command": "x"}}
}`

// claudeJSON points quartermaster at a private state dir and .claude.json.
func claudeJSON(t *testing.T, content string) (path string) {
	t.Helper()
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	path = filepath.Join(dir, ".claude.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// trusted lists the projects path marks trusted.
func trusted(t *testing.T, path string) []string {
	t.Helper()
	var f struct {
		Projects map[string]struct {
			HasTrustDialogAccepted bool `json:"hasTrustDialogAccepted"`
		} `json:"projects"`
	}
	if err := json.Unmarshal([]byte(readFile(t, path)), &f); err != nil {
		t.Fatal(err)
	}
	var out []string
	for p, v := range f.Projects {
		if v.HasTrustDialogAccepted {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

func newRoleDir(t *testing.T, id string) string {
	t.Helper()
	dir, err := ensureRoleDir(id)
	if err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return real
}

func TestTrustRoleDirMarksOnlyThatDir(t *testing.T) {
	path := claudeJSON(t, claudeJSONFixture)
	dir := newRoleDir(t, "task-7")
	newRoleDir(t, "task-8")
	if err := trustRoleDir("task-7"); err != nil {
		t.Fatal(err)
	}
	want := []string{"/home/u/src/other", dir}
	slices.Sort(want)
	if got := trusted(t, path); !slices.Equal(got, want) {
		t.Errorf("trusted = %q, want %q", got, want)
	}

	// Everything else is as it was.
	decode := func(s string) (m map[string]any) {
		d := json.NewDecoder(strings.NewReader(s))
		d.UseNumber()
		if err := d.Decode(&m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	after := readFile(t, path)
	got := decode(after)
	maps.DeleteFunc(got["projects"].(map[string]any), func(k string, _ any) bool { return k == dir })
	if want := decode(claudeJSONFixture); !reflect.DeepEqual(got, want) {
		t.Errorf("other settings changed:\n%v\nwant\n%v", got, want)
	}
	if !strings.Contains(after, "a <b> & c") {
		t.Errorf("text was escaped:\n%s", after)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", fi.Mode())
	}
	left, _ := os.ReadDir(filepath.Dir(path))
	if len(left) != 1 {
		t.Errorf("lock or temp file left behind: %v", left)
	}

	// Already trusted: the file isn't written again.
	if err := trustRoleDir("task-7"); err != nil || readFile(t, path) != after {
		t.Errorf("second trust: %v, or it rewrote the file", err)
	}
}

func TestTrustRoleDirRefuses(t *testing.T) {
	path := claudeJSON(t, claudeJSONFixture)
	outside := t.TempDir()
	newRoleDir(t, "full")
	full, _ := roleDir("full")
	if err := os.WriteFile(filepath.Join(full, "CLAUDE.md"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(rolesStateDir(), "link")); err != nil {
		t.Fatal(err)
	}
	// Nothing outside roles/, no link out of it, no folder with contents, and
	// not roles/ itself.
	for _, id := range []string{"", ".", "..", "../inbox", "/etc", outside, "a/b", "link", "full", "missing"} {
		if err := trustRoleDir(id); err == nil {
			t.Errorf("trustRoleDir(%q) succeeded", id)
		}
	}
	if got := readFile(t, path); got != claudeJSONFixture {
		t.Errorf("file changed:\n%s", got)
	}
}

func TestTrustRoleDirLeavesUnusableConfigAlone(t *testing.T) {
	for _, content := range []string{"", "{broken", `[]`, `{"projects": []}`} {
		path := claudeJSON(t, content)
		newRoleDir(t, "task-7")
		if err := trustRoleDir("task-7"); err == nil {
			t.Errorf("%q: no error", content)
		}
		if got := readFile(t, path); got != content {
			t.Errorf("%q became %q", content, got)
		}
	}
	path := claudeJSON(t, "")
	newRoleDir(t, "task-7")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := trustRoleDir("task-7"); err == nil {
		t.Error("no error for a missing file")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("file created: %v", err)
	}
}

func TestTrustRoleDirTakesClaudesLock(t *testing.T) {
	old := claudeLockWait
	t.Cleanup(func() { claudeLockWait = old })
	path := claudeJSON(t, claudeJSONFixture)
	dir := newRoleDir(t, "task-7")
	lock := path + ".lock"
	if err := os.Mkdir(lock, 0o700); err != nil {
		t.Fatal(err)
	}

	claudeLockWait = 60 * time.Millisecond
	if err := trustRoleDir("task-7"); err == nil || readFile(t, path) != claudeJSONFixture {
		t.Fatalf("wrote under Claude Code's lock (%v)", err)
	}
	if _, err := os.Stat(lock); err != nil {
		t.Fatalf("removed a lock it didn't hold: %v", err)
	}

	claudeLockWait = 10 * time.Second
	time.AfterFunc(50*time.Millisecond, func() { _ = os.Remove(lock) })
	if err := trustRoleDir("task-7"); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(trusted(t, path), dir) {
		t.Error("not trusted once the lock was free")
	}
}

func TestDispatchTrustsOnlyClaudeRoleDirs(t *testing.T) {
	for _, tc := range []struct {
		name, kind, role string
		want             bool
	}{
		{"claude reviewer", "claude", roleReviewer, true},
		{"claude investigator", "claude", roleInvestigator, true},
		{"codex reviewer", "codex", roleReviewer, false},
		{"claude worktree", "claude", roleImplementer, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := fakeRoleTools(t)
			path := claudeJSON(t, claudeJSONFixture)
			t.Setenv("FAKE_BEAD", `[{"id":"task-7","title":"T","status":"open","labels":["next","repo:infra"]}]`)
			msg, err := dispatch(hostsConfig(), newHerdr(), "task-7", DispatchOpts{Kind: tc.kind, Role: tc.role})
			if err != nil {
				t.Fatal(err)
			}
			if !hasLine(logLines(t, dir, "herdr"), "agent start task-7 --kind "+tc.kind) {
				t.Fatal("agent not started")
			}
			if !tc.want {
				if got := readFile(t, path); got != claudeJSONFixture {
					t.Errorf("file changed:\n%s", got)
				}
				return
			}
			rdir, _ := roleDir("task-7")
			if rdir, err = filepath.EvalSymlinks(rdir); err != nil {
				t.Fatal(err)
			}
			want := []string{"/home/u/src/other", rdir}
			slices.Sort(want)
			if got := trusted(t, path); !slices.Equal(got, want) {
				t.Errorf("trusted = %q, want %q (%s)", got, want, msg)
			}
		})
	}
}

func TestDispatchGoesOnWhenTrustFails(t *testing.T) {
	fakeRoleTools(t)
	claudeJSON(t, "{broken")
	t.Setenv("FAKE_BEAD", `[{"id":"task-7","title":"T","status":"open","labels":["next"]}]`)
	msg, err := dispatch(hostsConfig(), newHerdr(), "task-7", DispatchOpts{Kind: "claude", Role: roleReviewer})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "role dir not pre-trusted: ") {
		t.Errorf("msg = %q", msg)
	}
}
