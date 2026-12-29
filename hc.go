package main

// The herdr-core (hc) backend (homelab fork). hc has no workspaces, tabs or
// panes: only terminals, addressed t7 (or machine/t7) or by a name unique
// among live terminals, carrying k=v labels, and an agent status the program
// itself reports over OSC 7501. docs/hc-backend.md maps every herdr call
// quartermaster made onto this.
//
// A worker is one terminal whose program is the agent itself, named like its
// herdr agent was (agentName(bead)), so `hc attach <name>` takes it over. herdr
// opened a workspace (a shell) first and started the agent in it later; here
// WorktreeCreate/WorktreeOpen/WorkspaceCreate only make the checkout and
// remember where, Run records the environment, and AgentStart starts the
// terminal with all of it. The pane id they hand back is that pending name.

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BurntSushi/toml"
)

// Labels quartermaster puts on its terminals.
const (
	hcLabelKind   = "qm.kind"     // claude, codex, muse, pi
	hcLabelRole   = "qm.role"     // worker or coordinator
	hcLabelTitle  = "qm.title"    // the bead title (herdr: the tab name)
	hcLabelBranch = "qm.branch"   // the worker's branch
	hcLabelArgv   = "qm.argv"     // JSON argv the agent was started with
	hcLabelBead   = "qm.bead"     // the bead id, as bd has it (clients such as wherdr link by it)
	hcLabelWT     = "qm.worktree" // the worktree the agent runs in
	hcLabelTool   = "qm.tool"     // always toolName: ours, whatever the name

	// The Herdr app's placement labels (see herdrPlacement).
	hcLabelHerdrSpace = "herdr.space"
	hcLabelHerdrTab   = "herdr.tab"
	hcTokenPrefix     = "qm." // sidebar tokens: qm.sh_state, qm.sh_rank
	hcNotifyDoc       = "quartermaster-notifications"
	hcViewDoc         = "quartermaster-view"
)

// hcStartTimeout is how long AgentStart waits for the agent's first status
// report, as herdr's agent start --timeout 30000 did.
var hcStartTimeout = 30 * time.Second

// hcSettle is the pause after an agent's first idle report before it is sent
// anything: Claude's SessionStart hook can report before its input box takes
// a paste.
var hcSettle = 1500 * time.Millisecond

// ---- client ----

type hcClient struct {
	socket string
	bin    string
	// woken is set once the CLI has been asked to start a missing core.
	woken bool
	mu    sync.Mutex
}

// hcError is an hc JSON-RPC error: a stable kind and a hint.
type hcError struct {
	Method  string
	Code    int
	Kind    string
	Message string
	Hint    string
}

func (e *hcError) Error() string {
	s := fmt.Sprintf("hc %s: %s: %s", e.Method, e.Kind, e.Message)
	if e.Hint != "" {
		s += " (" + e.Hint + ")"
	}
	return s
}

func hcErrKind(err error) string {
	var e *hcError
	if errors.As(err, &e) {
		return e.Kind
	}
	return ""
}

