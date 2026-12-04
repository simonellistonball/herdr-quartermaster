package main

// An end-to-end run against a real herdr-core: a private hc session (its own
// HC_SESSION and XDG directories, never the user's core), quartermaster's own
// dispatch, resume, park and resolve, and a fake claude that reports its
// status with the very hook commands quartermaster gives the real one.
//
// Skipped unless an hc binary is found: $HC_TEST_BIN, else hc on PATH.
//
//	HC_TEST_BIN=/path/to/hc go test -run TestHCIntegration -v .

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func hcTestBin(t *testing.T) string {
	t.Helper()
	if b := os.Getenv("HC_TEST_BIN"); b != "" {
		return b
	}
	b, err := exec.LookPath("hc")
	if err != nil {
		t.Skip("no hc: set HC_TEST_BIN or put hc on PATH")
	}
	return b
}

// privateHC points this test's hc client at a core of its own and stops it
// at the end.
func privateHC(t *testing.T, bin string) {
	t.Helper()
	// Socket paths must stay short (macOS allows 103 bytes, and hc's holder
	// sockets add ~25 to the session's), so a long $TMPDIR gives way to /tmp.
	base := os.TempDir()
	if len(base) > 40 && isDir("/tmp") {
		base = "/tmp"
	}
	run, err := os.MkdirTemp(base, "qmhc")
	if err != nil {
		t.Fatal(err)
	}
	var id [4]byte
	rand.Read(id[:])
	home := t.TempDir()
	for k, v := range map[string]string{
		"HC_SESSION":      "qmtest-" + hex.EncodeToString(id[:]),
		"HC_SOCKET":       "",
		"HC_BIN_PATH":     bin,
		"XDG_RUNTIME_DIR": run,
		"XDG_STATE_HOME":  filepath.Join(home, "state"),
		"XDG_CONFIG_HOME": filepath.Join(home, "config"),
		"XDG_DATA_HOME":   filepath.Join(home, "data"),
		"XDG_CACHE_HOME":  filepath.Join(home, "cache"),
	} {
		t.Setenv(k, v)
	}
	if out, err := exec.Command(bin, "server", "start", "--json").CombinedOutput(); err != nil {
		t.Fatalf("hc server start: %v: %s", err, out)
	}
	t.Cleanup(func() {
		exec.Command(bin, "server", "stop", "--json").Run()
		os.RemoveAll(run)
	})
}

