package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestGiteaGetArgsBuildsGETOnlyArgv(t *testing.T) {
	cases := []struct {
		args []string
		want []string
	}{
		{
			[]string{"repos/o/r/actions/runs/42/jobs"},
			[]string{"gt", "api", "--method=GET", "--", "repos/o/r/actions/runs/42/jobs"},
		},
		{
			[]string{"repos/{owner}/{repo}/actions/runs", "-R", "o/r", "--jq", ".workflow_runs[].id", "--paginate", "--max-pages=3"},
			[]string{"gt", "api", "--method=GET", "--repo=o/r", "--jq=.workflow_runs[].id", "--paginate", "--max-pages=3", "--", "repos/{owner}/{repo}/actions/runs"},
		},
		{
			[]string{"--host=https://gitea.example.com", "-q", "-x", "version"},
			[]string{"gt", "api", "--method=GET", "--host=https://gitea.example.com", "--jq=-x", "--", "version"},
		},
		{
			[]string{"https://gitea.example.com/api/v1/repos/o/r"},
			[]string{"gt", "api", "--method=GET", "--", "https://gitea.example.com/api/v1/repos/o/r"},
		},
	}
	for _, c := range cases {
		got, err := giteaGetArgs(c.args)
		if err != nil {
			t.Fatalf("giteaGetArgs(%q): %v", c.args, err)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("giteaGetArgs(%q)\n got %q\nwant %q", c.args, got, c.want)
		}
	}
}

func TestGiteaGetArgsRefusesWrites(t *testing.T) {
	for _, args := range [][]string{
		{},
		{"repos/o/r/issues", "-X", "POST"},
		{"repos/o/r/issues", "-XPOST"},
		{"repos/o/r/issues", "--method=POST"},
		{"repos/o/r/issues", "--method", "DELETE"},
		{"repos/o/r/issues", "-f", "title=x"},
		{"repos/o/r/issues", "-ftitle=x"},
		{"repos/o/r/issues", "-F", "x=1"},
		{"repos/o/r/issues", "--raw-field=title=x"},
		{"repos/o/r/issues", "--field", "x=1"},
		{"repos/o/r/issues", "--input", "-"},
		{"repos/o/r/issues", "-H", "X-HTTP-Method-Override: DELETE"},
		{"repos/o/r/issues", "--output-file", "x"},
		{"repos/o/r/issues", "--sudo", "admin"},
		{"repos/o/r/issues", "-if"},
		{"repos/o/r", "repos/o/s"},
		{"-repos/o/r"},
		{"repos/o/r", "-R", "--method=POST"},
		{"repos/o/r", "--host", "-X"},
		{"repos/o/r", "-R"},
		{"repos/o r"},
		{"repos/o/r\nx"},
		{"file:///etc/passwd"},
		{"repos/o/r", "--max-pages", "0"},
	} {
		if got, err := giteaGetArgs(args); err == nil {
			t.Errorf("giteaGetArgs(%q) = %q, want an error", args, got)
		}
	}
}