// call sends one request over a fresh connection, in plain mode, and returns
// its result. A core that isn't running is started once through the CLI, as
// any hc command would.
func (c *hcClient) call(method string, params any, timeout time.Duration) (json.RawMessage, error) {
	conn, err := net.DialTimeout("unix", c.socket, 5*time.Second)
	if err != nil && c.wake() {
		conn, err = net.DialTimeout("unix", c.socket, 5*time.Second)
	}
	if err != nil {
		return nil, fmt.Errorf("hc %s: %w", method, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	if params == nil {
		params = map[string]any{}
	}
	req, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		return nil, err
	}
	if _, err := conn.Write(append(req, '\n')); err != nil {
		return nil, fmt.Errorf("hc %s: %w", method, err)
	}
	r := bufio.NewReaderSize(conn, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return nil, fmt.Errorf("hc %s: %w", method, err)
		}
		var resp struct {
			ID     *json.RawMessage `json:"id"`
			Result json.RawMessage  `json:"result"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
				Data    struct {
					Kind string `json:"kind"`
					Hint string `json:"hint"`
				} `json:"data"`
			} `json:"error"`
		}
		if err := json.Unmarshal(line, &resp); err != nil {
			return nil, fmt.Errorf("hc %s: decoding: %w", method, err)
		}
		if resp.ID == nil {
			continue // a notification
		}
		if resp.Error != nil {
			return nil, &hcError{Method: method, Code: resp.Error.Code, Kind: resp.Error.Data.Kind, Message: resp.Error.Message, Hint: resp.Error.Data.Hint}
		}
		return resp.Result, nil
	}
}

// wake starts a stopped core with `hc server start`, once per client, the
// way the CLI starts one on any command. It reports whether to dial again.
func (c *hcClient) wake() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.woken || c.bin == "" {
		return false
	}
	c.woken = true
	if _, err := os.Stat(c.socket); err == nil {
		return false // there, but refusing: a start won't help
	}
	cmd := exec.Command(c.bin, "server", "start", "--json")
	cmd.Env = append(os.Environ(), "HC_SOCKET="+c.socket)
	return cmd.Run() == nil
}

// hcSocketPath is where hc's core listens, by hc's own rules: [mux] socket,
// $HC_SOCKET, `socket` in herdr-core's config.toml, else <session>.sock under
// $XDG_RUNTIME_DIR/herdr-core, /run/user/<uid>/herdr-core when that exists,
// or the session's state directory.
func hcSocketPath(m MuxConfig) string {
	if m.Socket != "" {
		return m.Socket
	}
	if s := os.Getenv("HC_SOCKET"); s != "" {
		return s
	}
	home, _ := os.UserHomeDir()
	xdg := func(name, fallback string) string {
		if v := os.Getenv(name); v != "" {
			return v
		}
		return filepath.Join(home, fallback)
	}
	var conf struct {
		Socket string `toml:"socket"`
	}
	if _, err := toml.DecodeFile(filepath.Join(xdg("XDG_CONFIG_HOME", ".config"), "herdr-core", "config.toml"), &conf); err == nil && conf.Socket != "" {
		return conf.Socket
	}
	session := strings.TrimSpace(os.Getenv("HC_SESSION"))
	if session == "" {
		session = "default"
	}
	run := os.Getenv("XDG_RUNTIME_DIR")
	if run == "" {
		if d := fmt.Sprintf("/run/user/%d", os.Getuid()); isDir(d) {
			run = d
		}
	}
	if run != "" {
		return filepath.Join(run, "herdr-core", session+".sock")
	}
	return filepath.Join(xdg("XDG_STATE_HOME", filepath.Join(".local", "state")), "herdr-core", session, session+".sock")
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func hcBin(m MuxConfig) string {
	if b := os.Getenv("HC_BIN_PATH"); b != "" {
		return b
	}
	if m.Bin != "" {
		return expandHome(m.Bin)
	}
	return "hc"
}

// ---- terminal records ----

type hcStatus struct {
	State string `json:"state"`
	Kind  string `json:"kind,omitempty"`
	App   string `json:"app,omitempty"`
}

type hcForeground struct {
	Argv []string `json:"argv"`
	Cwd  string   `json:"cwd"`
	Name string   `json:"name"`
	Pid  int      `json:"pid"`
}

type hcTerminal struct {
	Address    string            `json:"address"`
	Name       string            `json:"name"`
	Argv       []string          `json:"argv"`
	Cwd        string            `json:"cwd"`
	Labels     map[string]string `json:"labels"`
	State      string            `json:"state"`
	Status     *hcStatus         `json:"status"`
	StatusMs   int64             `json:"status_ms"`
	CreatedMs  int64             `json:"created_ms"`
	FinishedMs int64             `json:"finished_ms"`
	Turn       int64             `json:"turn"`
	Reported   bool              `json:"reported"`
	ExitCode   *int              `json:"exit_code"`
	Reason     string            `json:"reason"`
	Foreground *hcForeground     `json:"foreground"`
}

// machine is the machine a terminal is on as this core names it, "" for
// this one.
func (t hcTerminal) machine() string {
	if i := strings.LastIndex(t.Address, "/"); i >= 0 {
		return t.Address[:i]
	}
	return ""
}

// ours reports a terminal quartermaster started.
func (t hcTerminal) ours() bool { return t.Labels[hcLabelTool] == toolName }

// isAgent reports a terminal to list as an agent: one quartermaster started,
// or any program that reports an agent status (an agent a person started).
// A lost agent is not one: its terminal holds only a shell.
func (t hcTerminal) isAgent() bool {
	return t.State == "live" && !t.lost() && (t.Labels[hcLabelKind] != "" || t.Reported)
}

// lost reports an agent of ours that the core lost, as a pod or core restart
// does: a kept terminal (Herdr keeps the ones it shows) comes back live, with
// its labels, but running a fresh interactive shell in place of the `sh -c`
// line AgentStart ran. Both the terminal's program and its foreground must be
// a bare shell, so an agent starting up or running, or a command someone
// typed into the shell, is never taken for lost.
func (t hcTerminal) lost() bool {
	return t.State == "live" && t.ours() && t.Labels[hcLabelKind] != "" &&
		t.Foreground != nil && bareShell(t.Argv) && bareShell(t.Foreground.Argv)
}

// bareShell reports an interactive shell: a shell with no -c command.
func bareShell(argv []string) bool {
	if len(argv) == 0 || slices.Contains(argv, "-c") {
		return false
	}
	switch strings.TrimPrefix(filepath.Base(argv[0]), "-") {
	case "sh", "bash", "zsh", "dash", "ksh", "fish":
		return true
	}
	return false
}

// hcAgentStatus maps an OSC 7501 word onto herdr's agent_status words:
// working, blocked, idle, done, unknown. error needs a person, as blocked does.
func hcAgentStatus(s *hcStatus) string {
	if s == nil || s.State == "" {
		return "unknown"
	}
	switch s.State {
	case "error":
		return "blocked"
	case "working", "blocked", "idle", "done":
		return s.State
	}
	return "unknown"
}

// hcKind is a terminal's agent kind: the label quartermaster set, else the
// app it reports as, else its foreground program when that is a known kind.
func hcKind(t hcTerminal) string {
	if k := t.Labels[hcLabelKind]; k != "" {
		return k
	}
	if t.Status != nil && t.Status.App != "" {
		app := strings.TrimSuffix(strings.ToLower(t.Status.App), "-code")
		if validKinds[app] {
			return app
		}
		return t.Status.App
	}
	if t.Foreground != nil && validKinds[t.Foreground.Name] {
		return t.Foreground.Name
	}
	return ""
}

func (t hcTerminal) agent(host string) Agent {
	a := Agent{
		Name:   t.Name,
		Kind:   hcKind(t),
		Status: hcAgentStatus(t.Status),
		PaneID: t.Address,
		Cwd:    t.Cwd,
		Seq:    t.StatusMs,
		Host:   host,
	}
	if a.Name == "" {
		a.Name = t.Address
	}
	if t.Foreground != nil && t.Foreground.Cwd != "" {
		a.Cwd = t.Foreground.Cwd
	}
	if a.Seq == 0 {
		a.Seq = t.CreatedMs
	}
	for k, v := range t.Labels {
		if tok, ok := strings.CutPrefix(k, hcTokenPrefix); ok && strings.HasPrefix(tok, "sh_") {
			if a.Tokens == nil {
				a.Tokens = map[string]string{}
			}
			a.Tokens[tok] = v
		}
	}
	return a
}

// ---- backend ----

// hcPending is a terminal-to-be: where its agent starts and with what.
type hcPending struct {
	cwd    string
	env    string // shell text Run was given, run before the agent
	role   string
	title  string
	branch string
	bead   string
}

type hcBackend struct {
	client *hcClient
	cfg    MuxConfig
	// now and sleep are swapped by tests.
	now   func() time.Time
	sleep func(time.Duration)

	mu      sync.Mutex
	pending map[string]*hcPending // by pending pane id (the future terminal name)
	tokens  map[string]string     // last sidebar labels set, by terminal, to skip repeats
}

func newHCBackend(m MuxConfig) *hcBackend {
	return &hcBackend{
		client:  &hcClient{socket: hcSocketPath(m), bin: hcBin(m)},
		cfg:     m,
		now:     time.Now,
		sleep:   time.Sleep,
		pending: map[string]*hcPending{},
		tokens:  map[string]string{},
	}
}

// addr is a terminal address as this core reaches it: a machine's terminals
// are machine/<name or tN>.
func hcAddr(w muxWhere, target string) string {
	if w.Machine == "" || strings.Contains(target, "/") {
		return target
	}
	return w.Machine + "/" + target
}

func (b *hcBackend) list(all bool) ([]hcTerminal, error) {
	res, err := b.client.call("terminal.list", map[string]any{"all": all}, callTimeout)
	if err != nil {
		return nil, err
	}
	var out struct {
		Terminals []hcTerminal `json:"terminals"`
	}
	return out.Terminals, json.Unmarshal(res, &out)
}

// coordinator is the address of the live coordinator terminal on w's core
// (labelled qm.role=coordinator by quartermaster), or "".
func (b *hcBackend) coordinator(w muxWhere) string {
	ts, err := b.list(false)
	if err != nil {
		return ""
	}
	prefix := ""
	if w.Machine != "" {
		prefix = w.Machine + "/"
	}
	for _, t := range ts {
		if t.State == "live" && !t.lost() && t.Labels[hcLabelRole] == "coordinator" && t.Labels[hcLabelTool] == toolName &&
			strings.HasPrefix(t.Address, prefix) && (prefix != "" || !strings.Contains(t.Address, "/")) {
			return t.Address
		}
	}
	return ""
}

func (b *hcBackend) get(target string) (hcTerminal, error) {
	var t hcTerminal
	res, err := b.client.call("terminal.get", map[string]any{"terminal": target}, callTimeout)
	if err != nil {
		return t, err
	}
	return t, json.Unmarshal(res, &t)
}

// Lost lists the agents of ours on w's machine that the core lost (see
// hcTerminal.lost). They are not agents; AgentStart replaces them.
func (b *hcBackend) Lost(w muxWhere) ([]Agent, error) {
	ts, err := b.list(false)
	if err != nil {
		return nil, err
	}
	var out []Agent
	for _, t := range ts {
		if t.machine() == w.Machine && t.lost() {
			out = append(out, t.agent(w.Host))
		}
	}
	return out, nil
}

func (b *hcBackend) Agents(w muxWhere) ([]Agent, error) {
	var native []Agent
	if w.Host == localHost {
		native = rpcAgents()
	}
	ts, err := b.list(false)
	if err != nil {
		if len(native) > 0 {
			return native, nil
		}
		return nil, err
	}
	var out []Agent
	for _, t := range ts {
		if t.machine() == w.Machine && t.isAgent() {
			out = append(out, t.agent(w.Host))
		}
	}
	return append(out, native...), nil
}

// git runs git in dir on w's machine: here directly, on another machine
// through hc's machine.exec.
func (b *hcBackend) git(w muxWhere, dir string, args ...string) (string, error) {
	if w.Machine == "" {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return string(out), fmt.Errorf("git %s: %v: %s", strings.Join(args[:min(2, len(args))], " "), err, strings.TrimSpace(stderr.String()))
		}
		return string(out), nil
	}
	parts := []string{"git", "-C", quoteHome(dir)}
	for _, a := range args {
		parts = append(parts, quoteHome(a))
	}
	res, err := b.client.call("machine.exec", map[string]any{"on": w.Machine, "line": strings.Join(parts, " "), "timeout": 120}, 130*time.Second)
	if err != nil {
		return "", err
	}
	var r struct {
		Code   *int   `json:"code"`
		Stdout string `json:"stdout"`
		Stderr string `json:"stderr"`
	}
	if err := json.Unmarshal(res, &r); err != nil {
		return "", err
	}
	stdout, _ := base64.StdEncoding.DecodeString(r.Stdout)
	stderr, _ := base64.StdEncoding.DecodeString(r.Stderr)
	if r.Code == nil || *r.Code != 0 {
		return string(stdout), fmt.Errorf("git %s on %s: exit %v: %s", strings.Join(args[:min(2, len(args))], " "), w.Machine, codeOf(r.Code), strings.TrimSpace(string(stderr)))
	}
	return string(stdout), nil
}

func codeOf(c *int) string {
	if c == nil {
		return "signal"
	}
	return strconv.Itoa(*c)
}

// worktreePath is where a branch's worktree goes: [mux] worktree_dir/<repo>/
// <branch>, else <repo>.worktrees/<branch> beside the repo. Slashes in the
// branch become dashes so every worktree is one folder deep.
func (b *hcBackend) worktreePath(repo, branch string) string {
	slug := strings.ReplaceAll(branch, "/", "-")
	repo = strings.TrimRight(repo, "/")
	if b.cfg.WorktreeDir != "" {
		return path.Join(b.cfg.WorktreeDir, path.Base(repo), slug)
	}
	return repo + ".worktrees/" + slug
}

func parseWorktrees(porcelain string) []Worktree {
	var out []Worktree
	var cur *Worktree
	for _, line := range strings.Split(porcelain, "\n") {
		switch {
		case strings.HasPrefix(line, "worktree "):
			out = append(out, Worktree{Path: strings.TrimPrefix(line, "worktree "), Linked: len(out) > 0})
			cur = &out[len(out)-1]
		case cur == nil:
		case strings.HasPrefix(line, "branch "):
			cur.Branch = strings.TrimPrefix(strings.TrimPrefix(line, "branch "), "refs/heads/")
		case line == "prunable" || strings.HasPrefix(line, "prunable "):
			cur.Prunable = true
		}
	}
	return out
}

func (b *hcBackend) Worktrees(w muxWhere, repo string) ([]Worktree, error) {
	out, err := b.git(w, repo, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	return parseWorktrees(out), nil
}

func (b *hcBackend) remember(label string, p *hcPending) Opened {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pending[label] = p
	return Opened{PaneID: label, Path: p.cwd}
}

func (b *hcBackend) WorktreeCreate(w muxWhere, repo, branch, base, label string) (Opened, error) {
	dir := b.worktreePath(repo, branch)
	from := base
	if _, err := b.git(w, repo, "rev-parse", "--verify", "--quiet", "origin/"+base); err == nil {
		from = "origin/" + base
	}
	if _, err := b.git(w, repo, "worktree", "add", "-b", branch, dir, from); err != nil {
		return Opened{}, err
	}
	return b.remember(label, &hcPending{cwd: dir, role: "worker", branch: branch}), nil
}

// WorktreeOpen opens the branch's worktree, checking it out first when it has
// none: a resumed bead keeps its branch.
func (b *hcBackend) WorktreeOpen(w muxWhere, repo, branch, label string) (Opened, error) {
	wts, err := b.Worktrees(w, repo)
	if err != nil {
		return Opened{}, err
	}
	dir := ""
	for _, wt := range wts {
		if wt.Branch == branch && !wt.Prunable {
			dir = wt.Path
			break
		}
	}
	if dir == "" {
		dir = b.worktreePath(repo, branch)
		if _, err := b.git(w, repo, "worktree", "add", dir, branch); err != nil {
			return Opened{}, err
		}
	}
	return b.remember(label, &hcPending{cwd: dir, role: "worker", branch: branch}), nil
}

// WorktreeRemove: hc has no workspaces, so its worktrees never carry a
// workspace id and resolve and sweep remove them with git.
func (b *hcBackend) WorktreeRemove(w muxWhere, workspace string, force bool) error {
	return errMuxUnsupported("worktree remove --workspace " + workspace)
}

func (b *hcBackend) WorkspaceCreate(w muxWhere, cwd, label string) (Opened, error) {
	return b.remember(label, &hcPending{cwd: cwd, role: "coordinator"}), nil
}

func (b *hcBackend) WorkspaceLabel(w muxWhere, workspace string) (string, error) {
	return "", errMuxUnsupported("workspace get")
}

func (b *hcBackend) WorkspaceRename(w muxWhere, workspace, label string) error {
	return errMuxUnsupported("workspace rename")
}

// TabRename titles the terminal (a label; hc has no tabs): the pending one
// when it hasn't started yet.
// BeadLabel names the bead a worker's terminal is for (qm.bead), so clients can
// link it without undoing agentName's lowercasing. A no-op on herdr, whose
// workspaces carry the bead in their label already.
func (h Herdr) BeadLabel(pane, beadID string) {
	if b, ok := h.mux.(*hcBackend); ok {
		b.setBead(h.where(), pane, beadID)
	}
}

func (b *hcBackend) setBead(w muxWhere, pane, beadID string) {
	b.mu.Lock()
	if p, ok := b.pending[pane]; ok {
		p.bead = beadID
		b.mu.Unlock()
		return
	}
	b.mu.Unlock()
	_, _ = b.client.call("terminal.label", map[string]any{"terminal": hcAddr(w, pane), "labels": map[string]string{hcLabelBead: beadID}}, callTimeout)
}

func (b *hcBackend) TabRename(w muxWhere, tab, label string) error {
	b.mu.Lock()
	if p, ok := b.pending[tab]; ok {
		p.title = label
		b.mu.Unlock()
		return nil
	}
	b.mu.Unlock()
	_, err := b.client.call("terminal.label", map[string]any{"terminal": hcAddr(w, tab), "labels": map[string]string{hcLabelTitle: label}}, callTimeout)
	return err
}

// Run records the shell text herdr would have typed into the pane before
// starting the agent (its environment); AgentStart runs it first. A live
// terminal gets it typed in, as herdr did.
func (b *hcBackend) Run(w muxWhere, pane, command string) error {
	b.mu.Lock()
	if p, ok := b.pending[pane]; ok {
		if p.env != "" {
			p.env += "\n"
		}
		p.env += command
		b.mu.Unlock()
		return nil
	}
	b.mu.Unlock()
	_, err := b.client.call("terminal.send", map[string]any{"terminal": hcAddr(w, pane), "text": command}, 90*time.Second)
	return err
}

// hcStatusHook is a shell command that reports state to the terminal it runs
// in, over OSC 7501. Hooks may have no stdout to the terminal, so it writes
// /dev/tty, else the tty of the process that ran it.
func hcStatusHook(state, kind string) string {
	fields := "state=" + state
	if kind != "" {
		fields += ":kind=" + kind
	}
	fields += ":app=claude"
	return `o='\033]7501;` + fields + `\033\\'; { printf "$o" >/dev/tty; } 2>/dev/null || { t=$(ps -o tty= -p $PPID 2>/dev/null | tr -d ' '); [ -n "$t" ] && printf "$o" >"/dev/$t"; } 2>/dev/null; exit 0`
}

// hcClaudeSettings is the --settings JSON that makes Claude Code report its
// status to hc, which (unlike herdr) never reads the screen: idle once a
// session starts, working from a prompt to the end of its turn (and again
// after a tool a person approved), blocked at a permission prompt or a
// question, done when the turn ends, cleared when the session ends. It also
// denies the agent `qm run <n>` (runstash.go): stored commands are for the
// operator to run with "!", which deny rules leave alone, and an agent that
// ran one would skip the permission check on the command inside.
func hcClaudeSettings() string {
	hook := func(matcher, state, kind string) []map[string]any {
		h := map[string]any{"hooks": []map[string]any{{"type": "command", "command": hcStatusHook(state, kind)}}}
		if matcher != "" {
			h["matcher"] = matcher
		}
		return []map[string]any{h}
	}
	s := map[string]any{"hooks": map[string]any{
		"SessionStart":     hook("", "idle", ""),
		"UserPromptSubmit": hook("", "working", ""),
		"PostToolUse":      hook("", "working", ""),
		"PreToolUse":       hook("AskUserQuestion", "blocked", "question"),
		"Notification":     hook("permission_prompt|elicitation_dialog", "blocked", "permission"),
		"Stop":             hook("", "done", ""),
		"SessionEnd":       hook("", "clear", ""),
	}, "permissions": map[string]any{"deny": storedCmdDeny}}
	out, _ := json.Marshal(s)
	return string(out)
}

// hcLaunchArgv is the agent's argv: its kind's executable and args, plus, for
// Claude, the hooks that report its status.
func hcLaunchArgv(kind string, args []string) []string {
	argv := append([]string{kind}, args...)
	if kind == "claude" {
		argv = append(argv, "--settings", hcClaudeSettings())
	}
	return argv
}

func shellArgv(argv []string) string {
	q := make([]string, len(argv))
	for i, a := range argv {
		q[i] = shellQuote(a)
	}
	return strings.Join(q, " ")
}

// AgentStart starts the agent as the program of a new terminal named name,
// in the pending pane's folder with its environment, then waits for its
// first status report as herdr's agent start did. An agent that does not
// report ready in time fails with agent_not_ready, so callers queue the brief
// for the ticker, as with herdr.
func (b *hcBackend) AgentStart(w muxWhere, name, kind, pane string, agentArgs ...string) error {
	b.mu.Lock()
	p, ok := b.pending[pane]
	delete(b.pending, pane)
	b.mu.Unlock()
	if !ok {
		return fmt.Errorf("hc: %s is not a terminal quartermaster is starting (no worktree or workspace opened for it)", pane)
	}
	argv := hcLaunchArgv(kind, agentArgs)
	line := ""
	if strings.TrimSpace(p.env) != "" {
		line = p.env + "\n"
	}
	line += "exec " + shellArgv(argv)
	recorded, _ := json.Marshal(argv)
	labels := map[string]string{
		hcLabelTool: toolName,
		hcLabelKind: kind,
		hcLabelRole: p.role,
		hcLabelArgv: string(recorded),
	}
	if p.title != "" {
		labels[hcLabelTitle] = p.title
	}
	if p.branch != "" {
		labels[hcLabelBranch] = p.branch
	}
	if p.bead != "" {
		labels[hcLabelBead] = p.bead
	}
	if p.cwd != "" {
		labels[hcLabelWT] = p.cwd
	}
	env := map[string]string{"QUARTERMASTER_MUX": muxHC, "QUARTERMASTER_AGENT": name}
	params := map[string]any{
		"name":           name,
		"labels":         labels,
		"env":            env,
		"no_parent":      true,
		"outlive_parent": true,
		"no_notify":      true,
	}
	for k, v := range herdrPlacement(p) {
		labels[k] = v
	}
	// Workers are the coordinator's children (still outliving it, and with no
	// notes typed into it), so clients that walk the agent tree, such as
	// wherdr, find them under it. Herdr shows them in their own spaces
	// (herdrPlacement), and its kill walks stop at a herdr.space label.
	if p.role != "coordinator" {
		if coord := b.coordinator(w); coord != "" {
			delete(params, "no_parent")
			params["parent"] = coord
		}
	}
	if w.Machine == "" {
		env["HC_SOCKET"] = b.client.socket
		params["cwd"] = p.cwd
	} else {
		params["on"] = w.Machine
		// A machine's paths may start at its home (~/...).
		line = "cd " + quoteHome(p.cwd) + " || exit 1\n" + line
	}
	params["line"] = line
	b.removeFinished(w, name)
	res, err := b.client.call("terminal.run", params, 40*time.Second)
	if err != nil {
		return err
	}
	var started hcTerminal
	if err := json.Unmarshal(res, &started); err != nil {
		return err
	}
	return b.awaitReady(hcAddr(w, name))
}

// herdrPlacement labels an agent's terminal so the Herdr app (every client of
// this core, local or over `hc machine`) shows it without being told: Herdr
// shows only terminals that have a pane or carry herdr.space/herdr.tab, and
// turns an id it doesn't know into a new space or tab. Each worker gets a
// space of its own, keyed by its worktree, so its folder is the worktree and
// Herdr's sidebar nests it under the repo's space with its branch and
// ahead/behind; the coordinator gets one space for itself. The ids are
// derived, not random, so a resumed agent (same worktree) lands in the same
// space, and Herdr drops the space when the terminal ends. Closing that
// space in Herdr ends the agent, as closing any Herdr pane does.
func herdrPlacement(p *hcPending) map[string]string {
	key := "worker:" + p.cwd
	if p.role == "coordinator" {
		key = "coordinator"
	}
	id := func(kind string) string {
		sum := sha256.Sum256([]byte("quartermaster/" + kind + "/" + key))
		return kind + hex.EncodeToString(sum[:16])
	}
	return map[string]string{hcLabelHerdrSpace: id("sp"), hcLabelHerdrTab: id("tb")}
}

// awaitReady waits for a new agent's first idle or done report.
func (b *hcBackend) awaitReady(target string) error {
	deadline := b.now().Add(hcStartTimeout)
	for {
		t, err := b.get(target)
		if err != nil {
			return err
		}
		if t.State != "live" {
			return fmt.Errorf("hc: %s exited while starting (%s, exit %s)", target, t.Reason, codeOf(t.ExitCode))
		}
		if st := hcAgentStatus(t.Status); st == "idle" || st == "done" {
			b.sleep(hcSettle)
			return nil
		}
		if !b.now().Before(deadline) {
			return fmt.Errorf("hc: %s: agent_not_ready: no ready status within %s (status %s)", target, hcStartTimeout, hcAgentStatus(t.Status))
		}
		b.sleep(250 * time.Millisecond)
	}
}

// removeFinished removes finished terminals called name, and lost agents'
// (see hcTerminal.lost), so the name and the address resolve to the new one
// only. Best effort.
func (b *hcBackend) removeFinished(w muxWhere, name string) {
	ts, err := b.list(true)
	if err != nil {
		return
	}
	for _, t := range ts {
		if t.Name != name || t.machine() != w.Machine {
			continue
		}
		// A lost agent's shell is ended first: a kept terminal that is
		// killed finishes (reason killed) and is not revived.
		if t.lost() {
			_, _ = b.client.call("terminal.kill", map[string]any{"terminal": t.Address}, 30*time.Second)
		} else if t.State != "finished" {
			continue
		}
		_, _ = b.client.call("terminal.rm", map[string]any{"terminal": t.Address}, callTimeout)
	}
}

// ForegroundArgv is what runs in the terminal now and, for an agent
// quartermaster started, the argv it started it with: an agent may rewrite
// its process title, and the launch-mode checks need the args.
func (b *hcBackend) ForegroundArgv(w muxWhere, pane string) ([][]string, error) {
	t, err := b.get(hcAddr(w, pane))
	if err != nil {
		return nil, err
	}
	var out [][]string
	if t.Foreground != nil && len(t.Foreground.Argv) > 0 {
		out = append(out, t.Foreground.Argv)
	}
	var launched []string
	if json.Unmarshal([]byte(t.Labels[hcLabelArgv]), &launched) == nil && len(launched) > 0 && t.State == "live" {
		out = append(out, launched)
	}
	return out, nil
}

func (b *hcBackend) Panes(w muxWhere, workspace string) ([]Pane, error) {
	return nil, errMuxUnsupported("pane list --workspace " + workspace)
}

func (b *hcBackend) Prompt(w muxWhere, target, text string) error {
	_, err := b.client.call("terminal.send", map[string]any{"terminal": hcAddr(w, target), "text": text}, 90*time.Second)
	return err
}

// Read is the last lines the terminal shows, as herdr's --source visible.
func (b *hcBackend) Read(w muxWhere, target string, lines int, timeout time.Duration) (string, error) {
	res, err := b.client.call("terminal.read", map[string]any{"terminal": hcAddr(w, target), "lines": 0}, timeout)
	if err != nil {
		return "", err
	}
	var r struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(res, &r); err != nil {
		return "", err
	}
	return lastLines(r.Text, lines), nil
}

// lastLines is the last n lines of text, trailing blank lines dropped (a
// headless terminal's screen is mostly empty rows).
func lastLines(text string, n int) string {
	all := strings.Split(strings.TrimRight(text, " \n"), "\n")
	for i := range all {
		all[i] = strings.TrimRight(all[i], " ")
	}
	if n > 0 && len(all) > n {
		all = all[len(all)-n:]
	}
	return strings.Join(all, "\n") + "\n"
}

// SendKeys presses keys; herdr and hc share the names quartermaster uses
// (enter, up, down, esc, digits). hc spells modifiers ctrl+c.
func (b *hcBackend) SendKeys(w muxWhere, target string, keys ...string) error {
	out := make([]string, len(keys))
	for i, k := range keys {
		switch {
		case k == "escape":
			k = "esc"
		case k == "return":
			k = "enter"
		case strings.HasPrefix(k, "ctrl-") || strings.HasPrefix(k, "alt-"):
			k = strings.Replace(k, "-", "+", 1)
		}
		out[i] = k
	}
	_, err := b.client.call("terminal.keys", map[string]any{"terminal": hcAddr(w, target), "keys": out}, callTimeout)
	return err
}

// Rename: hc names are fixed when a terminal starts. Only herdr-era
// coordinators under an old name were ever renamed, and hc has none.
func (b *hcBackend) Rename(w muxWhere, pane, name string) error {
	return errMuxUnsupported("agent rename")
}

// Focus: hc draws nothing, so there is nothing to focus. A person takes a
// worker over with `hc attach <name>`.
func (b *hcBackend) Focus(w muxWhere, target string) error { return nil }

// Notify keeps the last notifications in an hc document a client (herdr-app,
// wherdr) can show; hc has no notifications of its own.
func (b *hcBackend) Notify(w muxWhere, title, body string) error {
	type note struct {
		At    time.Time `json:"at"`
		Title string    `json:"title"`
		Body  string    `json:"body"`
	}
	for range 3 {
		var cur struct {
			Value *struct {
				Items []note `json:"items"`
			} `json:"value"`
			Version int64 `json:"version"`
		}
		res, err := b.client.call("doc.get", map[string]any{"name": hcNotifyDoc}, callTimeout)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(res, &cur); err != nil {
			return err
		}
		var items []note
		if cur.Value != nil {
			items = cur.Value.Items
		}
		items = append(items, note{At: b.now().UTC(), Title: title, Body: body})
		if len(items) > 50 {
			items = items[len(items)-50:]
		}
		_, err = b.client.call("doc.set", map[string]any{"name": hcNotifyDoc, "value": map[string]any{"items": items}, "version": cur.Version}, callTimeout)
		if hcErrKind(err) == "conflict" {
			continue
		}
		return err
	}
	return fmt.Errorf("hc: %s: kept conflicting", hcNotifyDoc)
}

// ReportState sets the sidebar tokens as labels (qm.sh_state, qm.sh_rank).
// Labels have no TTL; a repeat of the same tokens is skipped, so the
// sidebar's keep-alive costs nothing.
func (b *hcBackend) ReportState(w muxWhere, pane string, tokens map[string]string, ttl time.Duration) error {
	labels := map[string]string{}
	keys := make([]string, 0, len(tokens))
	for k, v := range tokens {
		labels[hcTokenPrefix+k] = v
		keys = append(keys, k+"="+v)
	}
	slices.Sort(keys)
	sig := strings.Join(keys, "\x00")
	addr := hcAddr(w, pane)
	b.mu.Lock()
	same := b.tokens[addr] == sig
	b.mu.Unlock()
	if same {
		return nil
	}
	if _, err := b.client.call("terminal.label", map[string]any{"terminal": addr, "labels": labels}, callTimeout); err != nil {
		return err
	}
	b.mu.Lock()
	b.tokens[addr] = sig
	b.mu.Unlock()
	return nil
}

func (b *hcBackend) ClearState(w muxWhere, pane string) {
	addr := hcAddr(w, pane)
	b.mu.Lock()
	delete(b.tokens, addr)
	b.mu.Unlock()
	_, _ = b.client.call("terminal.label", map[string]any{"terminal": addr, "labels": map[string]string{hcTokenPrefix + "sh_state": "", hcTokenPrefix + "sh_rank": ""}}, callTimeout)
}

// OpenPane runs one of the plugin's panes (board, digest) in a terminal of
// its own, unless one is live; attach to it with `hc attach qm-<entrypoint>`.
func (b *hcBackend) OpenPane(w muxWhere, entrypoint string) error {
	cmds := map[string][]string{"board": {"board"}, "digest": {"digest", "show"}}
	args, ok := cmds[entrypoint]
	if !ok {
		return fmt.Errorf("unknown pane %q (board or digest)", entrypoint)
	}
	name := "qm-" + entrypoint
	if t, err := b.get(name); err == nil && t.State == "live" {
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	b.removeFinished(muxWhere{}, name)
	_, err = b.client.call("terminal.run", map[string]any{
		"name": name, "argv": append([]string{exe}, args...), "labels": map[string]string{hcLabelTool: toolName},
		"env": map[string]string{"QUARTERMASTER_MUX": muxHC, "HC_SOCKET": b.client.socket}, "no_parent": true, "outlive_parent": true, "no_notify": true,
	}, 40*time.Second)
	return err
}

// Park ends an agent's terminal and removes its record; its worktree and
// conversation stay, so `quartermaster resume` brings it back.
func (b *hcBackend) Park(w muxWhere, a Agent) error {
	target := hcAddr(w, a.PaneID)
	if _, err := b.client.call("terminal.kill", map[string]any{"terminal": target}, 30*time.Second); err != nil && hcErrKind(err) != "finished" {
		return err
	}
	_, err := b.client.call("terminal.rm", map[string]any{"terminal": target}, callTimeout)
	if hcErrKind(err) == "not_found" {
		return nil
	}
	return err
}

// hcViewRPC keeps herdr's agent view as an hc document: hc draws no sidebar,
// so a client that does (herdr-app, wherdr) can read the sort quartermaster
// wants from it.
type hcViewRPC struct{ c *hcClient }

func (v hcViewRPC) Call(method string, params any) (json.RawMessage, error) {
	var value any
	switch method {
	case "agent.view.set":
		value = params
	case "agent.view.clear":
		value = nil
	default:
		return nil, errMuxUnsupported(method)
	}
	for range 3 {
		res, err := v.c.call("doc.get", map[string]any{"name": hcViewDoc}, callTimeout)
		if err != nil {
			return nil, err
		}
		var cur struct {
			Value   json.RawMessage `json:"value"`
			Version int64           `json:"version"`
		}
		if err := json.Unmarshal(res, &cur); err != nil {
			return nil, err
		}
		if value == nil && (len(cur.Value) == 0 || string(cur.Value) == "null") {
			return json.RawMessage("{}"), nil
		}
		res, err = v.c.call("doc.set", map[string]any{"name": hcViewDoc, "value": value, "version": cur.Version}, callTimeout)
		if hcErrKind(err) == "conflict" {
			continue
		}
		return res, err
	}
	return nil, fmt.Errorf("hc: %s: kept conflicting", hcViewDoc)
}
