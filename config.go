package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func (a *app) restoreDiffRenderer() {
	data, err := os.ReadFile(a.diffRendererFile)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		a.notice = "Could not read diff renderer preference: " + err.Error()
		return
	}
	switch mode := strings.TrimSpace(string(data)); mode {
	case "builtin":
	case "delta":
		a.preferDelta = true
		if path, err := exec.LookPath("delta"); err == nil {
			a.deltaPath = path
		} else {
			a.notice = "Using built-in diff colors because delta is missing from PATH"
		}
	default:
		a.notice = fmt.Sprintf("Unknown diff renderer preference %q", mode)
	}
}

func (a *app) saveDiffRenderer() error {
	if a.diffRendererFile == "" {
		return errors.New("user configuration directory is unavailable")
	}
	dir := filepath.Dir(a.diffRendererFile)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".diff-renderer-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())

	mode := "builtin"
	if a.preferDelta {
		mode = "delta"
	}
	_, writeErr := file.WriteString(mode + "\n")
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), a.diffRendererFile)
}
