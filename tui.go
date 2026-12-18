package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rivo/uniseg"

	"lazyarc/pkg/gocui"
)

const (
	detailView = "detail"
	footerView = "footer"
	dialogView = "dialog"
	promptView = "prompt"
	prTitle    = "Pull request"
)

var roundedFrameRunes = []rune{'─', '│', '╭', '╮', '╰', '╯'}
var previewTitles = [paneStateCount]string{"Working tree", "Diff", "Branch history", "Commit details", "Stash changes", "Patch", "Remote branch history"}
var branchTabs = []string{"Local", "Remote"}

const (
	redSGR     = "31"
	greenSGR   = "32"
	yellowSGR  = "33"
	magentaSGR = "35"
	cyanSGR    = "36"
)

type app struct {
	repo                        repository
	gui                         *gocui.Gui
	rows                        [paneStateCount][]entry
	selected                    [paneStateCount]int
	pane                        int
	commit                      entry
	remoteBranches              bool
	detailFocused               bool
	detail, detailTitle, notice string
	cancelPreview               context.CancelFunc
	detailScroll                int
	diffRendererFile            string
	preferDelta                 bool
	deltaPath                   string
	deltaWidth                  int
	busy                        bool
	promptTitle, promptBody     string
	submit                      func(string)
	promptInput                 bool
	menu                        []menuItem
	menuIndex                   int
	cancelRefresh               context.CancelFunc
	cancelFilesPoll             context.CancelFunc
	cancelCommitFiles           context.CancelFunc
	branchCheckContext          context.Context
	branchStatusCache           map[string]entry
	checkingBranch              bool
	loading                     [paneStateCount]bool
	loadErrors                  [paneStateCount]error
	renderedDetail              string
	redrawRows                  [paneStateCount]bool
	labelScroll                 *labelScroll
}

type menuItem struct {
	key   rune
	label string
	run   func()
}

type labelScroll struct {
	pane, index, width int
	row                entry
	label              string
	offset             int
	timer              *time.Timer
}

func isFilePane(pane int) bool { return pane == filesPane || pane == commitFilesPane }

func (a *app) ready() bool {
	return !a.busy && !a.loading[a.pane] && a.loadErrors[a.pane] == nil
}

func (a *app) configure() {
	a.gui.Highlight = true
	a.gui.Mouse = true
	a.gui.ShowListFooter = true
	a.gui.SelFgColor = gocui.ColorGreen | gocui.AttrBold
	a.gui.SelFrameColor = a.gui.SelFgColor
	a.gui.NextSearchMatchKeys = shortcutKeys(gocui.NewKeyRune('n'))
	a.gui.PrevSearchMatchKeys = shortcutKeys(gocui.NewKeyRune('N'))
	a.gui.SearchEscapeKeys = nil
	a.gui.SetOnSelectSearchResultFunc(func(view *gocui.View, index int) {
		if view.Name() == detailView {
			a.detailScroll = view.OriginY()
		} else if view.Name() == paneTitles[a.pane] && index >= 0 && index < len(a.rows[a.pane]) {
			a.focusRow(a.pane, index)
		}
	})
	a.gui.SetRenderSearchStatusFunc(func(view *gocui.View, index, total int) {
		status := "No matches"
		if total > 0 {
			status = fmt.Sprintf("%d/%d", index+1, total)
		}
		if view.Name() == detailView {
			view.Subtitle = status
		} else {
			view.Footer = status
		}
	})
	a.gui.SetManagerFunc(a.layout)
	a.bindKeys()
	a.bindDetailKeys()
	a.bindMouse()
}

func (a *app) current() entry {
	if rows := a.rows[a.pane]; len(rows) > 0 {
		return rows[a.selected[a.pane]]
	}
	return entry{}
}

func (a *app) refreshPreview() {
	a.loadPreview(false)
}

func hasDiffPreview(pane int, row entry) bool {
	return (pane == filesPane && !row.untracked) || pane == commitsPane || pane == stashPane || pane == commitFilesPane
}

func (a *app) toggleDelta() {
	if !a.preferDelta {
		path, err := exec.LookPath("delta")
		if err != nil {
			a.notice = "Delta renderer requires delta in PATH"
			return
		}
		a.deltaPath, a.notice = path, "Diff renderer · delta"
	} else {
		a.deltaPath, a.notice = "", "Diff renderer · built-in"
	}
	a.preferDelta = a.deltaPath != ""
	if err := a.saveDiffRenderer(); err != nil {
		a.notice += " · Could not save preference: " + err.Error()
	}
	if !a.busy && a.detailTitle == previewTitles[a.pane] && hasDiffPreview(a.pane, a.current()) {
		a.loadPreview(true)
	}
}

