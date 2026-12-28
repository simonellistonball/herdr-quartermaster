package main

// Commands the coordinator asks the operator to run, kept so the operator
// can run them by number: `! qm run 7` instead of a long command copied out
// of a terminal, where the agent's indents and wrapped lines break it (and a
// phone makes the copy harder still). The coordinator stores the exact text
// with `quartermaster cmd add`, shows it in full and asks for `! qm run <n>`;
// `qm run <n>` prints that same text, then runs it. Nothing runs a stored
// command but the operator typing its number.

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

type storedCmd struct {
	N       int       `json:"n"`
	Command string    `json:"command"`
	Bead    string    `json:"bead,omitempty"`
	Why     string    `json:"why,omitempty"`
	Added   time.Time `json:"added"`
	Runs    []cmdRun  `json:"runs,omitempty"`
}

type cmdRun struct {
	At   time.Time `json:"at"`
	Exit int       `json:"exit"`
}

type cmdStash struct {
	dir string
	now func() time.Time
}

func liveCmdStash() cmdStash {
	return cmdStash{dir: filepath.Join(stateDir(), "commands"), now: time.Now}
}

// storedCmdDeny keeps agents off `qm run`: Claude Code deny rules for the
// agent's Bash tool, which a "!" command the operator types is not.
var storedCmdDeny = []string{"Bash(qm run:*)", "Bash(quartermaster run:*)"}

var digitsRE = regexp.MustCompile(`^[0-9]+$`)

// isStoredCmdRun reports whether `quartermaster run <args>` names a stored
// command rather than a shim's tool: one number, maybe with --again.
func isStoredCmdRun(args []string) bool {
	nums := 0
	for _, a := range args {
		switch {
		case a == "--again":
		case digitsRE.MatchString(a):
			nums++
		default:
			return false
		}
	}
	return nums == 1
}

func (s cmdStash) path(n int) string { return filepath.Join(s.dir, strconv.Itoa(n)+".json") }

func (s cmdStash) list() ([]storedCmd, error) {
	ents, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []storedCmd
	for _, e := range ents {
		name := e.Name()
		if !strings.HasSuffix(name, ".json") || !digitsRE.MatchString(strings.TrimSuffix(name, ".json")) {
			continue
		}
		n, _ := strconv.Atoi(strings.TrimSuffix(name, ".json"))
		c, err := s.get(n)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].N < out[j].N })
	return out, nil
}

func (s cmdStash) get(n int) (storedCmd, error) {
	var c storedCmd
	b, err := os.ReadFile(s.path(n))
	if errors.Is(err, os.ErrNotExist) {
		return c, fmt.Errorf("no stored command %d (quartermaster cmd list shows them)", n)
	}
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("stored command %d: %w", n, err)
	}
	return c, nil
}

// add stores cmd under the next free number. Creating the file exclusively
// makes the number safe against a concurrent add.
func (s cmdStash) add(cmd, bead, why string) (storedCmd, error) {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return storedCmd{}, errors.New("no command given (pass it on stdin or after --)")
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return storedCmd{}, err
	}
	all, err := s.list()
	if err != nil {
		return storedCmd{}, err
	}
	n := 1
	if len(all) > 0 {
		n = all[len(all)-1].N + 1
	}
	c := storedCmd{Command: cmd, Bead: bead, Why: why, Added: s.now().UTC()}
	for ; ; n++ {
		c.N = n
		b, _ := json.MarshalIndent(c, "", "  ")
		f, err := os.OpenFile(s.path(n), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return c, err
		}
		_, werr := f.Write(append(b, '\n'))
		cerr := f.Close()
		if werr != nil {
			return c, werr
		}
		return c, cerr
	}
}

func (s cmdStash) save(c storedCmd) error {
	b, _ := json.MarshalIndent(c, "", "  ")
	tmp := s.path(c.N) + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path(c.N))
}

// cmdCmd: quartermaster cmd add|list|show.
func cmdCmd(s cmdStash, args []string, stdin io.Reader, stdout io.Writer) error {
	sub := "list"
	if len(args) > 0 {
		sub, args = args[0], args[1:]
	}
	switch sub {
	case "add":
		fs := flag.NewFlagSet("cmd add", flag.ContinueOnError)
		bead := fs.String("bead", "", "the bead the command is for")
		why := fs.String("why", "", "one line: what running it changes")
		if err := fs.Parse(args); err != nil {
			return err
		}
		text := strings.Join(fs.Args(), " ")
		if text == "" {
			b, err := io.ReadAll(stdin)
			if err != nil {
				return err
			}
			text = string(b)
		}
		c, err := s.add(text, *bead, *why)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "stored as %d: the operator runs it with `! qm run %d`\n", c.N, c.N)
		return nil
	case "list":
		all, err := s.list()
		if err != nil {
			return err
		}
		if len(all) == 0 {
			fmt.Fprintln(stdout, "no stored commands")
			return nil
		}
		for _, c := range all {
			state := "not run"
			if len(c.Runs) > 0 {
				r := c.Runs[len(c.Runs)-1]
				state = fmt.Sprintf("ran %s, exit %d", r.At.Local().Format("Jan 2 15:04"), r.Exit)
			}
			first := strings.SplitN(c.Command, "\n", 2)[0]
			if len(first) > 100 {
				first = first[:100] + "…"
			}
			fmt.Fprintf(stdout, "%3d  %-8s %s  [%s]\n", c.N, c.Bead, first, state)
		}
		return nil
	case "show":
		if len(args) != 1 || !digitsRE.MatchString(args[0]) {
			return errors.New("usage: quartermaster cmd show <n>")
		}
		n, _ := strconv.Atoi(args[0])
		c, err := s.get(n)
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, c.Command)
		return nil
	}
	return fmt.Errorf("unknown cmd subcommand %q (add, list, show)", sub)
}

// runStoredCmd: quartermaster run <n> [--again]. It prints the command, runs
// it with bash (sh without bash) in the current directory, passes its exit
// code through and records the run. A command that already succeeded is not
// run again without --again: it may have been a deploy.
func runStoredCmd(s cmdStash, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	again := false
	n := 0
	for _, a := range args {
		if a == "--again" {
			again = true
		} else {
			n, _ = strconv.Atoi(a)
		}
	}
	c, err := s.get(n)
	if err != nil {
		return err
	}
	for _, r := range c.Runs {
		if r.Exit == 0 && !again {
			return fmt.Errorf("command %d already ran successfully at %s; `qm run %d --again` runs it again", n, r.At.Local().Format("Jan 2 15:04"), n)
		}
	}
	fmt.Fprintf(stderr, "qm run %d%s:\n$ %s\n\n", n, beadSuffix(c.Bead), c.Command)
	shell := "bash"
	if _, err := exec.LookPath(shell); err != nil {
		shell = "sh"
	}
	cmd := exec.Command(shell, "-c", c.Command)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	runErr := cmd.Run()
	code := 0
	var ee *exec.ExitError
	if errors.As(runErr, &ee) {
		code = ee.ExitCode()
	} else if runErr != nil {
		return runErr
	}
	c.Runs = append(c.Runs, cmdRun{At: s.now().UTC(), Exit: code})
	if err := s.save(c); err != nil {
		fmt.Fprintln(stderr, "quartermaster: could not record the run:", err)
	}
	if code != 0 {
		return &exitError{code: code}
	}
	return nil
}

func beadSuffix(b string) string {
	if b == "" {
		return ""
	}
	return " (" + b + ")"
}
