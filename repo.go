package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	statusPane = iota
	filesPane
	branchesPane
	commitsPane
	stashPane
	paneCount
	commitFilesPane    = paneCount
	remoteBranchesPane = paneCount + 1
	paneStateCount     = paneCount + 2
)

var paneTitles = [paneStateCount]string{"Status", "Files", "Branches", "Commits", "Stash", "Commit files", "Remote branches"}

type entry struct {
	id, label, author, parent      string
	upstream                       string
	head, upstreamHead             string
	staged, changed                string
	commitDate                     time.Time
	untracked, conflicted, current bool
	ahead, behind, branchChecked   bool
}

type statusPath struct {
	Path, Status string
}

type statusResult struct {
	Status struct {
		Staged, Changed, Untracked, Unmerged, Conflicted []statusPath
	}
}

type repository struct{ dir string }

func openRepo(dir string) (repository, error) {
	repo := repository{dir: dir}
	root, err := repo.run("root")
	if err != nil {
		return repository{}, err
	}
	root = strings.TrimSuffix(strings.TrimSuffix(root, "\n"), "\r")
	if !filepath.IsAbs(root) {
		return repository{}, fmt.Errorf("arc root returned an invalid path %q", root)
	}
	return repository{dir: root}, nil
}

func (r repository) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "arc", args...)
	cmd.Dir = r.dir
	return cmd
}

func (r repository) output(ctx context.Context, args ...string) (string, error) {
	var stderr bytes.Buffer
	cmd := r.command(ctx, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		message := strings.TrimSpace(stderr.String())
		if message == "" {
			message = strings.TrimSpace(string(out))
		}
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return "", fmt.Errorf("arc %s: %w\n%s", strings.Join(args, " "), err, message)
	}
	return string(out), nil
}

func (r repository) run(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return r.output(ctx, args...)
}

func (r repository) json(ctx context.Context, dst any, args ...string) error {
	out, err := r.output(ctx, args...)
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(out), dst); err != nil {
		return fmt.Errorf("decode arc %s: %w", strings.Join(args, " "), err)
	}
	return nil
}

func (r repository) load(ctx context.Context, pane int) ([]entry, error) {
	var rows []entry
	switch pane {
	case statusPane:
		var info struct{ Branch, Hash string }
		if err := r.json(ctx, &info, "info", "--json"); err != nil {
			return nil, err
		}
		head := info.Branch
		if head == "" {
			head = shortID(info.Hash)
		}
		rows = append(rows, entry{label: head})
	case filesPane:
		var files statusResult
		if err := r.json(ctx, &files, "status", "--json", "-uall"); err != nil {
			return nil, err
		}
		return files.entries(), nil
	case commitsPane:
		var commits []struct {
			Commit, Author, Message string
			Parents                 []string
		}
		if err := r.json(ctx, &commits, "log", "--json", "-n50"); err != nil {
			return nil, err
		}
		for _, commit := range commits {
			title, _, _ := strings.Cut(commit.Message, "\n")
			row := entry{id: commit.Commit, label: title, author: commit.Author}
			if len(commit.Parents) > 0 {
				row.parent = commit.Parents[0]
			}
			rows = append(rows, row)
		}
	case stashPane:
		var stashes []struct{ ID, Description string }
		if err := r.json(ctx, &stashes, "stash", "list", "--json"); err != nil {
			return nil, err
		}
		for i, stash := range stashes {
			rows = append(rows, entry{id: stash.ID, label: fmt.Sprintf("%d  %s", i, stash.Description)})
		}
	}
	return rows, nil
}

func shortID(id string) string { return id[:min(len(id), 8)] }

func (r repository) branches(ctx context.Context) (local, remote []entry, err error) {
	var branches []struct {
		Name, Remote   string
		Local, Current bool
		Commit         struct{ ID, Date string }
	}
	if err := r.json(ctx, &branches, "branch", "--all", "-vv", "--json"); err != nil {
		return nil, nil, err
	}
	remoteHeads := make(map[string]string)
	for _, branch := range branches {
		if !branch.Local {
			remoteHeads[branch.Name] = branch.Commit.ID
		}
	}
	for _, branch := range branches {
		if branch.Name == "" {
			continue
		}
		row := entry{id: branch.Name, label: branch.Name, current: branch.Current, upstream: branch.Remote}
		if branch.Local {
			row.commitDate, _ = time.Parse(time.RFC3339, branch.Commit.Date)
			upstream := branch.Remote
			if upstream == "" {
				upstream = "arcadia/trunk"
			}
			row.head, row.upstreamHead = branch.Commit.ID, remoteHeads[upstream]
			local = append(local, row)
		} else {
			remote = append(remote, row)
		}
	}
	sort.SliceStable(local, func(i, j int) bool {
		if local[i].current != local[j].current {
			return local[i].current
		}
		return local[i].commitDate.After(local[j].commitDate)
	})
	return local, remote, nil
}

func (row entry) needsBranchCheck() bool {
	return row.head != "" && row.upstreamHead != "" && row.head != row.upstreamHead
}

func (r repository) branchDivergence(ctx context.Context, row entry) (ahead, behind bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var counts struct{ Ahead, Behind int }
	if err := r.json(ctx, &counts, "merge-base", "--json", "--", row.head, row.upstreamHead); err != nil {
		return false, false, err
	}
	return counts.Ahead > 0, row.upstream != "" && counts.Behind > 0, nil
}

