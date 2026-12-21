package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// claudeLockWait is how long trustRoleDir waits for a Claude Code session to
// finish its own write to .claude.json.
var claudeLockWait = 3 * time.Second

// trustRoleDir records the folder-trust answer for bead id's role directory in
// Claude Code's .claude.json, so a worktree = false worker doesn't open on
// "Trust this folder?" for a directory quartermaster just made.
//
// It takes a bead id, not a path, and marks only <state>/roles/<bead>, only
// while that is a real and still empty directory: there is nothing in it to
// review yet. Worktrees and repositories keep the prompt.
func trustRoleDir(id string) error {
	dir, err := roleDir(id)
	if err != nil {
		return err
	}
	// A symlink here would trust wherever it points.
	if _, ok := hasRoleDir(id); !ok {
		return fmt.Errorf("%s is not a directory", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("%s is not empty", dir)
	}
	// Claude Code keys projects by the resolved working directory.
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return err
	}
	return setClaudeTrust(claudeJSONPath(), dir)
}

// setClaudeTrust sets hasTrustDialogAccepted on dir's entry in the
// .claude.json at path and keeps everything else in the file. A missing or
// unreadable file is an error and stays as it is. Call it through
// trustRoleDir, which bounds what dir can be.
func setClaudeTrust(path, dir string) error {
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	unlock, err := lockClaudeJSON(path)
	if err != nil {
		return err
	}
	defer unlock()

	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	root, err := jsonObject(b)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	projects, err := jsonObject(root["projects"])
	if err != nil {
		return fmt.Errorf("%s: projects: %w", path, err)
	}
	project, err := jsonObject(projects[dir])
	if err != nil {
		return fmt.Errorf("%s: project %s: %w", path, dir, err)
	}
	if string(project["hasTrustDialogAccepted"]) == "true" {
		return nil
	}
	project["hasTrustDialogAccepted"] = json.RawMessage("true")
	if projects[dir], err = json.Marshal(project); err != nil {
		return err
	}
	if root["projects"], err = json.Marshal(projects); err != nil {
		return err
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(root); err != nil {
		return err
	}
	return replaceFile(path, out.Bytes(), fi.Mode().Perm())
}

// jsonObject decodes one JSON object a level deep; absent or null is empty.
func jsonObject(b json.RawMessage) (map[string]json.RawMessage, error) {
	var m map[string]json.RawMessage
	if b != nil {
		if err := json.Unmarshal(b, &m); err != nil {
			return nil, err
		}
	}
	if m == nil {
		m = map[string]json.RawMessage{}
	}
	return m, nil
}

// lockClaudeJSON takes the lock Claude Code holds around its own writes, a
// directory named <file>.lock, so neither side drops the other's change. A
// lock that stays held is left alone, even a stale one: Claude Code clears
// those itself, and the cost of giving up is one trust prompt.
func lockClaudeJSON(path string) (unlock func(), err error) {
	lock := path + ".lock"
	for deadline := time.Now().Add(claudeLockWait); ; time.Sleep(25 * time.Millisecond) {
		err := os.Mkdir(lock, 0o700)
		if err == nil {
			return func() { _ = os.Remove(lock) }, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("%s is held", lock)
		}
	}
}

// replaceFile swaps in data for the file at path in one rename.
func replaceFile(path string, data []byte, mode fs.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp.*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // gone already once renamed
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(mode)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