func (a *app) loadPreview(keepView bool) {
	a.stopPreview()
	pane, row, commit := a.pane, a.current(), a.commit
	if !keepView {
		a.clearDetailSearch()
		a.detail, a.detailTitle, a.detailScroll = "", previewTitles[pane], 0
	}
	if a.loading[pane] {
		a.detail = "Loading…"
		return
	}
	if err := a.loadErrors[pane]; err != nil {
		a.detail = terminalText(err.Error())
		return
	}
	if pane != statusPane && row.id == "" {
		a.detail = "No " + strings.ToLower(paneTitles[pane])
		return
	}
	hasDiff := hasDiffPreview(pane, row)
	deltaPath, deltaWidth := a.deltaPath, 0
	if hasDiff && deltaPath != "" {
		if view, err := a.gui.View(detailView); err == nil {
			deltaWidth = view.InnerWidth()
		}
		a.deltaWidth = deltaWidth
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.cancelPreview = cancel
	if !keepView {
		a.detail = "Loading…"
	}
	go func() {
		readCtx, timeout := context.WithTimeout(ctx, 30*time.Second)
		defer timeout()
		out, err := a.repo.preview(readCtx, pane, row, commit)
		if err != nil {
			out = terminalText(err.Error())
		} else if pane == branchesPane || pane == remoteBranchesPane {
			out = branchGraphPreview(out)
		} else if hasDiff && deltaPath != "" && deltaWidth > 0 && out != "" {
			rendered, renderErr := a.repo.renderDelta(readCtx, deltaPath, deltaWidth, out)
			if renderErr == nil {
				out = rendered
			} else {
				out = terminalText(renderErr.Error()) + "\n\n" + previewText(out, true)
			}
		} else {
			out = previewText(out, hasDiff)
		}
		if ctx.Err() != nil {
			return
		}
		a.gui.Update(func(*gocui.Gui) error {
			if ctx.Err() == nil {
				a.stopPreview()
				if err == nil || !keepView {
					a.detail = out
				}
			}
			return nil
		})
	}()
}

func previewText(text string, hasDiff bool) string {
	text = terminalText(text)
	if !hasDiff {
		return text
	}

	var result strings.Builder
	result.Grow(len(text))
	inPatch, inHunk := false, false
	for line := range strings.SplitAfterSeq(text, "\n") {
		style := ""
		switch {
		case strings.HasPrefix(line, "diff --"):
			inPatch, inHunk = true, false
			style = "1"
		case line == "\n":
			inPatch, inHunk = false, false
		case inPatch && strings.HasPrefix(line, "@@"):
			inHunk = true
			style = cyanSGR
		case inHunk && strings.HasPrefix(line, "+"):
			style = greenSGR
		case inHunk && strings.HasPrefix(line, "-"):
			style = redSGR
		}
		if style == "" {
			result.WriteString(line)
			continue
		}
		content, _, hasNewline := strings.Cut(line, "\n")
		result.WriteString(styled(content, style))
		if hasNewline {
			result.WriteByte('\n')
		}
	}
	return result.String()
}

func styled(text, sgr string) string { return "\x1b[" + sgr + "m" + text + "\x1b[0m" }

func branchGraphPreview(text string) string {
	var result strings.Builder
	result.Grow(len(text))
	laneColors := [...]string{cyanSGR, magentaSGR, greenSGR, "94", redSGR}

	for rawLine := range strings.SplitAfterSeq(terminalText(text), "\n") {
		line, _, hasNewline := strings.Cut(rawLine, "\n")
		commit := strings.TrimLeft(line, " *|/\\_.-+")
		hash, message, hasMessage := strings.Cut(commit, " ")
		if commit != "" && (len(hash) != 40 || strings.Trim(hash, "0123456789abcdefABCDEF") != "") {
			result.WriteString(rawLine)
			continue
		}

		graph := line[:len(line)-len(commit)]
		// shortcut: colors follow graph columns, use commit ancestry if colors need to follow lanes across columns.
		for column, char := range graph {
			if char == ' ' {
				result.WriteByte(' ')
				continue
			}
			result.WriteString(styled(string(char), laneColors[((column+1)/2)%len(laneColors)]))
		}
		if hash != "" {
			result.WriteString(styled(shortID(hash), yellowSGR))
		}
		if hasMessage {
			result.WriteByte(' ')
			result.WriteString(message)
		}
		if hasNewline {
			result.WriteByte('\n')
		}
	}
	return result.String()
}

func listRow(pane int, row entry) string {
	label := rowText(row.label)
	switch pane {
	case filesPane:
		staged, changed := " ", " "
		fileColor := greenSGR
		switch {
		case row.conflicted:
			fileColor = magentaSGR
		case row.untracked:
			fileColor = yellowSGR
		case row.changed != "":
			fileColor = redSGR
		}
		if row.staged != "" {
			indexColor := greenSGR
			if row.staged == "U" {
				indexColor = magentaSGR
			}
			staged = styled(rowText(row.staged), indexColor)
		}
		if row.changed != "" {
			changed = styled(rowText(row.changed), fileColor)
		}
		return staged + changed + " " + styled(label, fileColor)
	case branchesPane:
		if row.current {
			return styled("* "+label, "1;"+greenSGR)
		}
		return "  " + styled(label, cyanSGR)
	case remoteBranchesPane:
		return styled(label, cyanSGR)
	case commitsPane:
		prefix := styled(rowText(shortID(row.id)), yellowSGR) + " "
		if initials := authorInitials(row.author); initials != "" {
			prefix += styled(rowText(initials), magentaSGR) + " "
		}
		return prefix + label
	case commitFilesPane:
		if row.changed == "" {
			return label
		}
		color := yellowSGR
		switch row.changed {
		case "A":
			color = greenSGR
		case "D":
			color = redSGR
		case "R", "C":
			color = cyanSGR
		}
		return styled(rowText(row.changed), color) + " " + label
	default:
		return label
	}
}

func branchAge(now, commitDate time.Time) string {
	if commitDate.IsZero() {
		return ""
	}
	age := max(0, now.Sub(commitDate))
	switch {
	case age >= 24*time.Hour:
		return fmt.Sprintf("%dd", age/(24*time.Hour))
	case age >= time.Hour:
		return fmt.Sprintf("%dh", age/time.Hour)
	default:
		return fmt.Sprintf("%dm", age/time.Minute)
	}
}

var branchSpinnerFrames = [...]string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

const branchSpinnerInterval = 100 * time.Millisecond

func branchRightLabel(now time.Time, row entry) (string, int) {
	label := branchAge(now, row.commitDate)
	width := len(label)
	if !row.branchChecked && row.needsBranchCheck() {
		frame := now.UnixMilli() / branchSpinnerInterval.Milliseconds() % int64(len(branchSpinnerFrames))
		label = branchSpinnerFrames[frame] + " " + label
		width += 2
	}
	if row.behind {
		label = styled("↓", redSGR) + " " + label
		width += 2
	}
	if row.ahead {
		label = styled("↑", greenSGR) + " " + label
		width += 2
	}
	if row.commitDate.IsZero() && width > 0 {
		label = strings.TrimSuffix(label, " ")
		width--
	}
	return label, width
}

func authorInitials(name string) string {
	parts := strings.Fields(name)
	if len(parts) == 0 {
		return ""
	}
	if len(parts) == 1 {
		runes := []rune(parts[0])
		return string(runes[:min(len(runes), 2)])
	}
	first, _ := utf8.DecodeRuneInString(parts[0])
	second, _ := utf8.DecodeRuneInString(parts[1])
	return string(first) + string(second)
}

func (a *app) stopPreview() {
	if a.cancelPreview != nil {
		a.cancelPreview()
		a.cancelPreview = nil
	}
}

func (a *app) stopReads() {
	a.stopPreview()
	a.branchCheckContext = nil
	a.checkingBranch = false
	if a.cancelRefresh != nil {
		a.cancelRefresh()
	}
	if a.cancelFilesPoll != nil {
		a.cancelFilesPoll()
		a.cancelFilesPoll = nil
	}
	if a.cancelCommitFiles != nil {
		a.cancelCommitFiles()
	}
}

func (a *app) watchFiles(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			handled := make(chan struct{})
			a.gui.UpdateContentOnlyBackground(func(*gocui.Gui) error {
				defer close(handled)
				if ctx.Err() == nil && !a.busy && !a.loading[filesPane] && a.cancelFilesPoll == nil {
					pollCtx, cancel := context.WithCancel(ctx)
					a.cancelFilesPoll = cancel
					a.loadPane(pollCtx, filesPane, true)
				}
				return nil
			})
			select {
			case <-handled:
			case <-ctx.Done():
				return
			}
		}
	}
}

func (a *app) refresh() {
	a.stopReads()
	ctx, cancel := context.WithCancel(context.Background())
	a.cancelRefresh = cancel
	a.loading[remoteBranchesPane] = true
	for pane := range paneCount {
		a.loading[pane] = true
		a.loadPane(ctx, pane, false)
	}
	if a.commit.id != "" {
		a.loadCommitFiles()
	}
	if a.detailTitle == "" || a.detailTitle == previewTitles[a.pane] {
		a.refreshPreview()
	}
}