func TestGiteaCmdRunsGtWithGETOnly(t *testing.T) {
	dir := t.TempDir()
	logf := filepath.Join(dir, "argv")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + logf + "\necho '{\"ok\":true}'\n"
	if err := os.WriteFile(filepath.Join(dir, "gt"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	var out, errb strings.Builder
	if err := giteaCmd([]string{"get", "repos/o/r/actions/runs/7", "-R", "o/r"}, &out, &errb); err != nil {
		t.Fatalf("giteaCmd: %v (stderr %q)", err, errb.String())
	}
	if strings.TrimSpace(out.String()) != `{"ok":true}` {
		t.Errorf("stdout = %q", out.String())
	}
	b, err := os.ReadFile(logf)
	if err != nil {
		t.Fatal(err)
	}
	want := "api\n--method=GET\n--repo=o/r\n--\nrepos/o/r/actions/runs/7\n"
	if string(b) != want {
		t.Errorf("gt argv = %q, want %q", b, want)
	}
	if err := giteaCmd([]string{"post", "x"}, &out, &errb); err == nil {
		t.Error("giteaCmd(post) succeeded, want usage error")
	}
}

func TestVerifierClaudeAllowsGiteaReadsOnly(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, argv := range [][]string{defaultVerifierCommand, VerifierConfig{}.claudeVerifierCommand()} {
		allowed, disallowed := "", ""
		for i, a := range argv {
			if i+1 < len(argv) && a == "--allowedTools" {
				allowed = argv[i+1]
			}
			if i+1 < len(argv) && a == "--disallowedTools" {
				disallowed = argv[i+1]
			}
		}
		for _, want := range []string{
			"Bash(gt pr view:*)", "Bash(gt pr checks:*)", "Bash(gt run view:*)", "Bash(gt run list:*)",
			"Bash(gt run jobs:*)", "Bash(gt issue view:*)", "Bash(quartermaster gitea get:*)",
		} {
			if !strings.Contains(allowed, want) {
				t.Errorf("--allowedTools lacks %s: %s", want, allowed)
			}
		}
		for _, never := range []string{"Bash(gt api", "Bash(gt run logs", "Bash(gt pr merge", "Bash(gt:*)"} {
			if strings.Contains(allowed, never) {
				t.Errorf("--allowedTools contains %s", never)
			}
		}
		if disallowed != "" {
			for _, want := range []string{"Bash(gt api:*)", "Bash(gt *--sudo*)", "Bash(gt run logs:*)"} {
				if !strings.Contains(disallowed, want) {
					t.Errorf("--disallowedTools lacks %s", want)
				}
			}
		}
	}
}

func TestVerifierAgyAllowsGiteaReadsOnly(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	settings, err := VerifierConfig{Backend: "agy"}.agySettings()
	if err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{
		"gt run view 42 -R o/r",
		"gt run view 42 -R o/r --log",
		"gt run jobs 42 -R o/r",
		"gt pr checks 7 -R o/r",
		"gt pr view 7 -R o/r --json state",
		"quartermaster gitea get repos/o/r/actions/runs/42/jobs -R o/r",
	} {
		if allowed, denied := evalAgyCommandPolicy(t, settings, cmd); !allowed || denied {
			t.Errorf("%q: allowed=%v denied=%v, want allowed", cmd, allowed, denied)
		}
	}
	for _, cmd := range []string{
		"gt api repos/o/r/actions/runs/42/jobs",
		"gt api -X POST repos/o/r/issues",
		"gt run logs 42 -R o/r",
		"gt run download 42",
		"gt run rerun 42",
		"gt pr merge 7",
		"gt pr view 7 --sudo admin",
		"gt run view 42 -R o/r --sudo=admin",
	} {
		if allowed, _ := evalAgyCommandPolicy(t, settings, cmd); allowed {
			t.Errorf("%q allowed, want refused", cmd)
		}
	}
}

func TestVerifierPromptNamesGiteaReads(t *testing.T) {
	if got := verifierGiteaHint(""); !strings.Contains(got, "quartermaster gitea get") || !strings.Contains(got, "gt run view") {
		t.Errorf("hint lacks the gt reads: %q", got)
	}
	if got := verifierGiteaHint("gitea.example.com"); !strings.Contains(got, "origin is on gitea.example.com") {
		t.Errorf("hint lacks the origin host: %q", got)
	}
	cfg := defaultConfig()
	cfg.Repo = t.TempDir()
	p := verifierPrompt(cfg, Bead{ID: "x-1", Title: "t", Description: "d\n\n## Acceptance\n\n- it works\n"})
	if !strings.Contains(p, "quartermaster gitea get") {
		t.Errorf("verifier prompt lacks the Gitea hint:\n%s", p)
	}
	cfg.Verifier.Backend = "pi"
	if p := verifierPrompt(cfg, Bead{ID: "x-1", Title: "t"}); strings.Contains(p, "quartermaster gitea get") {
		t.Error("pi verifier (no shell) was told to use gt")
	}
}

func TestRemoteURLHost(t *testing.T) {
	for raw, want := range map[string]string{
		"https://gitea.example.com/simon/platform.git": "gitea.example.com",
		"ssh://git@gitea.example.com:2222/o/r.git":     "gitea.example.com",
		"git@github.com:o/r.git":                       "github.com",
		"/local/path":                                  "",
		"":                                             "",
	} {
		if got := remoteURLHost(raw); got != want {
			t.Errorf("remoteURLHost(%q) = %q, want %q", raw, got, want)
		}
	}
}
