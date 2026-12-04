package main

// `quartermaster gitea get` is the close verifier's only way to call the
// Gitea API. `gt api` can write (-X, -f/-F fields, --input), and permission
// globs over its flags are easy to slip past (-XPOST, --method=post, combined
// short flags), so the verifier is allowed this wrapper instead: it accepts an
// endpoint and a few output flags, and always runs `gt api --method=GET`.

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"unicode"
)

const giteaGetUsage = `usage: quartermaster gitea get <endpoint> [-R owner/repo] [--host url] [--jq expr] [--paginate] [--max-pages n]

A read-only Gitea API call: runs gt api --method=GET on the endpoint, a path
under /api/v1 such as repos/{owner}/{repo}/actions/runs/42/jobs. No request
body, method or header flags are accepted.
`

// giteaGetArgs validates `quartermaster gitea get` arguments and returns the
// gt argv to run. Every value is passed in --flag=value form and the endpoint
// after "--", so nothing the caller supplies can become another gt flag.
func giteaGetArgs(args []string) ([]string, error) {
	var endpoint, repo, host, jq, maxPages string
	paginate := false
	value := func(i *int, name, a string) (string, error) {
		if _, v, ok := strings.Cut(a, "="); ok {
			return v, nil
		}
		if *i+1 >= len(args) {
			return "", fmt.Errorf("gitea get: %s needs a value", name)
		}
		*i++
		return args[*i], nil
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		name, _, _ := strings.Cut(a, "=")
		var err error
		switch {
		case name == "-R" || name == "--repo":
			repo, err = value(&i, name, a)
		case name == "--host":
			host, err = value(&i, name, a)
		case name == "-q" || name == "--jq":
			jq, err = value(&i, name, a)
		case name == "--max-pages":
			maxPages, err = value(&i, name, a)
		case a == "--paginate":
			paginate = true
		case a == "-h" || a == "--help":
			return nil, errors.New(strings.TrimSpace(giteaGetUsage))
		case strings.HasPrefix(a, "-"):
			return nil, fmt.Errorf("gitea get: flag %q is not allowed (read-only GET only)\n%s", a, giteaGetUsage)
		case endpoint != "":
			return nil, fmt.Errorf("gitea get: one endpoint only, got %q and %q", endpoint, a)
		default:
			endpoint = a
		}
		if err != nil {
			return nil, err
		}
	}
	if endpoint == "" {
		return nil, errors.New(strings.TrimSpace(giteaGetUsage))
	}
	if err := giteaGetCheckValue("endpoint", endpoint); err != nil {
		return nil, err
	}
	if strings.Contains(endpoint, "://") && !strings.HasPrefix(endpoint, "https://") && !strings.HasPrefix(endpoint, "http://") {
		return nil, fmt.Errorf("gitea get: endpoint %q must be an API path or an http(s) URL", endpoint)
	}
	out := []string{"gt", "api", "--method=GET"}
	for _, f := range []struct{ name, val string }{{"repo", repo}, {"host", host}} {
		if f.val == "" {
			continue
		}
		if err := giteaGetCheckValue(f.name, f.val); err != nil {
			return nil, err
		}
		out = append(out, "--"+f.name+"="+f.val)
	}
	if jq != "" {
		out = append(out, "--jq="+jq)
	}
	if paginate {
		out = append(out, "--paginate")
	}
	if maxPages != "" {
		if n, err := strconv.Atoi(maxPages); err != nil || n < 1 {
			return nil, fmt.Errorf("gitea get: --max-pages %q is not a positive number", maxPages)
		}
		out = append(out, "--max-pages="+maxPages)
	}
	return append(out, "--", endpoint), nil
}

// giteaGetCheckValue refuses empty values, a leading "-" and whitespace or
// control characters in an endpoint, repo or host.
func giteaGetCheckValue(name, v string) error {
	if v == "" || strings.HasPrefix(v, "-") {
		return fmt.Errorf("gitea get: %s %q is not allowed", name, v)
	}
	for _, r := range v {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("gitea get: %s %q contains whitespace or control characters", name, v)
		}
	}
	return nil
}

// giteaCmd runs `quartermaster gitea get ...`.
func giteaCmd(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] != "get" {
		return errors.New(strings.TrimSpace(giteaGetUsage))
	}
	argv, err := giteaGetArgs(args[1:])
	if err != nil {
		return err
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin = nil // no @- or --input body can be read from here
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.Env = os.Environ()
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("gitea get: %w", err)
	}
	return nil
}