func (a *app) loadPane(ctx context.Context, pane int, poll bool) {
	commit := a.commit
	go func() {
		readCtx, timeout := context.WithTimeout(ctx, 30*time.Second)
		defer timeout()
		var rows, remotes []entry
		var err error
		switch pane {
		case branchesPane:
			rows, remotes, err = a.repo.branches(readCtx)
		case commitFilesPane:
			rows, err = a.repo.commitFiles(readCtx, commit)
		default:
			rows, err = a.repo.load(readCtx, pane)
		}
		if ctx.Err() != nil {
			return
		}
		a.gui.UpdateBackground(func(*gocui.Gui) error {
			if ctx.Err() != nil {
				return nil
			}
			if poll {
				a.cancelFilesPoll()
				a.cancelFilesPoll = nil
				if err != nil {
					// Keep the last successful status when a background read fails.
					return nil
				}
			}
			if pane == branchesPane {
				a.updatePane(remoteBranchesPane, remotes, err, false)
				if err == nil {
					a.branchCheckContext = ctx
					for i, row := range rows {
						if cached, ok := a.branchStatusCache[row.id]; ok &&
							cached.head == row.head && cached.upstreamHead == row.upstreamHead && cached.upstream == row.upstream {
							rows[i].ahead, rows[i].behind, rows[i].branchChecked = cached.ahead, cached.behind, true
						}
					}
				}
			}
			a.updatePane(pane, rows, err, poll)
			return nil
		})
	}()
}

func (a *app) checkVisibleBranches(first, end int) {
	ctx := a.branchCheckContext
	if a.checkingBranch || ctx == nil || ctx.Err() != nil {
		return
	}
	for i := first; i < end; i++ {
		row := a.rows[branchesPane][i]
		if row.branchChecked || !row.needsBranchCheck() {
			continue
		}
		a.checkingBranch = true
		go a.checkBranch(ctx, i, row)
		return
	}
}

func (a *app) checkBranch(ctx context.Context, i int, row entry) {
	animationCtx, stopAnimation := context.WithCancel(ctx)
	defer stopAnimation()
	go func() {
		ticker := time.NewTicker(branchSpinnerInterval)
		defer ticker.Stop()
		for {
			select {
			case <-animationCtx.Done():
				return
			case <-ticker.C:
				a.gui.UpdateBackground(func(*gocui.Gui) error { return nil })
			}
		}
	}()
	ahead, behind, err := a.repo.branchDivergence(ctx, row)
	a.gui.UpdateBackground(func(*gocui.Gui) error {
		if a.branchCheckContext != ctx || ctx.Err() != nil {
			return nil
		}
		a.checkingBranch = false
		row.ahead, row.behind, row.branchChecked = ahead, behind, true
		a.rows[branchesPane][i] = row
		if err == nil {
			if a.branchStatusCache == nil {
				a.branchStatusCache = make(map[string]entry)
			}
			a.branchStatusCache[row.id] = row
		}
		return nil
	})
}

func (a *app) updatePane(pane int, rows []entry, err error, poll bool) {
	before, hadError := a.current(), a.loadErrors[pane] != nil
	if !slices.Equal(a.rows[pane], rows) {
		index := a.selected[pane]
		a.selected[pane] = min(index, max(0, len(rows)-1))
		if old := a.rows[pane]; index < len(old) {
			for i, row := range rows {
				if row.id == old[index].id {
					a.selected[pane] = i
					break
				}
			}
		}
		a.rows[pane] = rows
		a.redrawRows[pane] = true
	}
	a.loading[pane], a.loadErrors[pane] = false, err
	if pane == a.pane && a.detailTitle == previewTitles[pane] {
		if !poll || before != a.current() || hadError {
			a.refreshPreview()
		} else if before.id != "" && a.cancelPreview == nil {
			a.loadPreview(true)
		}
	}
}

