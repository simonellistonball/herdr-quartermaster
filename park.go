package main

// quartermaster park: stop idle workers so they release their memory, keeping
// their worktrees and conversations (homelab fork). It is ws-park.sh moved
// into quartermaster so it works on either multiplexer: on herdr it closes
// the worker's workspace, on hc it ends the worker's terminal. Either way
// `quartermaster resume <bead>` brings it back where it left off.

import (
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Park ends a's agent and keeps its worktree.
// LostAgents are agents whose program the multiplexer lost while keeping
// their terminal, as hc does across a restart. They are not in Agents; the
// next AgentStart under the same name replaces them. herdr has none.
func (h Herdr) LostAgents() []Agent {
	l, ok := h.mux.(interface {
		Lost(w muxWhere) ([]Agent, error)
	})
	if !ok {
		return nil
	}
	agents, _ := l.Lost(h.where())
	return agents
}

func (h Herdr) Park(a Agent) error {
	if h.mux != nil {
		return h.mux.Park(h.where(), a)
	}
	if a.WorkspaceID == "" {
		return fmt.Errorf("%s has no workspace to close", a.Name)
	}
	_, err := h.call(30*time.Second, "workspace", "close", a.WorkspaceID)
	return err
}

// parkRank orders park candidates: 0 dead (status unknown), 1 done or idle,
// 2 waiting on the operator; -1 never parked (working, blocked at a prompt).
func parkRank(a Agent) int {
	switch a.Status {
	case "unknown":
		return 0
	case "idle", "done":
		if strings.HasPrefix(a.Tokens["sh_state"], "needs you") {
			return 2
		}
		return 1
	}
	return -1
}

// parkPlan picks who to park: the named agents (refusing the coordinator and
// anything working), else the lowest-ranked, quiet-longest workers until at
// most keep remain. It returns the agents to park and a line per refusal.
func parkPlan(coordinator string, agents []Agent, keep int, names []string) (park []Agent, notes []string) {
	var workers []Agent
	for _, a := range agents {
		if a.Name != coordinator && a.Backend != rpcBackend {
			workers = append(workers, a)
		}
	}
	if len(names) > 0 {
		for _, n := range names {
			i := slices.IndexFunc(workers, func(a Agent) bool { return a.Name == n })
			switch {
			case n == coordinator:
				notes = append(notes, "not parking the coordinator")
			case i < 0:
				notes = append(notes, "no agent named "+n)
			case workers[i].Status == "working":
				notes = append(notes, n+" is working; not parked")
			default:
				park = append(park, workers[i])
			}
		}
		return park, notes
	}
	excess := len(workers) - keep
	if excess <= 0 {
		return nil, []string{fmt.Sprintf("%d workers, limit %d: nothing to park", len(workers), keep)}
	}
	var cands []Agent
	for _, a := range workers {
		if parkRank(a) >= 0 {
			cands = append(cands, a)
		}
	}
	slices.SortStableFunc(cands, func(a, b Agent) int {
		if r := parkRank(a) - parkRank(b); r != 0 {
			return r
		}
		return int(a.Seq - b.Seq)
	})
	notes = append(notes, fmt.Sprintf("%d workers, limit %d: parking up to %d", len(workers), keep, excess))
	if len(cands) > excess {
		cands = cands[:excess]
	}
	if left := excess - len(cands); left > 0 {
		notes = append(notes, fmt.Sprintf("still %d over: the rest are working or at a prompt", left))
	}
	return cands, notes
}

func parkCmd(cfg Config, h Herdr, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("park", flag.ContinueOnError)
	keep := fs.Int("keep", parkKeepDefault(cfg), "park idle workers until at most this many remain")
	dry := fs.Bool("dry-run", false, "say what would be parked")
	fs.BoolVar(dry, "n", false, "short for --dry-run")
	names, err := interspersed(fs, args)
	if err != nil {
		return err
	}
	agents, err := h.Agents()
	if err != nil {
		return fmt.Errorf("park: %w", err)
	}
	park, notes := parkPlan(cfg.CoordinatorName, agents, *keep, names)
	for _, n := range notes {
		fmt.Fprintln(out, "park:", n)
	}
	var errs []string
	for _, a := range park {
		why := a.Status
		if s := a.Tokens["sh_state"]; s != "" {
			why = s
		}
		if *dry {
			fmt.Fprintf(out, "would park %s (%s)\n", a.Name, why)
			continue
		}
		if err := h.Park(a); err != nil {
			errs = append(errs, a.Name+": "+err.Error())
			continue
		}
		fmt.Fprintf(out, "parked %s (%s)\n", a.Name, why)
	}
	if len(park) > 0 && !*dry {
		fmt.Fprintln(out, "park: resume any of them with: quartermaster resume <bead>")
	}
	if len(errs) > 0 {
		return fmt.Errorf("park: %s", strings.Join(errs, "; "))
	}
	return nil
}

// parkKeepDefault is $QM_SLOTS, as ws-park took it, else this host's slots.
func parkKeepDefault(cfg Config) int {
	if n, err := strconv.Atoi(os.Getenv("QM_SLOTS")); err == nil && n >= 0 {
		return n
	}
	return cfg.slots(localHost)
}
