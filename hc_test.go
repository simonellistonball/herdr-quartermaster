package main

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeHC is an hc core on a unix socket: each request goes to handle, and
// every call is recorded.
type fakeHC struct {
	t      *testing.T
	socket string
	mu     sync.Mutex
	calls  []fakeCall
	handle func(method string, params map[string]any) (any, *hcError)
}

type fakeCall struct {
	Method string
	Params map[string]any
}

func newFakeHC(t *testing.T, handle func(method string, params map[string]any) (any, *hcError)) *fakeHC {
	t.Helper()
	// Unix socket paths are short (macOS: 103 bytes); t.TempDir can be longer.
	dir, err := os.MkdirTemp("", "qmhc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	f := &fakeHC{t: t, socket: filepath.Join(dir, "s.sock"), handle: handle}
	ln, err := net.Listen("unix", f.socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(conn)
		}
	}()
	return f
}

func (f *fakeHC) serve(conn net.Conn) {
	defer conn.Close()
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return
	}
	var req struct {
		ID     any            `json:"id"`
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	if json.Unmarshal(line, &req) != nil {
		return
	}
	f.mu.Lock()
	f.calls = append(f.calls, fakeCall{req.Method, req.Params})
	f.mu.Unlock()
	res, e := f.handle(req.Method, req.Params)
	resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
	if e != nil {
		resp["error"] = map[string]any{"code": -32000, "message": e.Message, "data": map[string]any{"kind": e.Kind, "hint": e.Hint}}
	} else {
		resp["result"] = res
	}
	// A notification first, as an events subscriber would see: the client
	// must skip it.
	_, _ = conn.Write([]byte(`{"jsonrpc":"2.0","method":"heartbeat","params":{"seq":1}}` + "\n"))
	b, _ := json.Marshal(resp)
	_, _ = conn.Write(append(b, '\n'))
}

func (f *fakeHC) methods() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		out = append(out, c.Method)
	}
	return out
}

func (f *fakeHC) last(method string) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.calls) - 1; i >= 0; i-- {
		if f.calls[i].Method == method {
			return f.calls[i].Params
		}
	}
	f.t.Fatalf("no %s call in %v", method, f.calls)
	return nil
}

// testHC is an hc backend on f, with no waiting.
func testHC(f *fakeHC) *hcBackend {
	b := newHCBackend(MuxConfig{Socket: f.socket})
	b.client.bin = ""
	b.sleep = func(time.Duration) {}
	return b
}

func TestHCSelectedByConfigAndEnv(t *testing.T) {
	defer setMux(muxConfig)
	setMux(MuxConfig{})
	t.Setenv("QUARTERMASTER_MUX", "")
	if newHerdr().mux != nil {
		t.Fatal("herdr is the default")
	}
	setMux(MuxConfig{Backend: "hc"})
	h := newHerdr()
	if _, ok := h.mux.(*hcBackend); !ok {
		t.Fatalf("[mux] backend = hc gave %T", h.mux)
	}
	// Anything still shelling out to herdr refuses instead of running it.
	if _, err := h.call(callTimeout, "pane", "process-info"); err == nil || !strings.Contains(err.Error(), "not supported on the hc backend") {
		t.Fatalf("herdr call on hc: %v", err)
	}
	t.Setenv("QUARTERMASTER_MUX", "herdr")
	if newHerdr().mux != nil {
		t.Fatal("QUARTERMASTER_MUX=herdr overrides the config")
	}
	if err := (MuxConfig{Backend: "tmux"}).validate(); err == nil {
		t.Fatal("unknown backend accepted")
	}
}