func (a *app) loadCommitFiles() {
	if a.cancelCommitFiles != nil {
		a.cancelCommitFiles()
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.cancelCommitFiles = cancel
	a.loading[commitFilesPane] = true
	a.loadPane(ctx, commitFilesPane, false)
}

func (a *app) openCommitFiles() {
	if a.pane != commitsPane || !a.ready() || a.current().id == "" {
		return
	}
	a.commit = a.current()
	a.rows[commitFilesPane] = nil
	a.selected[commitFilesPane] = 0
	a.redrawRows[commitFilesPane] = true
	a.loadCommitFiles()
	a.focus(commitFilesPane)
}

func (a *app) closeCommitFiles() {
	if a.cancelCommitFiles != nil {
		a.cancelCommitFiles()
		a.cancelCommitFiles = nil
	}
	a.commit = entry{}
	a.focus(commitsPane)
}

func (a *app) finish(out string, err error) {
	a.busy = false
	line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	a.notice = rowText(line)
	if err != nil {
		a.detail, a.detailTitle, a.detailScroll = terminalText(err.Error()), "Error", 0
		a.notice = "Command failed · r refresh"
	}
	a.refresh()
}

func (a *app) operate(args ...string) {
	if a.busy {
		return
	}
	if len(args) == 0 {
		a.notice, a.detailTitle = "", ""
		a.refresh()
		return
	}
	a.runCommands(args)
}

func (a *app) runCommands(commands ...[]string) {
	if a.busy {
		return
	}
	args := commands[0]
	a.stopReads()
	a.busy = true
	a.notice = "Running arc " + args[0] + "…"
	go func() {
		var out string
		var err error
		for i, command := range commands {
			out, err = a.repo.output(context.Background(), command...)
			if err != nil {
				if i > 0 {
					err = fmt.Errorf("after arc %s succeeded: %w", strings.Join(commands[i-1], " "), err)
				}
				break
			}
		}
		a.gui.Update(func(*gocui.Gui) error {
			a.detailTitle = ""
			if err == nil && args[0] == "fetch" {
				clear(a.branchStatusCache)
			}
			if err == nil && len(args) >= 2 && args[0] == "pr" && args[1] == "create" {
				a.detailTitle, a.detailScroll = prTitle, 0
				a.detail = terminalText(out)
				if strings.TrimSpace(out) == "" {
					a.detail = "Pull request created."
				}
			}
			a.finish(out, err)
			return nil
		})
	}()
}

func (a *app) stageHunks(path string) error {
	a.stopReads()
	if err := a.gui.Suspend(); err != nil {
		return err
	}
	cmd := a.repo.command(context.Background(), "add", "-p", "--", path)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	commandErr := cmd.Run()
	if err := a.gui.Resume(); err != nil {
		return err
	}
	a.detailTitle = ""
	a.finish("", commandErr)
	return nil
}

func (a *app) layout(g *gocui.Gui) error {
	w, h := g.Size()
	for _, view := range g.Views() {
		view.Visible = false
	}
	if w < 38 || h < 19 {
		a.stopLabelScroll()
		view, _ := g.SetView("small", 0, 0, max(1, w-1), max(1, h-1), 0)
		view.Visible, view.Frame = true, false
		view.SetContent("Enlarge terminal")
		g.Cursor = false
		_, err := g.SetCurrentView("small")
		return err
	}
	left := min(46, max(16, w/3))
	a.syncLabelScroll(left - 2)
	available := h - 3
	nextY := 0
	for slot := range paneCount {
		pane := a.paneAt(slot)
		title := paneTitles[pane]
		height := 3
		if pane != statusPane {
			height += (available - 15) / 4
			if slot <= (available-15)%4 {
				height++
			}
		}
		view, _ := g.SetView(title, 0, nextY, left-1, nextY+height-1, 0)
		nextY += height
		view.Visible, view.Highlight, view.HighlightInactive = true, true, true
		view.Title, view.TitlePrefix = title, fmt.Sprintf("[%d]", slot+1)
		view.FrameRunes = roundedFrameRunes
		view.InactiveViewSelBgColor = gocui.ColorBlack
		view.SelBgColor, view.SelFgColor = gocui.ColorBlue, gocui.ColorWhite
		view.SelTextColor = gocui.AttrBold
		if slot == branchesPane {
			view.Tabs, view.TabIndex = branchTabs, 0
			view.SelFgColor = g.SelFgColor
			if pane == remoteBranchesPane {
				view.TabIndex = 1
			}
		}
		a.renderList(pane, view)
	}
	detail, _ := g.SetView(detailView, left, 0, w-1, available-1, 0)
	detail.Visible, detail.Title = true, a.detailTitle
	detail.TitlePrefix, detail.FrameRunes = "[0]", roundedFrameRunes
	if a.deltaPath != "" && a.deltaWidth != detail.InnerWidth() &&
		a.detailTitle == previewTitles[a.pane] && a.ready() && a.current().id != "" && hasDiffPreview(a.pane, a.current()) {
		a.loadPreview(true)
	}
	// shortcut: render the current diff as a buffer, stream it if large diffs make redraws slow.
	if a.renderedDetail != a.detail {
		detail.SetContent(a.detail)
		detail.SetOriginX(0)
		detail.RefreshSearch()
		a.renderedDetail = a.detail
	}
	a.detailScroll = min(a.detailScroll, max(0, detail.ViewLinesHeight()-detail.InnerHeight()))
	detail.SetOriginY(a.detailScroll)
	detail.ClampOriginXToContent()

	footer, _ := g.SetView(footerView, 0, h-3, w-1, h, 0)
	footer.Visible, footer.Frame = true, false
	footer.SetContent(a.footer())

	a.layoutDialog(g, w, h)
	return a.setFocus()
}

func (a *app) renderList(pane int, view *gocui.View) {
	index := a.selected[pane]
	lastOrigin := max(0, len(a.rows[pane])-view.InnerHeight())
	origin := max(0, index-view.InnerHeight()+1, min(view.OriginY(), index, lastOrigin))
	if pane == branchesPane {
		a.checkVisibleBranches(origin, min(len(a.rows[pane]), origin+view.InnerHeight()))
		now := time.Now()
		labels := make([]string, len(a.rows[pane]))
		for i, row := range a.rows[pane] {
			labels[i], _ = branchRightLabel(now, row)
		}
		view.SetRightLabels(labels)
	}
	redraw := a.redrawRows[pane]
	if redraw {
		var list strings.Builder
		for i, row := range a.rows[pane] {
			if i > 0 {
				list.WriteByte('\n')
			}
			if scroll := a.labelScroll; scroll != nil && pane == scroll.pane && i == scroll.index {
				row.label = scroll.label[scroll.offset:]
			}
			list.WriteString(listRow(pane, row))
		}
		view.SetContent(list.String())
		a.redrawRows[pane] = false
	}
	view.SetOriginY(origin)
	view.SetCursor(0, index-origin)
	if !view.IsSearching() {
		view.SetOriginX(0)
	} else if redraw {
		view.RefreshSearch()
		view.ClampOriginXToContent()
	}
}

func (a *app) layoutDialog(g *gocui.Gui, w, h int) {
	active := a.submit != nil || len(a.menu) != 0
	width := min(w-4, 66)
	left := (w - width) / 2
	right := left + width - 1
	top, bottom := 0, 2
	if previous, err := g.View(dialogView); err == nil {
		_, top, _, bottom = previous.Dimensions()
	}
	dialog, _ := g.SetView(dialogView, left, top, right, bottom, 0)
	dialog.Visible, dialog.Wrap = active, true
	dialog.Highlight = len(a.menu) != 0
	dialog.SelTextColor = gocui.AttrBold
	dialog.SelBgColor = gocui.ColorBlack
	dialog.FrameRunes = roundedFrameRunes
	input := a.submit != nil && a.promptInput
	if active {
		body := a.promptBody
		dialog.Title, dialog.Footer = a.promptTitle, "Enter confirm · Esc cancel"
		switch {
		case len(a.menu) != 0:
			dialog.Footer = "Enter select · Esc cancel"
			lines := make([]string, 0, len(a.menu))
			for _, item := range a.menu {
				lines = append(lines, string(item.key)+"  "+item.label)
			}
			body = strings.Join(lines, "\n")
		case input:
			dialog.Footer = "Enter submit · Esc cancel"
		}
		if body == "" {
			dialog.SetContent(" ")
		} else {
			dialog.SetContent("\n" + body)
		}
		rows := len(dialog.ViewBufferLines())
		height := max(5, rows+3)
		switch {
		case input && body == "":
			height = 3
		case input:
			height++
		}
		height = min(height, h-4)
		top = (h - height) / 2
		bottom = top + height - 1
		g.SetView(dialogView, left, top, right, bottom, 0)
		dialog.SetOriginY(min(dialog.OriginY(), max(0, rows-dialog.InnerHeight())))
		if len(a.menu) != 0 {
			dialog.SetCursorY(a.menuIndex + 1 - dialog.OriginY())
		}
	}

	prompt, _ := g.SetView(promptView, left, bottom-2, right, bottom, 0)
	prompt.Visible, prompt.Editable, prompt.Frame = input, true, false
	prompt.ParentView = dialog
	prompt.OnPaste = func(text string) error {
		prompt.TextArea.TypeString(text)
		return nil
	}
	g.Cursor = input
}

func (a *app) syncLabelScroll(width int) {
	if a.detailFocused || a.submit != nil || len(a.menu) != 0 || !a.gui.IsFocused() {
		a.stopLabelScroll()
		return
	}
	if view, err := a.gui.View(paneTitles[a.pane]); err == nil && view.IsSearching() {
		a.stopLabelScroll()
		return
	}
	row, index := a.current(), a.selected[a.pane]
	switch a.pane {
	case filesPane:
		width -= 3
	case commitFilesPane:
		if row.changed != "" {
			width -= 2
		}
	case branchesPane:
		if _, labelWidth := branchRightLabel(time.Now(), row); labelWidth > 0 && labelWidth < width {
			width -= labelWidth + 1
		}
		width -= 2
	case remoteBranchesPane:
	case commitsPane:
		width -= uniseg.StringWidth(rowText(shortID(row.id))) + 1
		if initials := authorInitials(row.author); initials != "" {
			width -= uniseg.StringWidth(rowText(initials)) + 1
		}
	default:
		a.stopLabelScroll()
		return
	}
	if scroll := a.labelScroll; scroll != nil && scroll.pane == a.pane &&
		scroll.index == index && scroll.row == row && scroll.width == width {
		return
	}
	a.stopLabelScroll()
	label := rowText(row.label)
	if row.id == "" || width < 1 || uniseg.StringWidth(label) <= width {
		return
	}
	scroll := &labelScroll{pane: a.pane, index: index, width: width, row: row, label: label}
	a.labelScroll = scroll
	a.scheduleLabelScroll(scroll, 700*time.Millisecond)
}

func (a *app) scheduleLabelScroll(scroll *labelScroll, delay time.Duration) {
	scroll.timer = time.AfterFunc(delay, func() {
		a.gui.UpdateContentOnlyBackground(func(*gocui.Gui) error {
			if a.labelScroll != scroll {
				return nil
			}
			view, err := a.gui.View(paneTitles[scroll.pane])
			if err != nil {
				return err
			}
			nextDelay := 140 * time.Millisecond
			if uniseg.StringWidth(scroll.label[scroll.offset:]) <= scroll.width {
				scroll.offset = 0
				nextDelay = 700 * time.Millisecond
			} else {
				_, rest, _, _ := uniseg.FirstGraphemeClusterInString(scroll.label[scroll.offset:], -1)
				scroll.offset = len(scroll.label) - len(rest)
				if uniseg.StringWidth(rest) <= scroll.width {
					nextDelay = 700 * time.Millisecond
				}
			}
			row := scroll.row
			row.label = scroll.label[scroll.offset:]
			view.OverwriteLines(scroll.index, listRow(scroll.pane, row))
			a.scheduleLabelScroll(scroll, nextDelay)
			return nil
		})
	})
}

func (a *app) stopLabelScroll() {
	if scroll := a.labelScroll; scroll != nil {
		scroll.timer.Stop()
		if scroll.offset != 0 {
			a.redrawRows[scroll.pane] = true
		}
		a.labelScroll = nil
	}
}

func (a *app) setFocus() error {
	focus := paneTitles[a.pane]
	switch {
	case a.submit != nil && a.promptInput:
		focus = promptView
	case a.submit != nil || len(a.menu) != 0:
		focus = dialogView
	case a.detailFocused:
		focus = detailView
	}
	_, err := a.gui.SetCurrentView(focus)
	return err
}

func (a *app) footer() string {
	if a.detailFocused {
		first := "j/k lines · Space/b pages · g/G start/end"
		if a.notice != "" {
			first = rowText(a.notice)
		}
		second := "/ search · n/N matches · | diff renderer"
		if isFilePane(a.pane) {
			second += " · y copy"
		}
		return first + "\n" + second + " · q/Esc back"
	}
	first := [...]string{
		"r refresh · f fetch · p pull · P push · U arc up",
		"Enter view · y copy · e hunks · Space stage · c commit · d delete · D reset",
		"Space checkout · n new · d delete · o PR · f refresh · ] remotes",
		"Enter commit files · 0 focus details",
		"space apply · g pop · d drop",
		"Enter view patch · y copy · Esc back to commits",
		"Space checkout · n new local branch · f fetch · [ local",
	}
	hint := "Tab · 1–5 panels · / search · ? help · q quit"
	if view, err := a.gui.View(paneTitles[a.pane]); err == nil && view.IsSearching() {
		hint = "/ search · n/N matches · Esc clear"
		if view.Footer == "No matches" {
			hint = "No matches · / search · Esc clear"
		}
	}
	if a.notice != "" {
		return rowText(a.notice) + "\n" + hint
	}
	return first[a.pane] + "\n" + hint
}

func (a *app) paneAt(slot int) int {
	if slot == commitsPane && a.commit.id != "" {
		return commitFilesPane
	}
	if slot == branchesPane && a.remoteBranches {
		return remoteBranchesPane
	}
	return slot
}

func (a *app) focus(slot int) {
	pane := a.paneAt(slot)
	a.focusRow(pane, a.selected[pane])
}

func (a *app) cyclePane(step int) {
	slot := a.pane
	if slot == commitFilesPane {
		slot = commitsPane
	} else if slot == remoteBranchesPane {
		slot = branchesPane
	}
	a.focus((slot + step + paneCount) % paneCount)
}

func (a *app) selectBranchTab(remote bool) {
	a.remoteBranches = remote
	a.focus(branchesPane)
}

func validBranchName(name string) bool {
	return name != "" && !strings.HasPrefix(name, "-") && strings.IndexFunc(name, func(r rune) bool { return r <= ' ' }) < 0
}

func (a *app) checkoutRemoteBranch(row entry, createNew bool) {
	suggested := row.id
	if _, name, ok := strings.Cut(row.id, "/"); ok {
		suggested = name
	}
	for _, local := range a.rows[branchesPane] {
		if local.id == suggested {
			if !createNew && local.upstream == row.id {
				a.operate("checkout", "--", local.id)
				return
			}
			suggested = ""
			break
		}
	}

	body := "Source: " + rowText(row.id)
	if suggested != "" {
		body += "\nEnter uses " + rowText(suggested) + " if the name is blank."
	}
	a.ask("Local branch name", body, true, func(name string) {
		if name == "" {
			name = suggested
		}
		if !validBranchName(name) {
			a.notice = "Enter a valid local branch name"
			return
		}
		a.operate("checkout", "-b", name, "--", row.id)
	})
}

func (a *app) focusRow(pane, index int) {
	if a.detailFocused {
		a.clearDetailSearch()
	}
	a.detailFocused = false
	if a.pane != pane || a.selected[pane] != index || a.detailTitle != previewTitles[pane] {
		a.pane = pane
		a.selected[pane] = index
		a.refreshPreview()
	}
}

func (a *app) move(delta int) {
	index := min(max(0, a.selected[a.pane]+delta), max(0, len(a.rows[a.pane])-1))
	if index != a.selected[a.pane] {
		a.focusRow(a.pane, index)
	}
}

func (a *app) focusDetail() error {
	a.detailFocused = true
	a.notice = ""
	return a.setFocus()
}

func (a *app) openFilePreview() error {
	if isFilePane(a.pane) && a.current().id != "" {
		return a.focusDetail()
	}
	return nil
}

func (a *app) clearDetailSearch() {
	if view, err := a.gui.View(detailView); err == nil {
		view.ClearSearch()
		view.Subtitle = ""
	}
}

func (a *app) openSearch(view *gocui.View) {
	pane := a.pane
	title := "Search"
	if view.Name() == detailView {
		title = "Search in preview"
	}
	a.ask(title, "", true, func(query string) {
		if view.Name() == detailView {
			a.clearDetailSearch()
		} else {
			a.clearListSearch(view)
			a.stopLabelScroll()
			a.renderList(pane, view)
		}
		if query != "" {
			view.Search(query, nil)
		}
	})
}

func (a *app) clearListSearch(view *gocui.View) {
	view.ClearSearch()
	view.Footer = ""
	view.SetOriginX(0)
}

func (a *app) leaveDetail() error {
	a.clearDetailSearch()
	a.detailFocused = false
	return a.setFocus()
}

func (a *app) bindDetailKeys() {
	bind := func(action func(*gocui.View), keys ...gocui.Key) {
		for _, key := range keys {
			a.bindShortcut(detailView, key, func(_ *gocui.Gui, view *gocui.View) error {
				action(view)
				return nil
			})
		}
	}
	runeKey, specialKey := gocui.NewKeyRune, gocui.NewKeyName
	scroll := func(lines int) { a.detailScroll = max(0, a.detailScroll+lines) }
	bind(func(*gocui.View) { scroll(1) }, runeKey('j'), specialKey(gocui.KeyArrowDown), specialKey(gocui.KeyEnter))
	bind(func(*gocui.View) { scroll(-1) }, runeKey('k'), specialKey(gocui.KeyArrowUp))
	bind(func(v *gocui.View) { scroll(max(1, v.InnerHeight()-1)) }, runeKey(' '), runeKey('f'), specialKey(gocui.KeyPgdn))
	bind(func(v *gocui.View) { scroll(-max(1, v.InnerHeight()-1)) }, runeKey('b'), specialKey(gocui.KeyPgup))
	bind(func(v *gocui.View) { scroll(max(1, v.InnerHeight()/2)) }, runeKey('d'))
	bind(func(v *gocui.View) { scroll(-max(1, v.InnerHeight()/2)) }, runeKey('u'))
	bind(func(*gocui.View) { a.detailScroll = 0 }, runeKey('g'), specialKey(gocui.KeyHome))
	bind(func(v *gocui.View) { a.detailScroll = max(0, v.ViewLinesHeight()-v.InnerHeight()) }, runeKey('G'), specialKey(gocui.KeyEnd))
	bind(func(v *gocui.View) { v.ScrollLeft(8) }, runeKey('H'), specialKey(gocui.KeyArrowLeft))
	bind(func(v *gocui.View) { v.ScrollRight(8) }, runeKey('L'), specialKey(gocui.KeyArrowRight))
	bind(a.openSearch, runeKey('/'))

	for _, key := range []gocui.Key{runeKey('q'), specialKey(gocui.KeyEsc), gocui.NewKeyStrMod("c", gocui.ModCtrl)} {
		a.bindShortcut(detailView, key, func(*gocui.Gui, *gocui.View) error { return a.leaveDetail() })
	}
	for pane := range paneCount {
		bind(func(*gocui.View) { a.focus(pane) }, runeKey(rune('1'+pane)))
	}
	bind(func(*gocui.View) { a.cyclePane(1) }, specialKey(gocui.KeyTab))
	bind(func(*gocui.View) { a.cyclePane(-1) }, specialKey(gocui.KeyBacktab))
	bind(func(*gocui.View) { a.help() }, runeKey('?'))
	bind(func(*gocui.View) { a.openCopyMenu() }, runeKey('y'))
	bind(func(*gocui.View) { a.toggleDelta() }, runeKey('|'))
}

func (a *app) bindMouse() {
	g := a.gui
	g.ShouldHandleMouseEvent = func(view *gocui.View, _ gocui.KeyName) bool {
		return (a.submit == nil && len(a.menu) == 0) || view.Name() == dialogView || view.Name() == promptView
	}
	bind := func(name string, key gocui.KeyName, handler func(*gocui.View, gocui.ViewMouseBindingOpts)) {
		g.SetViewClickBinding(&gocui.ViewMouseBinding{
			ViewName: name,
			Key:      key,
			Handler: func(opts gocui.ViewMouseBindingOpts) error {
				view, err := g.View(name)
				if err != nil {
					return err
				}
				handler(view, opts)
				return nil
			},
		})
	}
	for pane, name := range paneTitles {
		bind(name, gocui.MouseLeft, func(view *gocui.View, opts gocui.ViewMouseBindingOpts) {
			index := a.selected[pane]
			row := opts.Y - view.OriginY()
			column := opts.X - view.OriginX()
			if row >= 0 && row < view.InnerHeight() && column >= 0 && column < view.InnerWidth() &&
				opts.Y < len(a.rows[pane]) {
				index = opts.Y
				a.focusRow(pane, index)
				if pane == commitsPane && opts.IsDoubleClick {
					a.openCommitFiles()
				}
				return
			}
			a.focusRow(pane, index)
		})
		bind(name, gocui.MouseWheelUp, func(view *gocui.View, _ gocui.ViewMouseBindingOpts) {
			a.scrollList(pane, view, -3)
		})
		bind(name, gocui.MouseWheelDown, func(view *gocui.View, _ gocui.ViewMouseBindingOpts) {
			a.scrollList(pane, view, 3)
		})
	}
	bind(detailView, gocui.MouseLeft, func(*gocui.View, gocui.ViewMouseBindingOpts) {
		_ = a.focusDetail()
	})
	bind(detailView, gocui.MouseWheelUp, func(*gocui.View, gocui.ViewMouseBindingOpts) {
		a.detailScroll = max(0, a.detailScroll-3)
	})
	bind(detailView, gocui.MouseWheelDown, func(*gocui.View, gocui.ViewMouseBindingOpts) {
		a.detailScroll += 3
	})
	bind(detailView, gocui.MouseWheelLeft, func(view *gocui.View, _ gocui.ViewMouseBindingOpts) { view.ScrollLeft(8) })
	bind(detailView, gocui.MouseWheelRight, func(view *gocui.View, _ gocui.ViewMouseBindingOpts) { view.ScrollRight(8) })
	bind(dialogView, gocui.MouseWheelUp, func(view *gocui.View, _ gocui.ViewMouseBindingOpts) { view.ScrollUp(3) })
	bind(dialogView, gocui.MouseWheelDown, func(view *gocui.View, _ gocui.ViewMouseBindingOpts) { view.ScrollDown(3) })
}

func (a *app) scrollList(pane int, view *gocui.View, delta int) {
	height := view.InnerHeight()
	origin := max(0, min(view.OriginY()+delta, len(a.rows[pane])-height))
	view.SetOriginY(origin)
	index := max(origin, min(a.selected[pane], origin+height-1))
	if index != a.selected[pane] {
		a.selected[pane] = index
		if a.pane == pane && a.detailTitle == previewTitles[pane] {
			a.refreshPreview()
		}
	}
}

func (a *app) ask(title, body string, input bool, submit func(string)) {
	if a.busy {
		return
	}
	dialog, err := a.gui.View(dialogView)
	if err != nil {
		return
	}
	dialog.SetOriginY(0)
	if input {
		prompt, err := a.gui.View(promptView)
		if err != nil {
			return
		}
		prompt.ClearTextArea()
	}
	a.menu = nil
	a.promptTitle, a.promptBody = title, body
	a.promptInput, a.submit = input, submit
	_ = a.setFocus()
}

func (a *app) confirm(title, body string, args ...string) {
	a.ask(title, body, false, func(string) { a.operate(args...) })
}

func (a *app) openMenu(title string, items []menuItem) {
	dialog, err := a.gui.View(dialogView)
	if err != nil {
		return
	}
	a.menu, a.menuIndex, a.promptTitle = items, 0, title
	dialog.SetOriginY(0)
	_ = a.setFocus()
}

func (a *app) chooseMenuItem(index int) error {
	if index >= 0 && index < len(a.menu) {
		run := a.menu[index].run
		a.menu = nil
		run()
	}
	return a.setFocus()
}

func (a *app) openResetMenu() {
	a.openMenu("Reset files", []menuItem{
		{'x', "Discard all changes", func() {
			a.ask("Discard all changes?", "Deletes untracked files and directories.", false, func(string) {
				a.runCommands([]string{"reset", "--hard", "HEAD"}, []string{"clean", "-d"})
			})
		}},
		{'h', "Reset tracked files", func() {
			a.confirm("Reset tracked files?", "Discards staged and unstaged changes.", "reset", "--hard", "HEAD")
		}},
		{'c', "Delete untracked files", func() {
			a.confirm("Delete untracked files?", "Includes untracked directories.", "clean", "-d")
		}},
	})
}

func (a *app) openCopyMenu() {
	path := a.current().id
	if !isFilePane(a.pane) || path == "" {
		return
	}
	nativePath := filepath.FromSlash(path)
	a.openMenu("Copy to clipboard", []menuItem{
		{'n', "File name", func() { a.copyText(filepath.Base(nativePath)) }},
		{'p', "Relative path", func() { a.copyText(path) }},
		{'P', "Absolute path", func() { a.copyText(filepath.Join(a.repo.dir, nativePath)) }},
	})
}

func (a *app) copyText(text string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var command []string
	switch {
	case runtime.GOOS == "darwin":
		command = []string{"pbcopy"}
	case os.Getenv("WAYLAND_DISPLAY") != "":
		command = []string{"wl-copy"}
	case os.Getenv("DISPLAY") != "":
		command = []string{"xclip", "-selection", "clipboard"}
	}
	if len(command) != 0 {
		cmd := exec.CommandContext(ctx, command[0], command[1:]...)
		cmd.Stdin = strings.NewReader(text)
		if cmd.Run() == nil {
			a.notice = "Copied to clipboard"
			return
		}
	}
	gocui.Screen.SetClipboard([]byte(text))
	a.notice = "Sent to terminal clipboard"
}

func (a *app) bindKeys() {
	g := a.gui
	bind := func(key gocui.Key, handler func() error) {
		for _, view := range paneTitles {
			a.bindShortcut(view, key, func(*gocui.Gui, *gocui.View) error { return handler() })
		}
	}
	action := func(key rune, handler func()) {
		bind(gocui.NewKeyRune(key), func() error { handler(); return nil })
	}
	special := func(key gocui.KeyName, handler func()) {
		bind(gocui.NewKeyName(key), func() error { handler(); return nil })
	}
	quit := func() error {
		if a.busy {
			return nil
		}
		return gocui.ErrQuit
	}
	bind(gocui.NewKeyRune('q'), quit)
	bind(gocui.NewKeyStrMod("c", gocui.ModCtrl), quit)
	for _, key := range []gocui.Key{gocui.NewKeyRune('q'), gocui.NewKeyStrMod("c", gocui.ModCtrl)} {
		a.bindShortcut("small", key, func(*gocui.Gui, *gocui.View) error { return quit() })
	}

	for pane := range paneCount {
		action(rune('1'+pane), func() { a.focus(pane) })
	}
	for _, pane := range []int{branchesPane, remoteBranchesPane} {
		g.SetTabClickBinding(paneTitles[pane], func(tab int) error {
			a.selectBranchTab(tab == 1)
			return nil
		})
	}
	action('[', func() {
		if a.pane == remoteBranchesPane {
			a.selectBranchTab(false)
		}
	})
	action(']', func() {
		if a.pane == branchesPane {
			a.selectBranchTab(true)
		}
	})
	bind(gocui.NewKeyRune('0'), a.focusDetail)
	action('j', func() { a.move(1) })
	action('k', func() { a.move(-1) })
	special(gocui.KeyArrowDown, func() { a.move(1) })
	special(gocui.KeyArrowUp, func() { a.move(-1) })
	special(gocui.KeyTab, func() { a.cyclePane(1) })
	special(gocui.KeyBacktab, func() { a.cyclePane(-1) })
	special(gocui.KeyPgup, func() { _, h := g.Size(); a.detailScroll = max(0, a.detailScroll-h+4) })
	special(gocui.KeyPgdn, func() { _, h := g.Size(); a.detailScroll += max(1, h-4) })
	special(gocui.KeyEsc, func() {
		if view := g.CurrentView(); view != nil && view.IsSearching() {
			a.clearListSearch(view)
			return
		}
		switch a.pane {
		case commitFilesPane:
			a.closeCommitFiles()
		case remoteBranchesPane:
			a.selectBranchTab(false)
		default:
			a.detailFocused = false
			a.refreshPreview()
		}
	})
	action('/', func() {
		if view := g.CurrentView(); view != nil {
			a.openSearch(view)
		}
	})
	action('r', func() { a.operate() })
	action('|', a.toggleDelta)
	action('f', func() {
		if a.pane != remoteBranchesPane {
			a.confirm("Fetch and refresh branch status?", "Fetch remote refs and check visible local branches again.", "fetch")
			return
		}
		a.ask("Fetch remote branches", "Enter a branch name or a prefix such as users/login/.", true, func(name string) {
			name = strings.TrimPrefix(name, "arcadia/")
			if !validBranchName(name) {
				a.notice = "Enter a valid branch name or prefix"
				return
			}
			a.operate("fetch", "--", name)
		})
	})
	action('p', func() { a.confirm("Pull current branch?", "", "pull", "--ff-only") })
	action('P', func() { a.confirm("Push current branch?", "", "push") })
	action('U', func() { a.confirm("Update current PR from trunk?", "", "up") })
	action('H', func() {
		if view, err := g.View(detailView); err == nil {
			view.ScrollLeft(8)
		}
	})
	action('L', func() {
		if view, err := g.View(detailView); err == nil {
			view.ScrollRight(8)
		}
	})
	action('?', a.help)
	action('y', a.openCopyMenu)
	action('c', func() {
		if a.pane == filesPane && a.ready() {
			a.ask("Commit message", "", true, func(message string) {
				if strings.TrimSpace(message) != "" {
					a.operate("commit", "-m", message)
				}
			})
		}
	})
	action('s', func() {
		if a.pane == filesPane && a.ready() {
			a.ask("Stash message (optional)", "", true, func(message string) {
				a.operate("stash", "push", "-u", "-m", message)
			})
		}
	})
	action('n', func() {
		switch a.pane {
		case branchesPane:
			a.ask("New branch name", "", true, func(name string) {
				if validBranchName(name) {
					a.operate("checkout", "-b", name)
				} else {
					a.notice = "Enter a valid branch name"
				}
			})
		case remoteBranchesPane:
			if row := a.current(); a.ready() && row.id != "" {
				a.checkoutRemoteBranch(row, true)
			}
		}
	})
	action('o', func() {
		if a.pane == branchesPane {
			a.ask("Create PR", "Pushes commits from the current branch.", true, func(message string) {
				if strings.TrimSpace(message) == "" {
					a.notice = "Enter a PR message"
					return
				}
				a.operate("pr", "create", "-m", message)
			})
		}
	})
	action('g', func() {
		if row := a.current(); a.ready() && a.pane == stashPane && row.id != "" {
			a.confirm("Pop stash?", rowText(row.label), "stash", "pop", "--index", "--", row.id)
		}
	})
	action('d', func() {
		row := a.current()
		if row.id == "" || !a.ready() {
			return
		}
		switch a.pane {
		case filesPane:
			if row.untracked {
				a.confirm("Delete file?", rowText(row.id), "clean", "--", row.id)
			} else {
				a.confirm("Delete tracked file?", rowText(row.id)+"\n\nUpdates the index.", "rm", "-f", "--", row.id)
			}
		case branchesPane:
			a.confirm("Delete branch?", rowText(row.id), "branch", "-d", "--", row.id)
		case stashPane:
			a.confirm("Drop stash?", rowText(row.label), "stash", "drop", "--", row.id)
		}
	})
	action('D', func() {
		if a.pane == filesPane && a.ready() && len(a.rows[filesPane]) > 0 {
			a.openResetMenu()
		}
	})
	action(' ', func() {
		row := a.current()
		if row.id == "" || !a.ready() {
			return
		}
		switch a.pane {
		case filesPane:
			if row.changed != "" {
				a.operate("add", "--", row.id)
			} else if row.staged != "" {
				a.operate("reset", "HEAD", "--", row.id)
			}
		case branchesPane:
			a.operate("checkout", "--", row.id)
		case remoteBranchesPane:
			a.checkoutRemoteBranch(row, false)
		case stashPane:
			a.operate("stash", "apply", "--index", "--", row.id)
		}
	})
	action('a', func() {
		if a.pane == filesPane && a.ready() && len(a.rows[filesPane]) > 0 {
			a.confirm("Stage all changes?", "Includes untracked files.", "add", "-A")
		}
	})
	action('u', func() {
		if row := a.current(); a.ready() && a.pane == filesPane && row.staged != "" && !row.conflicted {
			a.operate("reset", "HEAD", "--", row.id)
		}
	})
	bind(gocui.NewKeyName(gocui.KeyEnter), func() error {
		if a.pane == commitsPane {
			a.openCommitFiles()
			return nil
		}
		return a.openFilePreview()
	})
	bind(gocui.NewKeyRune('e'), func() error {
		row := a.current()
		if a.ready() && a.pane == filesPane && row.changed != "" && !row.untracked && !row.conflicted {
			return a.stageHunks(row.id)
		}
		return nil
	})
	g.SetKeybinding(dialogView, gocui.NewKeyName(gocui.KeyEsc), func(*gocui.Gui, *gocui.View) error {
		a.submit = nil
		a.menu = nil
		return a.setFocus()
	})
	for _, key := range "xhcnpP" {
		a.bindShortcut(dialogView, gocui.NewKeyRune(key), func(*gocui.Gui, *gocui.View) error {
			for i, item := range a.menu {
				if item.key == key {
					return a.chooseMenuItem(i)
				}
			}
			return nil
		})
	}
	g.SetKeybinding(dialogView, gocui.NewKeyName(gocui.KeyArrowUp), func(*gocui.Gui, *gocui.View) error {
		if len(a.menu) == 0 {
			return gocui.ErrKeybindingNotHandled
		}
		a.menuIndex = max(0, a.menuIndex-1)
		return nil
	})
	g.SetKeybinding(dialogView, gocui.NewKeyName(gocui.KeyArrowDown), func(*gocui.Gui, *gocui.View) error {
		if len(a.menu) == 0 {
			return gocui.ErrKeybindingNotHandled
		}
		a.menuIndex = min(len(a.menu)-1, a.menuIndex+1)
		return nil
	})
	g.SetViewClickBinding(&gocui.ViewMouseBinding{
		ViewName: dialogView,
		Key:      gocui.MouseLeft,
		Handler: func(opts gocui.ViewMouseBindingOpts) error {
			// The first content row of a dialog is padding.
			if opts.X >= 0 && opts.Y >= 1 && opts.Y <= len(a.menu) {
				dialog, err := g.View(dialogView)
				if err != nil {
					return err
				}
				if opts.X < dialog.InnerWidth() {
					return a.chooseMenuItem(opts.Y - 1)
				}
			}
			return nil
		},
	})
	g.SetKeybinding(dialogView, gocui.NewKeyName(gocui.KeyEnter), func(g *gocui.Gui, _ *gocui.View) error {
		if len(a.menu) != 0 {
			return a.chooseMenuItem(a.menuIndex)
		}
		if submit := a.submit; submit != nil {
			text := ""
			if a.promptInput {
				text = g.CurrentView().TextArea.GetUnwrappedContent()
			}
			a.submit = nil
			submit(text)
		}
		return a.setFocus()
	})
	g.SetKeybinding(dialogView, gocui.NewKeyName(gocui.KeyPgup), func(_ *gocui.Gui, v *gocui.View) error {
		v.ScrollUp(v.InnerHeight())
		return nil
	})
	g.SetKeybinding(dialogView, gocui.NewKeyName(gocui.KeyPgdn), func(_ *gocui.Gui, v *gocui.View) error {
		v.ScrollDown(v.InnerHeight())
		return nil
	})
}

func (a *app) help() {
	a.stopPreview()
	a.clearDetailSearch()
	a.detailTitle, a.detailScroll = "Keys", 0
	a.detail = `Tab / Shift+Tab  Switch panels
1–5              Jump to a panel
j/k or ↑/↓       Select a row / scroll focused details
Mouse click      Select a panel, row, or menu item
Mouse wheel      Scroll the panel under the pointer
/, n, N          Search the current panel / next / previous match
0                Focus the preview
|                Switch between built-in diff colors and delta
PgUp / PgDn      Scroll details vertically
H / L            Scroll details horizontally
r                Refresh
q / Ctrl+C       Quit

Files
  Space          Stage unstaged changes or unstage indexed file
  Enter          Focus the selected file's preview
  y              Copy the file name or path
  e              Run arc add -p for the selected file
  a / u          Stage all / unstage selected file
  c              Commit the index
  d              Delete the selected file
  D              Reset menu (x all, h tracked, c untracked)
  s              Stash changes, including untracked files

Branches
  ] / [          Switch between remote and local branches
  Space          Check out selected branch
  n / d          Create / delete branch
  o              Create a PR from the current branch and push its commits

Remote branches
  Space          Check out the selected remote branch as a local branch
  n              Create and check out a new local tracking branch
  f              Fetch a branch or prefix into the list

Commits
  Enter          Browse files changed by the selected commit
  Click          Select a file and show its patch
  Enter          Focus the patch preview
  y              Copy the selected file name or path
  Esc            Return from the file list to commits

Preview
  j/k, ↑/↓       Scroll by line
  Space/f, b     Page down / up
  d / u          Half a page down / up
  g / G          Start / end
  /, n, N        Search / next / previous match
  y              Copy the selected file name or path
  q / Esc        Return to the list

Stash
  Space          Apply with index
  g / d          Pop with index / drop

Remote (from the lists)
  f              Confirm fetch and refresh branch status
  p              Pull (fast-forward only)
  P              Push current branch
  U              Update the current PR from trunk (arc up)`
}