// fakeClaude is a claude that reads one line per turn and reports status by
// running quartermaster's hook commands as child processes, as Claude Code
// runs its hooks. "slow" takes 3s; "/exit" exits.
func fakeClaude(t *testing.T, dir string) {
	t.Helper()
	hooks := filepath.Join(dir, "hooks")
	os.MkdirAll(hooks, 0o755)
	for name, cmd := range map[string]string{
		"idle": hcStatusHook("idle", ""), "working": hcStatusHook("working", ""), "done": hcStatusHook("done", ""),
	} {
		if err := os.WriteFile(filepath.Join(hooks, name+".sh"), []byte(cmd+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	script := `#!/bin/sh
printf '%s\n' "$@" > "$LOG/claude-args.log"
env > "$LOG/claude-env.log"
H=` + shellQuote(hooks) + `
# Raw-ish input, as a real agent's TUI: a canonical tty caps a line at
# MAX_CANON (1024 bytes on macOS) and the brief's lines are longer.
stty -icanon 2>/dev/null
sh "$H/idle.sh"
echo "fake claude ready"
while IFS= read -r line; do
  [ "$line" = /exit ] && exit 0
  [ -z "$line" ] && continue
  sh "$H/working.sh"
  case "$line" in slow) sleep 3 ;; esac
  echo "got: $line"
  sh "$H/done.sh"
done
`
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	// bd answers list as well as show, so resume finds the bead active.
	bd := `#!/bin/sh
echo "$*" >> "$LOG/bd.log"
case "$1" in show|list) echo "$FAKE_BEAD" ;; esac
`
	if err := os.WriteFile(filepath.Join(dir, "bd"), []byte(bd), 0o755); err != nil {
		t.Fatal(err)
	}
}

// eventually polls cond every 200ms until it holds or d passes.
func eventually(t *testing.T, d time.Duration, what string, cond func() (bool, string)) {
	t.Helper()
	var last string
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		var ok bool
		if ok, last = cond(); ok {
			return
		}
	}
	t.Fatalf("%s: still %s after %s", what, last, d)
}

func agentNamed(t *testing.T, h Herdr, name string) *Agent {
	t.Helper()
	agents, err := h.Agents()
	if err != nil {
		t.Fatal(err)
	}
	for i := range agents {
		if agents[i].Name == name {
			return &agents[i]
		}
	}
	return nil
}

func TestHCIntegration(t *testing.T) {
	bin := hcTestBin(t)
	dir := fakeTools(t)
	fakeClaude(t, dir)
	privateHC(t, bin)
	t.Setenv("QUARTERMASTER_MUX", "hc")
	defer setMux(muxConfig)
	setMux(MuxConfig{})
	t.Setenv("FAKE_BEAD", `[{"id":"b-1","title":"Do the thing","status":"in_progress","assignee":"claude","labels":["next"]}]`)

	cfg := defaultConfig()
	cfg.Repo = gitInit(t)
	cfg.BranchPrefix = "qm/"
	// The core's PATH is its login's; the worker finds the fakes through the
	// environment dispatch exports before the agent starts.
	cfg.Agents = map[string]AgentConfig{"claude": {Env: []string{"PATH=" + os.Getenv("PATH"), "LOG=" + dir}}}
	h := newHerdr()
	if _, ok := h.mux.(*hcBackend); !ok {
		t.Fatalf("backend %T", h.mux)
	}

	// A live coordinator terminal: workers become its children.
	hb := h.mux.(*hcBackend)
	coordRes, err := hb.client.call("terminal.run", map[string]any{
		"name": "qm-coord-test", "line": "sleep 600", "no_parent": true, "no_notify": true,
		"labels": map[string]string{hcLabelRole: "coordinator", hcLabelTool: toolName},
	}, callTimeout)
	if err != nil {
		t.Fatal(err)
	}
	var coordT hcTerminal
	_ = json.Unmarshal(coordRes, &coordT)
	if coordT.Address == "" {
		t.Fatalf("coordinator terminal: %s", coordRes)
	}

	// dispatch -> the worker starts, reports idle, gets its brief.
	msg, err := dispatch(cfg, h, "b-1", DispatchOpts{Kind: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(msg, "started claude on b-1 (b-1, branch qm/b-1") {
		t.Fatalf("dispatch said %q", msg)
	}
	a := agentNamed(t, h, "b-1")
	if a == nil || a.Kind != "claude" || !strings.Contains(a.Cwd, "repo.worktrees/qm-b-1") {
		t.Fatalf("agent %+v", a)
	}
	if res, err := h.mux.(*hcBackend).client.call("terminal.get", map[string]any{"terminal": "b-1"}, callTimeout); err != nil {
		t.Fatal(err)
	} else if s := string(res); !strings.Contains(s, `"qm.bead":"b-1"`) || !strings.Contains(s, `"qm.worktree":"`) || !strings.Contains(s, "repo.worktrees/qm-b-1") {
		t.Errorf("worker terminal lacks qm.bead / qm.worktree: %s", s)
	}
	if res, err := hb.client.call("terminal.get", map[string]any{"terminal": "b-1"}, callTimeout); err != nil {
		t.Fatal(err)
	} else if !strings.Contains(string(res), `"parent":"`+coordT.Address+`"`) {
		t.Errorf("worker is not the coordinator's (%s) child: %s", coordT.Address, res)
	}
	eventually(t, 30*time.Second, "brief delivered and settled", func() (bool, string) {
		screen, _ := h.Read("b-1", 200, callTimeout)
		a := agentNamed(t, h, "b-1")
		return a != nil && a.Status == "done" && strings.Contains(screen, "got: You are the quartermaster worker for bead b-1"), a.Status
	})
	args, _ := os.ReadFile(filepath.Join(dir, "claude-args.log"))
	if !strings.Contains(string(args), "--settings\n") || !strings.Contains(string(args), "7501") {
		t.Errorf("claude started without the status hooks: %s", args)
	}
	env, _ := os.ReadFile(filepath.Join(dir, "claude-env.log"))
	for _, want := range []string{"BEADS_ACTOR=claude", "QUARTERMASTER_MUX=hc", "QUARTERMASTER_AGENT=b-1", "HC_TERMINAL_ID="} {
		if !strings.Contains(string(env), want) {
			t.Errorf("worker env lacks %s", want)
		}
	}
	if bdLog := strings.Join(logLines(t, dir, "bd"), "\n"); !strings.Contains(bdLog, "update b-1") && !strings.Contains(bdLog, "claim") {
		t.Logf("bd calls:\n%s", bdLog)
	}

	// A second dispatch finds the worker instead of starting another.
	if msg, err := dispatch(cfg, h, "b-1", DispatchOpts{Kind: "claude"}); err != nil || !strings.Contains(msg, "already has an agent") {
		t.Fatalf("second dispatch: %q %v", msg, err)
	}

	// prompt -> working -> settled (done), as the ticker sees it.
	if err := h.Prompt("b-1", "slow"); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, "working", func() (bool, string) {
		a := agentNamed(t, h, "b-1")
		screen, _ := h.Read("b-1", 8, callTimeout)
		return a != nil && a.Status == "working", a.Status + "\n" + screen
	})
	eventually(t, 10*time.Second, "settled", func() (bool, string) {
		a := agentNamed(t, h, "b-1")
		return a != nil && agentReady(a), a.Status
	})

	// Sidebar tokens ride on labels; launch args are visible to the checks.
	if err := h.ReportState(a.PaneID, map[string]string{"sh_state": "needs you: x", "sh_rank": "0-b-1"}, time.Minute); err != nil {
		t.Fatal(err)
	}
	if got := agentNamed(t, h, "b-1"); got.Tokens["sh_state"] != "needs you: x" {
		t.Errorf("tokens %v", got.Tokens)
	}
	argv, err := h.ForegroundArgv("b-1")
	if err != nil || !launchedWith(argv, []string{"--settings"}) {
		t.Errorf("argv %q %v", argv, err)
	}
	if err := h.SendKeys("b-1", "k", "e", "y", "s", "enter"); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, "keys typed", func() (bool, string) {
		screen, _ := h.Read("b-1", 5, callTimeout)
		return strings.Contains(screen, "got: keys"), screen
	})

	// park -> the terminal goes, the worktree stays; resume brings it back.
	if err := parkCmd(cfg, h, []string{"b-1"}, os.Stderr); err != nil {
		t.Fatal(err)
	}
	if agentNamed(t, h, "b-1") != nil {
		t.Fatal("parked worker still listed")
	}
	if wts, err := h.Worktrees(cfg.Repo); err != nil || len(wts) != 2 || !strings.HasPrefix(wts[1].Branch, "qm/b-1") {
		t.Fatalf("worktrees after park %+v %v", wts, err)
	}
	out, err := resume(cfg, h, []string{"b-1"}, "", "human")
	if err != nil || len(out) != 1 || !strings.HasPrefix(out[0], "resumed claude on b-1") {
		t.Fatalf("resume %q %v", out, err)
	}
	eventually(t, 15*time.Second, "resumed and settled", func() (bool, string) {
		screen, _ := h.Read("b-1", 50, callTimeout)
		a := agentNamed(t, h, "b-1")
		return a != nil && agentReady(a) && strings.Contains(screen, "got: [quartermaster] You were resumed"), screen
	})
	args, _ = os.ReadFile(filepath.Join(dir, "claude-args.log"))
	if !strings.HasPrefix(string(args), "--continue\n") && !strings.Contains(string(args), "--continue") {
		t.Errorf("resumed without --continue: %s", args)
	}

	// resolve on a closed bead whose worker is still alive (idle): it ends the
	// worker's terminal, then removes the worktree with git (on herdr closing
	// the workspace did both).
	eventually(t, 10*time.Second, "settled before resolve", func() (bool, string) {
		a := agentNamed(t, h, "b-1")
		return a != nil && agentReady(a), "not ready"
	})
	t.Setenv("FAKE_BEAD", `[{"id":"b-1","title":"Do the thing","status":"closed","assignee":"claude"}]`)
	res, err := resolve(cfg, h, "b-1", false)
	if err != nil || !strings.HasPrefix(res, "removed worktree ") {
		t.Fatalf("resolve %q %v", res, err)
	}
	if a := agentNamed(t, h, "b-1"); a != nil {
		t.Fatalf("resolve left the worker running: %+v", a)
	}
	if wts, _ := h.Worktrees(cfg.Repo); len(wts) != 1 {
		t.Fatalf("worktree left: %+v", wts)
	}

	// The agent view and notifications land in hc documents.
	if err := setView(viewRPC()); err != nil {
		t.Fatal(err)
	}
	if err := h.Notify("quartermaster: test", "body"); err != nil {
		t.Fatal(err)
	}
}