func (r repository) commitFiles(ctx context.Context, commit entry) ([]entry, error) {
	var result []struct{ Names []statusPath }
	args := []string{"diff", "--name-status", "--json", commit.parent, commit.id}
	if commit.parent == "" {
		args = []string{"show", "--name-status", "--json", "--", commit.id}
	}
	if err := r.json(ctx, &result, args...); err != nil {
		return nil, err
	}
	var rows []entry
	for _, block := range result {
		for _, file := range block.Names {
			if file.Path != "" {
				rows = append(rows, entry{id: file.Path, label: file.Path, changed: statusLetter(file.Status)})
			}
		}
	}
	return rows, nil
}

func (s statusResult) entries() []entry {
	type marks struct{ index, worktree string }
	paths := make(map[string]marks)
	for _, p := range s.Status.Staged {
		mark := paths[p.Path]
		mark.index = p.Status
		paths[p.Path] = mark
	}
	for _, p := range s.Status.Changed {
		mark := paths[p.Path]
		mark.worktree = p.Status
		paths[p.Path] = mark
	}
	for _, p := range s.Status.Untracked {
		paths[p.Path] = marks{worktree: "untracked"}
	}
	for _, p := range append(s.Status.Unmerged, s.Status.Conflicted...) {
		paths[p.Path] = marks{worktree: "conflicted"}
	}
	names := make([]string, 0, len(paths))
	for path := range paths {
		names = append(names, path)
	}
	sort.Strings(names)
	rows := make([]entry, 0, len(names))
	for _, path := range names {
		mark := paths[path]
		index, worktree := statusLetter(mark.index), statusLetter(mark.worktree)
		rows = append(rows, entry{
			id: path, label: path,
			staged: index, changed: worktree,
			untracked: worktree == "?", conflicted: index == "U" || worktree == "U",
		})
	}
	return rows
}

func statusLetter(status string) string {
	switch status {
	case "":
		return ""
	case "untracked":
		return "?"
	case "new file", "added":
		return "A"
	case "unmerged", "conflicted", "conflict":
		return "U"
	default:
		code, _ := utf8.DecodeRuneInString(status)
		return string(unicode.ToUpper(code))
	}
}

func (r repository) preview(ctx context.Context, pane int, row, commit entry) (string, error) {
	switch pane {
	case statusPane:
		out, err := r.output(ctx, "status", "--branch")
		return r.dir + "\n\n" + out, err
	case filesPane:
		if row.untracked {
			return r.untrackedPreview(row.id)
		}
		var sections []string
		for _, diff := range []struct {
			show  bool
			title string
			args  []string
		}{
			{row.changed != "", "Unstaged", []string{"diff", "--no-color", "--git", "--", row.id}},
			{row.staged != "", "Staged", []string{"diff", "--cached", "--no-color", "--git", "--", row.id}},
		} {
			if diff.show {
				out, err := r.output(ctx, diff.args...)
				if err != nil {
					return "", err
				}
				sections = append(sections, diff.title+"\n\n"+out)
			}
		}
		return strings.Join(sections, "\n"), nil
	case branchesPane, remoteBranchesPane:
		return r.output(ctx, "log", "--no-color", "--oneline", "--graph", "-n30", "--", row.id)
	case commitsPane:
		return r.output(ctx, "show", "--no-color", "--git", "--", row.id)
	case commitFilesPane:
		if commit.parent == "" {
			return r.output(ctx, "show", "--no-color", "--git", "--relative=/"+row.id, "--", commit.id)
		}
		return r.output(ctx, "diff", "--no-color", "--git", commit.parent, commit.id, "--", row.id)
	case stashPane:
		return r.output(ctx, "stash", "show", "--git", "-u", "--", row.id)
	}
	return "", nil
}

func (r repository) renderDelta(ctx context.Context, path string, width int, diff string) (string, error) {
	cmd := exec.CommandContext(ctx, path, "--paging=never", "--true-color=always", fmt.Sprintf("--width=%d", width))
	cmd.Dir = r.dir
	cmd.Stdin = strings.NewReader(terminalText(diff))
	out, err := cmd.Output()
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok && len(exit.Stderr) > 0 {
			return "", fmt.Errorf("delta: %s", strings.TrimSpace(string(exit.Stderr)))
		}
		return "", fmt.Errorf("delta: %w", err)
	}
	return string(out), nil
}

func (r repository) untrackedPreview(path string) (string, error) {
	root, err := os.OpenRoot(r.dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	info, err := root.Lstat(path)
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := root.Readlink(path)
		return "Symlink → " + target, err
	}
	if !info.Mode().IsRegular() {
		return info.Mode().String() + " " + path, nil
	}
	file, err := root.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	const limit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return "", err
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return "Binary file " + path, nil
	}
	if len(data) > limit {
		return string(data[:limit]) + "\n… preview limited to 64 KiB", nil
	}
	return string(data), nil
}

func terminalText(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return '�'
		}
		return r
	}, text)
}

func rowText(text string) string {
	return strings.NewReplacer("\n", `\n`, "\t", `\t`).Replace(terminalText(text))
}