func TestHCSocketPath(t *testing.T) {
	for _, k := range []string{"HC_SOCKET", "HC_SESSION", "XDG_RUNTIME_DIR", "XDG_STATE_HOME"} {
		t.Setenv(k, "")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if got := hcSocketPath(MuxConfig{Socket: "/s/x.sock"}); got != "/s/x.sock" {
		t.Errorf("[mux] socket: %s", got)
	}
	t.Setenv("HC_SOCKET", "/env/hc.sock")
	if got := hcSocketPath(MuxConfig{}); got != "/env/hc.sock" {
		t.Errorf("HC_SOCKET: %s", got)
	}
	t.Setenv("HC_SOCKET", "")
	t.Setenv("XDG_RUNTIME_DIR", "/run/me")
	t.Setenv("HC_SESSION", "qm")
	if got := hcSocketPath(MuxConfig{}); got != "/run/me/herdr-core/qm.sock" {
		t.Errorf("runtime dir: %s", got)
	}
	conf := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "herdr-core")
	os.MkdirAll(conf, 0o755)
	os.WriteFile(filepath.Join(conf, "config.toml"), []byte(`socket = "/cfg/hc.sock"`+"\n"), 0o644)
	if got := hcSocketPath(MuxConfig{}); got != "/cfg/hc.sock" {
		t.Errorf("herdr-core config socket: %s", got)
	}
	os.Remove(filepath.Join(conf, "config.toml"))
	t.Setenv("XDG_RUNTIME_DIR", "")
	t.Setenv("XDG_STATE_HOME", "/state")
	if _, err := os.Stat("/run/user"); err != nil {
		if got := hcSocketPath(MuxConfig{}); got != "/state/herdr-core/qm/qm.sock" {
			t.Errorf("state fallback: %s", got)
		}
	}
}

func TestHCAgents(t *testing.T) {
	terms := []map[string]any{
		{"address": "t1", "name": "hub-12", "state": "live", "cwd": "/w/hub-12", "created_ms": 5,
			"labels": map[string]any{hcLabelTool: toolName, hcLabelKind: "claude", "qm.sh_state": "needs you", "qm.sh_rank": "0-hub-12", "other": "x"},
			"status": map[string]any{"state": "done", "app": "claude"}, "status_ms": 99, "reported": true,
			"foreground": map[string]any{"argv": []string{"claude"}, "cwd": "/w/hub-12/sub", "name": "claude", "pid": 1}},
		{"address": "t2", "name": "quartermaster", "state": "live", "labels": map[string]any{hcLabelKind: "claude"}, "status": map[string]any{"state": "error"}},
		{"address": "t3", "state": "live", "labels": map[string]any{}},                                                                              // a shell: no agent
		{"address": "t4", "state": "live", "labels": map[string]any{}, "reported": true, "status": map[string]any{"state": "working", "app": "pi"}}, // a person's pi
		{"address": "t5", "name": "gone", "state": "finished", "labels": map[string]any{hcLabelKind: "claude"}},
		{"address": "box/t1", "name": "far-1", "state": "live", "labels": map[string]any{hcLabelKind: "codex"}, "reported": true},
	}
	f := newFakeHC(t, func(m string, p map[string]any) (any, *hcError) {
		return map[string]any{"terminals": terms, "hidden_finished": 0, "machines": []any{}}, nil
	})
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	b := testHC(f)
	got, err := b.Agents(muxWhere{Host: localHost})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, a := range got {
		names = append(names, a.Name)
	}
	if !slices.Equal(names, []string{"hub-12", "quartermaster", "t4"}) {
		t.Fatalf("local agents %v", names)
	}
	w := got[0]
	if w.Kind != "claude" || w.Status != "done" || w.PaneID != "t1" || w.Cwd != "/w/hub-12/sub" || w.Seq != 99 || w.Host != localHost {
		t.Errorf("worker %+v", w)
	}
	if w.Tokens["sh_state"] != "needs you" || w.Tokens["sh_rank"] != "0-hub-12" || len(w.Tokens) != 2 {
		t.Errorf("tokens %v", w.Tokens)
	}
	if got[1].Status != "blocked" {
		t.Errorf("error should read as blocked: %+v", got[1])
	}
	if got[2].Kind != "pi" || got[2].Status != "working" {
		t.Errorf("a person's pi: %+v", got[2])
	}
	far, err := b.Agents(muxWhere{Machine: "box", Host: "server"})
	if err != nil || len(far) != 1 || far[0].Name != "far-1" || far[0].PaneID != "box/t1" || far[0].Host != "server" || far[0].Status != "unknown" {
		t.Fatalf("machine agents %+v %v", far, err)
	}
	if p := f.last("terminal.list"); p["all"] != false {
		t.Errorf("list params %v", p)
	}
}

