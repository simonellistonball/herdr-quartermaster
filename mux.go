package main

// The terminal multiplexer quartermaster drives its agents through (homelab
// fork). Herdr, the old multiplexer, is the default and keeps its code path
// in herdr.go untouched apart from one delegation line per method; herdr-core
// (hc) is the other backend, in hc.go. Config:
//
//	[mux]
//	backend = "hc"        # "herdr" (default) or "hc"
//	bin = "hc"            # hc's executable; $HC_BIN_PATH overrides
//	socket = ""           # hc's socket; default: $HC_SOCKET, else hc's own rules
//	worktree_dir = ""     # where hc worktrees go; default <repo>.worktrees beside the repo
//
// $QUARTERMASTER_MUX=herdr|hc overrides backend, so one command can be pointed
// at the other multiplexer without editing the config. See docs/hc-backend.md.

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

const (
	muxHerdr = "herdr"
	muxHC    = "hc"
)

// MuxConfig is [mux].
type MuxConfig struct {
	Backend     string `toml:"backend"`
	Bin         string `toml:"bin"`
	Socket      string `toml:"socket"`
	WorktreeDir string `toml:"worktree_dir"`
}

func (m MuxConfig) validate() error {
	switch m.Backend {
	case "", muxHerdr, muxHC:
		return nil
	}
	return fmt.Errorf("[mux] backend = %q: want %q or %q", m.Backend, muxHerdr, muxHC)
}

// muxConfig is the loaded [mux], set by loadConfig the way the Gitea hosts
// are, so newHerdr (called without a Config all over) picks the backend.
var muxConfig MuxConfig

func setMux(m MuxConfig) {
	m.Socket = expandHome(m.Socket)
	m.WorktreeDir = expandHome(m.WorktreeDir)
	muxConfig = m
}

// muxBackendName is the backend in force: $QUARTERMASTER_MUX, else [mux]
// backend, else herdr.
func muxBackendName() string {
	if v := strings.TrimSpace(os.Getenv("QUARTERMASTER_MUX")); v != "" {
		return v
	}
	if muxConfig.Backend != "" {
		return muxConfig.Backend
	}
	return muxHerdr
}

func muxIsHC() bool { return muxBackendName() == muxHC }

// muxWhere is which server a backend call goes to: Machine is the machine
// label (herdr machine / hc machine name, "" for this one); Host is the
// quartermaster host name agents are tagged with.
type muxWhere struct {
	Machine string
	Host    string
}

// muxBackend is everything quartermaster asks of a multiplexer other than
// herdr. Herdr's methods delegate to it when one is set; their signatures,
// and so every caller, stay as upstream has them.
type muxBackend interface {
	Agents(w muxWhere) ([]Agent, error)
	WorktreeCreate(w muxWhere, repo, branch, base, label string) (Opened, error)
	WorktreeOpen(w muxWhere, repo, branch, label string) (Opened, error)
	WorktreeRemove(w muxWhere, workspace string, force bool) error
	Worktrees(w muxWhere, repo string) ([]Worktree, error)
	WorkspaceCreate(w muxWhere, cwd, label string) (Opened, error)
	WorkspaceLabel(w muxWhere, workspace string) (string, error)
	WorkspaceRename(w muxWhere, workspace, label string) error
	TabRename(w muxWhere, tab, label string) error
	Run(w muxWhere, pane, command string) error
	AgentStart(w muxWhere, name, kind, pane string, agentArgs ...string) error
	ForegroundArgv(w muxWhere, pane string) ([][]string, error)
	Panes(w muxWhere, workspace string) ([]Pane, error)
	Prompt(w muxWhere, target, text string) error
	Read(w muxWhere, target string, lines int, timeout time.Duration) (string, error)
	SendKeys(w muxWhere, target string, keys ...string) error
	Rename(w muxWhere, pane, name string) error
	Focus(w muxWhere, target string) error
	Notify(w muxWhere, title, body string) error
	ReportState(w muxWhere, pane string, tokens map[string]string, ttl time.Duration) error
	ClearState(w muxWhere, pane string)
	OpenPane(w muxWhere, entrypoint string) error
	// Park ends an agent's program and keeps its worktree (ws-park).
	Park(w muxWhere, a Agent) error
}

// selectedMux is the backend newHerdr wires in: nil for herdr itself.
func selectedMux() muxBackend {
	if muxIsHC() {
		return newHCBackend(muxConfig)
	}
	return nil
}

// where is h's target for a backend call.
func (h Herdr) where() muxWhere { return muxWhere{Machine: h.machine, Host: h.hostName()} }

// errMuxUnsupported is what herdr-only operations return on another backend.
func errMuxUnsupported(what string) error {
	return fmt.Errorf("%s: not supported on the %s backend (docs/hc-backend.md)", what, muxBackendName())
}

// firstTab is the first tab of a herdr pane's workspace ("w1:p2" -> "w1:t1").
// Other backends have no tabs: their pane id comes back unchanged and their
// TabRename takes the pane.
func firstTab(pane string) string {
	if i := strings.LastIndex(pane, ":"); i >= 0 {
		return pane[:i] + ":t1"
	}
	return pane
}

// muxSelfFrom is the pane or terminal the process with this environment runs
// in: herdr's HERDR_PANE_ID, else hc's HC_TERMINAL_ID; "" outside both.
func muxSelfFrom(getenv func(string) string) string {
	if p := getenv("HERDR_PANE_ID"); p != "" {
		return p
	}
	return getenv("HC_TERMINAL_ID")
}

// viewRPC is where the agent view goes: herdr's socket API, or an hc
// document.
func viewRPC() rpc {
	if muxIsHC() {
		return hcViewRPC{c: newHCBackend(muxConfig).client}
	}
	return socketRPC{herdrSocket()}
}

// muxReadHint is the command the coordinator guide gives for reading a
// worker's screen.
func muxReadHint() string {
	if muxIsHC() {
		return "hc read <name> --lines 120"
	}
	return "herdr agent read <name> --source recent-unwrapped --lines 120"
}

// muxCoordSocket is the socket the ticker follows on this backend.
func muxCoordSocket(herdr string) string {
	if muxIsHC() {
		return hcSocketPath(muxConfig)
	}
	return herdr
}

// forkCommand runs the fork's own subcommands; ok is false for anything
// else, which main handles as upstream does.
func forkCommand(cfg Config, h Herdr, args []string) (ok bool, err error) {
	switch args[0] {
	case "park":
		return true, parkCmd(cfg, h, args[1:], os.Stdout)
	case "mux":
		return true, muxCmd(args[1:])
	}
	return false, nil
}

// muxCmd prints which multiplexer quartermaster uses and, for hc, whether its
// core answers.
func muxCmd(args []string) error {
	if len(args) > 0 && args[0] != "status" {
		return fmt.Errorf("usage: quartermaster mux [status]")
	}
	name := muxBackendName()
	fmt.Println("backend:", name)
	if name != muxHC {
		fmt.Println("socket:", herdrSocket())
		return nil
	}
	b := newHCBackend(muxConfig)
	fmt.Println("socket:", b.client.socket)
	res, err := b.client.call("hello", map[string]any{}, callTimeout)
	if err != nil {
		return err
	}
	var hello struct {
		Version string `json:"version"`
	}
	_ = json.Unmarshal(res, &hello)
	fmt.Println("hc core:", hello.Version)
	return nil
}