func gitInit(t *testing.T) string {
	t.Helper()
	// Resolved, since git reports real paths (macOS: /var is /private/var).
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(tmp, "repo")
	for _, args := range [][]string{
		{"init", "-q", "-b", "main", repo},
		{"-C", repo, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	return repo
}

// liveIdle answers terminal.get with an idle agent and terminal.run with its
// record.
func liveIdle(m string, p map[string]any) (any, *hcError) {
	switch m {
	case "terminal.get":
		return map[string]any{"address": "t9", "name": p["terminal"], "state": "live", "status": map[string]any{"state": "idle"}}, nil
	case "terminal.run":
		return map[string]any{"address": "t9", "name": p["name"], "state": "live"}, nil
	case "terminal.list":
		return map[string]any{"terminals": []any{
			map[string]any{"address": "t2", "name": "hub-1", "state": "finished"},
			map[string]any{"address": "t3", "name": "other", "state": "finished"},
		}}, nil
	}
	return map[string]any{}, nil
}

func TestHCWorktreeAndAgentStart(t *testing.T) {
	f := newFakeHC(t, liveIdle)
	repo := gitInit(t)
	h := Herdr{mux: testHC(f)}
	opened, err := h.WorktreeCreate(repo, "qm/hub-1", "main", "hub-1", false)
	if err != nil {
		t.Fatal(err)
	}
	want := repo + ".worktrees/qm-hub-1"
	if opened.PaneID != "hub-1" || opened.Path != want || opened.WorkspaceID != "" {
		t.Fatalf("opened %+v", opened)
	}
	if out, _ := exec.Command("git", "-C", want, "branch", "--show-current").Output(); strings.TrimSpace(string(out)) != "qm/hub-1" {
		t.Fatalf("worktree branch %q", out)
	}
	if err := h.TabRename(firstTab(opened.PaneID), "Fix the thing"); err != nil {
		t.Fatal(err)
	}
	if err := h.Run(opened.PaneID, "export BEADS_ACTOR='claude'"); err != nil {
		t.Fatal(err)
	}
	if err := h.AgentStart("hub-1", "claude", opened.PaneID, "--permission-mode", "auto"); err != nil {
		t.Fatal(err)
	}
	if ms := f.methods(); slices.Contains(ms, "terminal.send") || slices.Contains(ms, "terminal.label") {
		t.Errorf("a pending terminal takes Run and TabRename without hc: %v", ms)
	}
	if p := f.last("terminal.rm"); p["terminal"] != "t2" {
		t.Errorf("removed %v, want the finished hub-1 only", p)
	}
	run := f.last("terminal.run")
	if run["name"] != "hub-1" || run["cwd"] != want || run["no_parent"] != true || run["outlive_parent"] != true {
		t.Errorf("run params %v", run)
	}
	line, _ := run["line"].(string)
	if !strings.HasPrefix(line, "export BEADS_ACTOR='claude'\nexec 'claude' '--permission-mode' 'auto' '--settings' '{") {
		t.Errorf("line %q", line)
	}
	labels, _ := run["labels"].(map[string]any)
	if labels[hcLabelKind] != "claude" || labels[hcLabelTitle] != "Fix the thing" || labels[hcLabelBranch] != "qm/hub-1" || labels[hcLabelRole] != "worker" || labels[hcLabelTool] != toolName {
		t.Errorf("labels %v", labels)
	}
	space, _ := labels[hcLabelHerdrSpace].(string)
	tab, _ := labels[hcLabelHerdrTab].(string)
	if !regexp.MustCompile(`^sp[0-9a-f]{32}$`).MatchString(space) || !regexp.MustCompile(`^tb[0-9a-f]{32}$`).MatchString(tab) {
		t.Errorf("herdr placement %q %q", space, tab)
	}
	// The same worktree always maps to the same space, so a resumed worker
	// lands where it was; another worktree or the coordinator does not.
	same := herdrPlacement(&hcPending{cwd: want, role: "worker"})
	other := herdrPlacement(&hcPending{cwd: repo + ".worktrees/qm-hub-2", role: "worker"})
	coord := herdrPlacement(&hcPending{cwd: want, role: "coordinator"})
	if same[hcLabelHerdrSpace] != space || same[hcLabelHerdrTab] != tab || other[hcLabelHerdrSpace] == space || coord[hcLabelHerdrSpace] == space {
		t.Errorf("placement same %v other %v coordinator %v, want space %s", same, other, coord, space)
	}
	var argv []string
	if err := json.Unmarshal([]byte(labels[hcLabelArgv].(string)), &argv); err != nil || argv[0] != "claude" || argv[3] != "--settings" {
		t.Errorf("recorded argv %q %v", argv, err)
	}
	env, _ := run["env"].(map[string]any)
	if env["QUARTERMASTER_MUX"] != "hc" || env["QUARTERMASTER_AGENT"] != "hub-1" || env["HC_SOCKET"] != f.socket {
		t.Errorf("env %v", env)
	}
	// A second start of the same pane has nothing pending.
	if err := h.AgentStart("hub-1", "claude", opened.PaneID); err == nil {
		t.Error("started twice")
	}
	// Resume: the branch's worktree exists, so open finds it.
	again, err := h.WorktreeOpen(repo, "qm/hub-1", "hub-1", false)
	if err != nil || again.Path != want {
		t.Fatalf("open %+v %v", again, err)
	}
	wts, err := h.Worktrees(repo)
	if err != nil || len(wts) != 2 || wts[0].Linked || !wts[1].Linked || wts[1].Branch != "qm/hub-1" || wts[1].WorkspaceID != "" {
		t.Fatalf("worktrees %+v %v", wts, err)
	}
	// A branch without a worktree is checked out into one.
	exec.Command("git", "-C", repo, "branch", "qm/hub-2").Run()
	o2, err := h.WorktreeOpen(repo, "qm/hub-2", "hub-2", false)
	if err != nil || o2.Path != repo+".worktrees/qm-hub-2" {
		t.Fatalf("open new %+v %v", o2, err)
	}
}

func TestHCAgentStartNotReady(t *testing.T) {
	defer func(d time.Duration) { hcStartTimeout = d }(hcStartTimeout)
	hcStartTimeout = 0
	f := newFakeHC(t, func(m string, p map[string]any) (any, *hcError) {
		if m == "terminal.get" {
			return map[string]any{"address": "t9", "state": "live", "status": nil}, nil
		}
		return liveIdle(m, p)
	})
	b := testHC(f)
	b.WorkspaceCreate(muxWhere{}, "/coord", "quartermaster")
	err := b.AgentStart(muxWhere{}, "quartermaster", "codex", "quartermaster")
	if err == nil || !strings.Contains(err.Error(), "agent_not_ready") {
		t.Fatalf("got %v", err)
	}
	run := f.last("terminal.run")
	if labels := run["labels"].(map[string]any); labels[hcLabelRole] != "coordinator" ||
		labels[hcLabelHerdrSpace] != herdrPlacement(&hcPending{role: "coordinator"})[hcLabelHerdrSpace] {
		t.Errorf("labels %v", labels)
	}
	if line := run["line"].(string); line != "exec 'codex'" {
		t.Errorf("codex gets no claude hooks: %q", line)
	}
}

func TestHCAgentStartExited(t *testing.T) {
	f := newFakeHC(t, func(m string, p map[string]any) (any, *hcError) {
		if m == "terminal.get" {
			return map[string]any{"address": "t9", "state": "finished", "reason": "exited", "exit_code": 127}, nil
		}
		return liveIdle(m, p)
	})
	b := testHC(f)
	b.WorkspaceCreate(muxWhere{}, "/coord", "x")
	if err := b.AgentStart(muxWhere{}, "x", "pi", "x"); err == nil || !strings.Contains(err.Error(), "exit 127") || strings.Contains(err.Error(), "agent_not_ready") {
		t.Fatalf("got %v", err)
	}
}

func TestHCRemoteMachine(t *testing.T) {
	f := newFakeHC(t, func(m string, p map[string]any) (any, *hcError) {
		if m == "machine.exec" {
			return map[string]any{"code": 0, "stdout": "", "stderr": "", "truncated": false, "timed_out": false, "ms": 1}, nil
		}
		return liveIdle(m, p)
	})
	h := Herdr{mux: testHC(f)}.onMachine("box")
	h.host = "server"
	opened, err := h.WorktreeCreate("~/src/my repo", "qm/b-1", "main", "b-1", false)
	if err != nil {
		t.Fatal(err)
	}
	ex := f.last("machine.exec")
	if ex["on"] != "box" || ex["line"] != `git -C ~/'src/my repo' 'worktree' 'add' '-b' 'qm/b-1' ~/'src/my repo.worktrees/qm-b-1' 'origin/main'` {
		t.Errorf("exec %v", ex)
	}
	h.Run(opened.PaneID, "export BEADS_ACTOR='claude'")
	if err := h.AgentStart("b-1", "pi", opened.PaneID); err != nil {
		t.Fatal(err)
	}
	run := f.last("terminal.run")
	if run["on"] != "box" || run["cwd"] != nil || !strings.HasPrefix(run["line"].(string), "cd ~/'src/my repo.worktrees/qm-b-1' || exit 1\n") {
		t.Errorf("remote run %v", run)
	}
	if env := run["env"].(map[string]any); env["HC_SOCKET"] != nil {
		t.Errorf("a local socket path means nothing on box: %v", env)
	}
	if p := f.last("terminal.get"); p["terminal"] != "box/b-1" {
		t.Errorf("ready check on %v", p)
	}
	h.Prompt("b-1", "hi")
	if p := f.last("terminal.send"); p["terminal"] != "box/b-1" || p["text"] != "hi" {
		t.Errorf("send %v", p)
	}
}

func TestHCPromptReadKeys(t *testing.T) {
	f := newFakeHC(t, func(m string, p map[string]any) (any, *hcError) {
		switch m {
		case "terminal.read":
			return map[string]any{"text": "a\nb\n  c  \n\n\n   \n", "complete": true, "how": "screen"}, nil
		case "terminal.send":
			return nil, &hcError{Kind: "blocked", Message: "t2 is blocked (permission)"}
		}
		return map[string]any{"turn": 1}, nil
	})
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	h := Herdr{mux: testHC(f)}
	got, err := h.Read("hub-1", 2, callTimeout)
	if err != nil || got != "b\n  c\n" {
		t.Fatalf("read %q %v", got, err)
	}
	if err := h.SendKeys("hub-1", "down", "escape", "ctrl-c", "1", "enter"); err != nil {
		t.Fatal(err)
	}
	keys := f.last("terminal.keys")["keys"].([]any)
	if strings.Join(anyStrings(keys), " ") != "down esc ctrl+c 1 enter" {
		t.Errorf("keys %v", keys)
	}
	err = h.Prompt("hub-1", "hello")
	if hcErrKind(err) != "blocked" || !strings.Contains(err.Error(), "blocked (permission)") {
		t.Errorf("prompt to a blocked agent: %v", err)
	}
}

func anyStrings(v []any) []string {
	out := make([]string, len(v))
	for i, x := range v {
		out[i], _ = x.(string)
	}
	return out
}

func TestHCReportStateSkipsRepeats(t *testing.T) {
	f := newFakeHC(t, func(string, map[string]any) (any, *hcError) { return map[string]any{}, nil })
	h := Herdr{mux: testHC(f)}
	tok := map[string]string{"sh_state": "in review", "sh_rank": "2-hub-1"}
	for range 3 {
		if err := h.ReportState("t1", tok, time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	if n := strings.Count(strings.Join(f.methods(), " "), "terminal.label"); n != 1 {
		t.Fatalf("%d label calls for the same tokens", n)
	}
	if l := f.last("terminal.label")["labels"].(map[string]any); l["qm.sh_state"] != "in review" || l["qm.sh_rank"] != "2-hub-1" {
		t.Errorf("labels %v", l)
	}
	h.ClearState("t1")
	if l := f.last("terminal.label")["labels"].(map[string]any); l["qm.sh_state"] != "" || l["qm.sh_rank"] != "" {
		t.Errorf("clear %v", l)
	}
	h.ReportState("t1", tok, time.Minute)
	if n := strings.Count(strings.Join(f.methods(), " "), "terminal.label"); n != 3 {
		t.Fatalf("a cleared pane is reported again: %d", n)
	}
}

func TestHCDocs(t *testing.T) {
	docs := map[string]any{}
	vers := map[string]float64{}
	f := newFakeHC(t, func(m string, p map[string]any) (any, *hcError) {
		name, _ := p["name"].(string)
		switch m {
		case "doc.get":
			return map[string]any{"value": docs[name], "version": vers[name]}, nil
		case "doc.set":
			if p["version"] != vers[name] {
				return nil, &hcError{Kind: "conflict", Message: "stale"}
			}
			docs[name] = p["value"]
			vers[name]++
			return map[string]any{"version": vers[name]}, nil
		}
		return nil, &hcError{Kind: "usage", Message: m}
	})
	b := testHC(f)
	for i := range 52 {
		if err := b.Notify(muxWhere{}, "t", strings.Repeat("x", i)); err != nil {
			t.Fatal(err)
		}
	}
	items := docs[hcNotifyDoc].(map[string]any)["items"].([]any)
	if len(items) != 50 || items[49].(map[string]any)["body"] != strings.Repeat("x", 51) {
		t.Fatalf("kept %d notifications", len(items))
	}
	v := hcViewRPC{c: b.client}
	if err := setView(v); err != nil {
		t.Fatal(err)
	}
	if view := docs[hcViewDoc].(map[string]any); view["source"] != viewSource {
		t.Fatalf("view doc %v", view)
	}
	if err := clearView(v); err != nil {
		t.Fatal(err)
	}
	if docs[hcViewDoc] != nil {
		t.Fatalf("view not cleared: %v", docs[hcViewDoc])
	}
}

func TestHCClaudeSettings(t *testing.T) {
	var s struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
		Permissions struct {
			Deny []string `json:"deny"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal([]byte(hcClaudeSettings()), &s); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"SessionStart": "state=idle:", "UserPromptSubmit": "state=working:", "PostToolUse": "state=working:",
		"PreToolUse": "state=blocked:kind=question:", "Notification": "state=blocked:kind=permission:",
		"Stop": "state=done:", "SessionEnd": "state=clear:",
	}
	for ev, frag := range want {
		hs := s.Hooks[ev]
		if len(hs) != 1 || len(hs[0].Hooks) != 1 || hs[0].Hooks[0].Type != "command" || !strings.Contains(hs[0].Hooks[0].Command, frag) {
			t.Errorf("%s: %+v", ev, hs)
		}
	}
	if !slices.Contains(s.Permissions.Deny, "Bash(qm run:*)") || !slices.Contains(s.Permissions.Deny, "Bash(quartermaster run:*)") {
		t.Errorf("deny %v", s.Permissions.Deny)
	}
	if s.Hooks["PreToolUse"][0].Matcher != "AskUserQuestion" || s.Hooks["Notification"][0].Matcher != "permission_prompt|elicitation_dialog" {
		t.Errorf("matchers %+v", s.Hooks)
	}
	// The hook writes exactly one OSC 7501 report: point its /dev/tty at
	// stdout to read it.
	out, err := exec.Command("sh", "-c", strings.ReplaceAll(hcStatusHook("done", ""), `>/dev/tty`, `>&1`)).Output()
	if err != nil || string(out) != "\x1b]7501;state=done:app=claude\x1b\\" {
		t.Fatalf("hook wrote %q %v", out, err)
	}
}

func TestParseWorktrees(t *testing.T) {
	got := parseWorktrees("worktree /r\nHEAD 1\nbranch refs/heads/main\n\nworktree /r.worktrees/a\nHEAD 2\nbranch refs/heads/qm/a\n\nworktree /gone\nHEAD 3\ndetached\nprunable gitdir file points to non-existent location\n\n")
	if len(got) != 3 || got[0].Linked || got[0].Branch != "main" || !got[1].Linked || got[1].Branch != "qm/a" || got[1].Path != "/r.worktrees/a" || !got[2].Prunable || got[2].Branch != "" {
		t.Fatalf("%+v", got)
	}
}

func TestHCWorktreePath(t *testing.T) {
	b := newHCBackend(MuxConfig{})
	if got := b.worktreePath("/src/repo/", "qm/a/b"); got != "/src/repo.worktrees/qm-a-b" {
		t.Error(got)
	}
	b.cfg.WorktreeDir = "/wt"
	if got := b.worktreePath("/src/repo", "qm/a"); got != "/wt/repo/qm-a" {
		t.Error(got)
	}
}

func TestHCForegroundArgv(t *testing.T) {
	f := newFakeHC(t, func(string, map[string]any) (any, *hcError) {
		return map[string]any{"address": "t1", "state": "live", "foreground": map[string]any{"argv": []string{"claude"}, "name": "claude", "cwd": "/", "pid": 1},
			"labels": map[string]any{hcLabelArgv: `["claude","--dangerously-skip-permissions","--strict-mcp-config"]`}}, nil
	})
	argv, err := Herdr{mux: testHC(f)}.ForegroundArgv("t1")
	if err != nil || len(argv) != 2 || !launchedWith(argv, []string{"--dangerously-skip-permissions"}) {
		t.Fatalf("%q %v", argv, err)
	}
}

func TestHCPark(t *testing.T) {
	f := newFakeHC(t, func(m string, p map[string]any) (any, *hcError) {
		if m == "terminal.kill" {
			return nil, &hcError{Kind: "finished", Message: "already ended"}
		}
		return map[string]any{"removed": "t1"}, nil
	})
	if err := (Herdr{mux: testHC(f)}).Park(Agent{Name: "hub-1", PaneID: "t1"}); err != nil {
		t.Fatal(err)
	}
	if ms := f.methods(); !slices.Equal(ms, []string{"terminal.kill", "terminal.rm"}) {
		t.Fatalf("%v", ms)
	}
}

func TestParkPlan(t *testing.T) {
	agents := []Agent{
		{Name: "quartermaster", Status: "idle"},
		{Name: "w-work", Status: "working", Seq: 1},
		{Name: "w-needs", Status: "idle", Seq: 1, Tokens: map[string]string{"sh_state": "needs you: answer"}},
		{Name: "w-old", Status: "done", Seq: 5},
		{Name: "w-new", Status: "idle", Seq: 9},
		{Name: "w-dead", Status: "unknown", Seq: 20},
		{Name: "w-ask", Status: "blocked", Seq: 0},
		{Name: "rpc", Status: "idle", Backend: rpcBackend},
	}
	names := func(as []Agent) string {
		var s []string
		for _, a := range as {
			s = append(s, a.Name)
		}
		return strings.Join(s, " ")
	}
	park, _ := parkPlan("quartermaster", agents, 3, nil)
	if got := names(park); got != "w-dead w-old w-new" {
		t.Errorf("keep 3 parks %q", got)
	}
	park, notes := parkPlan("quartermaster", agents, 0, nil)
	if got := names(park); got != "w-dead w-old w-new w-needs" || !strings.Contains(strings.Join(notes, "\n"), "still 2 over") {
		t.Errorf("keep 0 parks %q, %v", got, notes)
	}
	park, notes = parkPlan("quartermaster", agents, 0, []string{"w-work", "quartermaster", "nope", "w-ask"})
	if got := names(park); got != "w-ask" || len(notes) != 3 {
		t.Errorf("named parks %q, %v", got, notes)
	}
	if park, _ := parkPlan("quartermaster", agents, 10, nil); len(park) != 0 {
		t.Errorf("under the limit parks %v", park)
	}
}

func TestFirstTab(t *testing.T) {
	if firstTab("w3:p2") != "w3:t1" || firstTab("hub-1") != "hub-1" {
		t.Fatal(firstTab("w3:p2"), firstTab("hub-1"))
	}
}

func TestMuxSelf(t *testing.T) {
	env := map[string]string{"HC_TERMINAL_ID": "t7"}
	if got := muxSelfFrom(func(k string) string { return env[k] }); got != "t7" {
		t.Error(got)
	}
	env["HERDR_PANE_ID"] = "w1:p1"
	if got := muxSelfFrom(func(k string) string { return env[k] }); got != "w1:p1" {
		t.Error(got)
	}
}

// lostTerminals are a coordinator the core lost (a kept terminal revived as a
// bare shell after a restart) beside terminals that must not read as lost.
func lostTerminals() []map[string]any {
	ours := func(role string) map[string]any {
		return map[string]any{hcLabelTool: toolName, hcLabelKind: "claude", hcLabelRole: role, hcLabelArgv: `["claude"]`}
	}
	return []map[string]any{
		{"address": "t1", "name": "quartermaster", "state": "live", "keep": true, "labels": ours("coordinator"),
			"argv": []string{"/bin/zsh"}, "foreground": map[string]any{"argv": []string{"/bin/zsh"}, "name": "zsh"}},
		// running: the launch line, with the agent in the foreground
		{"address": "t2", "name": "hub-1", "state": "live", "keep": true, "labels": ours("worker"), "reported": true,
			"argv": []string{"sh", "-c", "exec 'claude'"}, "foreground": map[string]any{"argv": []string{"claude", "--continue"}, "name": "claude"}},
		// starting: the launch shell has not exec'd the agent yet
		{"address": "t3", "name": "hub-2", "state": "live", "labels": ours("worker"),
			"argv": []string{"sh", "-c", "exec 'claude'"}, "foreground": map[string]any{"argv": []string{"sh", "-c", "exec 'claude'"}, "name": "sh"}},
		// revived, but someone is running a command in its shell
		{"address": "t4", "name": "hub-3", "state": "live", "keep": true, "labels": ours("worker"),
			"argv": []string{"/bin/zsh"}, "foreground": map[string]any{"argv": []string{"quartermaster", "resume"}, "name": "quartermaster"}},
		// a login shell someone opened: not ours
		{"address": "t5", "state": "live", "labels": map[string]any{},
			"argv": []string{"-zsh"}, "foreground": map[string]any{"argv": []string{"-zsh"}, "name": "zsh"}},
	}
}

func TestHCLostAgents(t *testing.T) {
	f := newFakeHC(t, func(m string, p map[string]any) (any, *hcError) {
		return map[string]any{"terminals": lostTerminals(), "hidden_finished": 0, "machines": []any{}}, nil
	})
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	b := testHC(f)
	agents, err := b.Agents(muxWhere{Host: localHost})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, a := range agents {
		names = append(names, a.Name)
	}
	if !slices.Equal(names, []string{"hub-1", "hub-2", "hub-3"}) {
		t.Errorf("agents %v: the lost coordinator is not one, the rest are", names)
	}
	lost, err := b.Lost(muxWhere{Host: localHost})
	if err != nil || len(lost) != 1 || lost[0].Name != "quartermaster" || lost[0].Kind != "claude" || lost[0].PaneID != "t1" {
		t.Fatalf("lost %+v %v", lost, err)
	}
	if c := b.coordinator(muxWhere{}); c != "" {
		t.Errorf("workers would hang under the lost coordinator's shell %q", c)
	}
	if got := (Herdr{mux: b}).LostAgents(); len(got) != 1 {
		t.Errorf("Herdr.LostAgents %+v", got)
	}
	if got := (Herdr{}).LostAgents(); got != nil {
		t.Errorf("herdr has no lost agents: %+v", got)
	}
}

func TestHCRemoveFinishedEndsLost(t *testing.T) {
	terms := append(lostTerminals(),
		map[string]any{"address": "t6", "name": "quartermaster", "state": "finished", "labels": map[string]any{}})
	f := newFakeHC(t, func(m string, p map[string]any) (any, *hcError) {
		if m == "terminal.list" {
			return map[string]any{"terminals": terms}, nil
		}
		return map[string]any{}, nil
	})
	b := testHC(f)
	b.removeFinished(muxWhere{}, "quartermaster")
	b.removeFinished(muxWhere{}, "hub-1") // running: left alone
	b.removeFinished(muxWhere{}, "hub-3") // a command in a revived shell: left alone
	var got []string
	f.mu.Lock()
	for _, c := range f.calls {
		if c.Method != "terminal.list" {
			got = append(got, c.Method+" "+c.Params["terminal"].(string))
		}
	}
	f.mu.Unlock()
	if want := []string{"terminal.kill t1", "terminal.rm t1", "terminal.rm t6"}; !slices.Equal(got, want) {
		t.Errorf("calls %v, want %v", got, want)
	}
}

// After a pod restart the coordinator's kept terminal is a bare shell:
// `quartermaster coordinator` starts it again, continuing its conversation,
// instead of focusing the shell.
func TestOpenCoordinatorRestartsLostHC(t *testing.T) {
	cfg, _, _ := startCoordinatorHarness(t, "")
	withHandoffLookup(t, "")
	f := newFakeHC(t, func(m string, p map[string]any) (any, *hcError) {
		switch m {
		case "terminal.list":
			return map[string]any{"terminals": lostTerminals()[:1], "hidden_finished": 0, "machines": []any{}}, nil
		case "terminal.get":
			return map[string]any{"address": "t9", "name": p["terminal"], "state": "live", "status": map[string]any{"state": "idle"}}, nil
		case "terminal.run":
			return map[string]any{"address": "t9", "name": p["name"], "state": "live"}, nil
		}
		return map[string]any{}, nil
	})
	msg, err := openCoordinator(cfg, Herdr{mux: testHC(f)}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(msg, "restarted the lost coordinator") {
		t.Errorf("message %q", msg)
	}
	if p := f.last("terminal.kill"); p["terminal"] != "t1" {
		t.Errorf("kill %v, want the lost shell t1", p)
	}
	run := f.last("terminal.run")
	if line, _ := run["line"].(string); run["name"] != "quartermaster" || !strings.Contains(line, "exec 'claude' '--continue'") {
		t.Errorf("run %v %q", run["name"], line)
	}
}
