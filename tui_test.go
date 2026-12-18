package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rivo/uniseg"
	"github.com/stefanhaller/tcell/v3"

	"lazyarc/pkg/gocui"
)

func TestBranchesCheckVisibleRowsInOrder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Arc fixture uses a shell script")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	fakeArc := `#!/bin/sh
case "$1" in
branch) printf '%s\n' '[
  {"name":"older","local":true,"commit":{"id":"older","date":"2026-12-10T10:00:00Z"}},
  {"name":"newer","local":true,"commit":{"id":"newer","date":"2026-12-15T10:00:00Z"}},
  {"name":"current","local":true,"current":true,"commit":{"id":"current","date":"2026-12-01T10:00:00Z"}},
  {"name":"arcadia/trunk","commit":{"id":"remote"}}
]';;
merge-base)
  printf '%s\n' "$4" >> order
  while [ ! -f "allow-$4" ]; do sleep 0.02; done
  printf '%s\n' '{"ahead":1}';;
fetch) printf '%s\n' 'fetch' >> order;;
*) exit 1;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "arc"), []byte(fakeArc), 0700); err != nil {
		t.Fatal(err)
	}
	gui, err := gocui.NewGui(gocui.NewGuiOpts{Headless: true, PlayRecording: true, Width: 80, Height: 22})
	if err != nil {
		t.Fatal(err)
	}
	defer gui.Close()
	a := &app{gui: gui, repo: repository{dir: dir}, pane: branchesPane}
	defer a.stopReads()
	a.loading[branchesPane] = true
	a.configure()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a.loadPane(ctx, branchesPane, false)

	wantOrder := []string{"current", "newer", "older"}
	deadline := time.AfterFunc(5*time.Second, func() {
		gui.Update(func(*gocui.Gui) error { return errors.New("branch checks did not finish in order") })
	})
	defer deadline.Stop()
	go func() {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		next := 0
		firstFrame := ""
		var idleSince time.Time
		scrolled := false
		hidActiveRow := false
		showedActiveRowAgain := false
		reloaded := false
		fetchStage := 0
		for {
			select {
			case <-gui.LoopExited():
				return
			case <-ticker.C:
				gui.UpdateContentOnlyBackground(func(*gocui.Gui) error {
					rows := a.rows[branchesPane]
					if a.loading[branchesPane] || len(rows) != len(wantOrder) {
						return nil
					}
					order, err := os.ReadFile(filepath.Join(dir, "order"))
					if errors.Is(err, os.ErrNotExist) {
						return nil
					}
					if err != nil {
						return err
					}
					started := strings.Fields(string(order))
					if next == len(wantOrder) && reloaded {
						switch fetchStage {
						case 0:
							if !slices.Equal(started, wantOrder) || a.checkingBranch || !rows[0].ahead || !rows[1].ahead || !rows[2].ahead {
								return fmt.Errorf("reload lost cached status: checks = %v, rows = %+v", started, rows)
							}
							fetchStage++
							gui.ReplayKeyEvent(gocui.NewTcellKeyEventWrapper(tcell.NewEventKey(tcell.KeyRune, "а", tcell.ModNone)))
						case 1:
							if a.busy || !slices.Equal(started, wantOrder) {
								return errors.New("fetch started before confirmation")
							}
							if a.submit != nil && !a.promptInput {
								fetchStage++
								gui.ReplayKeyEvent(gocui.NewTcellKeyEventWrapper(tcell.NewEventKey(tcell.KeyEnter, "", tcell.ModNone)))
							}
						case 2:
							if len(started) == len(wantOrder) || a.busy || a.checkingBranch || !rows[2].ahead {
								return nil
							}
							want := []string{"current", "newer", "older", "fetch", "newer", "older"}
							if !slices.Equal(started, want) {
								return fmt.Errorf("checks after confirmed fetch = %v, want %v", started, want)
							}
							return gocui.ErrQuit
						}
						return nil
					}
					if next > 0 && !rows[next-1].ahead {
						return nil
					}
					if next == len(wantOrder) {
						reloaded = true
						a.loading[branchesPane] = true
						a.loadPane(ctx, branchesPane, false)
						return nil
					}
					view, err := gui.View(paneTitles[branchesPane])
					if err != nil {
						return err
					}
					if next == 2 && !scrolled {
						if len(started) != next || a.checkingBranch {
							return fmt.Errorf("started a check below the viewport: %v", started)
						}
						if idleSince.IsZero() {
							idleSince = time.Now()
						}
						if time.Since(idleSince) >= 2*branchSpinnerInterval {
							scrolled = true
							gui.UpdateBackground(func(*gocui.Gui) error {
								a.scrollList(branchesPane, view, 1)
								return nil
							})
						}
						return nil
					}
					if len(started) <= next {
						return nil
					}
					if next == 2 && !hidActiveRow {
						hidActiveRow = true
						gui.UpdateBackground(func(*gocui.Gui) error {
							a.scrollList(branchesPane, view, -1)
							return nil
						})
						return nil
					}
					if hidActiveRow && !showedActiveRowAgain {
						if view.OriginY() != 0 {
							return nil
						}
						if !a.checkingBranch {
							return errors.New("scrolling canceled the in-flight comparison")
						}
						showedActiveRowAgain = true
						gui.UpdateBackground(func(*gocui.Gui) error {
							a.scrollList(branchesPane, view, 1)
							return nil
						})
						return nil
					}
					name := wantOrder[next]
					if len(started) != next+1 || started[next] != name || rows[next].id != name || rows[next].ahead {
						return fmt.Errorf("check %d: order = %v, row = %+v, want pending %s", next, started, rows[next], name)
					}
					_, top, right, _ := view.Dimensions()
					age := branchAge(time.Now(), rows[next].commitDate)
					frame, _, _ := gocui.Screen.Get(right-len(age)-2, top+1+next-view.OriginY())
					if !slices.Contains(branchSpinnerFrames[:], frame) {
						return nil
					}
					if next == 0 {
						pending, _, _ := gocui.Screen.Get(right-len(branchAge(time.Now(), rows[1].commitDate))-2, top+2)
						if !slices.Contains(branchSpinnerFrames[:], pending) {
							return fmt.Errorf("visible row waiting for its turn displays %q", pending)
						}
						if firstFrame == "" {
							firstFrame = frame
						}
						if frame == firstFrame {
							return nil
						}
					}
					next++
					return os.WriteFile(filepath.Join(dir, "allow-"+name), nil, 0600)
				})
			}
		}
	}()
	if err := gui.MainLoop(); !errors.Is(err, gocui.ErrQuit) {
		t.Fatal(err)
	}
}

func TestWatchFilesRefreshesAnInactivePanel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Arc fixture uses a shell script")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	fakeArc := `#!/bin/sh
test "$*" = "status --json -uall" || exit 1
printf '%s\n' '{"status":{"untracked":[{"path":"a.txt","status":"untracked"}],"changed":[{"path":"b.txt","status":"modified"}]}}'
`
	if err := os.WriteFile(filepath.Join(dir, "arc"), []byte(fakeArc), 0700); err != nil {
		t.Fatal(err)
	}

	gui, err := gocui.NewGui(gocui.NewGuiOpts{Headless: true, Width: 80, Height: 24})
	if err != nil {
		t.Fatal(err)
	}
	defer gui.Close()
	a := &app{gui: gui, repo: repository{dir: dir}, pane: branchesPane}
	a.rows[filesPane] = []entry{{id: "b.txt", label: "b.txt", changed: "M"}, {id: "gone.txt"}}
	a.configure()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go a.watchFiles(ctx)

	timeout := time.AfterFunc(5*time.Second, func() {
		gui.Update(func(*gocui.Gui) error { return errors.New("files did not refresh") })
	})
	defer timeout.Stop()
	go func() {
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				gui.UpdateContentOnlyBackground(func(*gocui.Gui) error {
					rows := a.rows[filesPane]
					if len(rows) == 2 && rows[0].id == "a.txt" && rows[1].id == "b.txt" {
						return gocui.ErrQuit
					}
					return nil
				})
			}
		}
	}()
	if err := gui.MainLoop(); !errors.Is(err, gocui.ErrQuit) {
		t.Fatal(err)
	}
	if a.selected[filesPane] != 1 || a.pane != branchesPane {
		t.Fatal("refresh changed the selected file or the active panel")
	}
}

func TestSelectedLabelsScrollWithoutMovingOtherRows(t *testing.T) {
	const longLabel = "е\u0301/long/directory/with/a/long/name"
	tests := []struct {
		pane   int
		row    entry
		prefix string
	}{
		{filesPane, entry{id: "file", label: longLabel, changed: "M"}, " M "},
		{commitFilesPane, entry{id: "file", label: longLabel, changed: "A"}, "A "},
		{branchesPane, entry{id: "branch", label: longLabel, current: true}, "* "},
		{remoteBranchesPane, entry{id: "branch", label: longLabel}, ""},
		{commitsPane, entry{id: "0123456789", label: "е\u0301short subject", author: "李 明"}, "01234567 李明 "},
	}
	for _, tt := range tests {
		t.Run(paneTitles[tt.pane], func(t *testing.T) {
			testLabelScroll(t, tt.pane, tt.row, tt.prefix)
		})
	}
}

func testLabelScroll(t *testing.T, pane int, row entry, prefix string) {
	t.Helper()
	gui, err := gocui.NewGui(gocui.NewGuiOpts{Headless: true, Width: 80, Height: 24})
	if err != nil {
		t.Fatal(err)
	}
	defer gui.Close()
	a := &app{gui: gui, pane: pane, remoteBranches: pane == remoteBranchesPane}
	defer a.stopLabelScroll()
	if pane == commitFilesPane {
		a.commit = entry{id: "commit"}
	}
	a.rows[pane] = []entry{row, {id: "other", label: "other"}}
	a.redrawRows[pane] = true
	a.configure()
	if err := a.layout(gui); err != nil {
		t.Fatal(err)
	}
	view, _ := gui.View(paneTitles[pane])
	other := view.BufferLines()[1]
	const firstGrapheme = "е\u0301"
	shifted := prefix + strings.TrimPrefix(row.label, firstGrapheme)
	if a.labelScroll == nil {
		t.Fatal("expected long label to scroll")
	}
	a.labelScroll.timer.Stop()
	a.scheduleLabelScroll(a.labelScroll, 0)
	gui.Update(func(*gocui.Gui) error {
		// Check after the timer's event, including the first grapheme's accent.
		deadline := time.AfterFunc(5*time.Second, func() {
			gui.Update(func(*gocui.Gui) error { return errors.New("label did not scroll") })
		})
		go func() {
			ticker := time.NewTicker(5 * time.Millisecond)
			defer ticker.Stop()
			defer deadline.Stop()
			for {
				select {
				case <-gui.LoopExited():
					return
				case <-ticker.C:
					gui.UpdateContentOnlyBackground(func(*gocui.Gui) error {
						if a.labelScroll.offset == 0 {
							return nil
						}
						rows := view.BufferLines()
						if rows[0] != shifted || rows[1] != other {
							return fmt.Errorf("after one scroll step got %q; want %q and %q", rows, shifted, other)
						}
						if err := a.focusDetail(); err != nil {
							return err
						}
						if err := a.layout(gui); err != nil {
							return err
						}
						if a.labelScroll != nil || view.BufferLines()[0] != prefix+row.label {
							return errors.New("leaving the list should restore the complete label")
						}
						return gocui.ErrQuit
					})
				}
			}
		}()
		return nil
	})
	if err := gui.MainLoop(); !errors.Is(err, gocui.ErrQuit) {
		t.Fatal(err)
	}
}

func TestHelpAndQuitKeys(t *testing.T) {
	gui, err := gocui.NewGui(gocui.NewGuiOpts{Headless: true, PlayRecording: true, Width: 80, Height: 24})
	if err != nil {
		t.Fatal(err)
	}
	defer gui.Close()

	a := &app{gui: gui, pane: filesPane}
	a.configure()
	if err := a.layout(gui); err != nil {
		t.Fatal(err)
	}

	timeout := time.AfterFunc(5*time.Second, func() {
		gui.Update(func(*gocui.Gui) error { return errors.New("keyboard test timed out") })
	})
	defer timeout.Stop()
	go func() {
		for _, key := range []string{",", "й"} {
			event := gocui.NewTcellKeyEventWrapper(tcell.NewEventKey(tcell.KeyRune, key, tcell.ModNone))
			gui.WaitUntilDone(gui.ReplayKeyEvent(event))
		}
	}()

	if err := gui.MainLoop(); !errors.Is(err, gocui.ErrQuit) {
		t.Fatalf("quit returned %v", err)
	}
	if a.detailTitle != "Keys" {
		t.Fatalf("help title = %q", a.detailTitle)
	}
}

func TestBrowseCommitFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Arc fixture uses a shell script")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	fakeArc := `#!/bin/sh
case "$1" in
  show)
    test "$5" = "current" || exit 1
    ;;
  diff)
    test "$4" = "parent" && test "$5" = "current" || exit 1
    if [ "$2" = "--name-status" ]; then
      test "$#" -eq 5 || exit 1
      printf '%s\n' '[{"names":[{"path":"added.txt","status":"new file"},{"path":"deleted file.txt","status":"deleted"}]}]'
    else
      test "$#" -eq 7 && test "$6" = "--" || exit 1
      printf 'diff --git a/%s b/%s\n@@ -1 +1 @@\n-file patch\n' "$7" "$7"
    fi
    ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "arc"), []byte(fakeArc), 0700); err != nil {
		t.Fatal(err)
	}

	gui, err := gocui.NewGui(gocui.NewGuiOpts{Headless: true, PlayRecording: true, Width: 80, Height: 24})
	if err != nil {
		t.Fatal(err)
	}
	defer gui.Close()
	a := &app{gui: gui, repo: repository{dir: dir}, pane: commitsPane}
	a.rows[commitsPane] = []entry{{id: "other"}, {id: "current", parent: "parent"}}
	a.selected[commitsPane] = 1
	a.configure()
	if err := a.layout(gui); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	defer a.stopReads()
	timeout := context.AfterFunc(ctx, func() {
		gui.Update(func(*gocui.Gui) error { return errors.New("commit files did not open") })
	})
	defer timeout()
	go func() {
		send := func(key tcell.Key, text string) {
			event := gocui.NewTcellKeyEventWrapper(tcell.NewEventKey(key, text, tcell.ModNone))
			gui.WaitUntilDone(gui.ReplayKeyEvent(event))
		}
		waitForPatch := func(path string) bool {
			ticker := time.NewTicker(20 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return false
				case <-ticker.C:
					ready := make(chan bool, 1)
					gui.UpdateContentOnlyBackground(func(*gocui.Gui) error {
						ready <- a.pane == commitFilesPane && a.current().id == path &&
							strings.Contains(a.detail, "diff --git a/"+path+" b/"+path)
						return nil
					})
					select {
					case <-ctx.Done():
						return false
					case ok := <-ready:
						if ok {
							return true
						}
					}
				}
			}
		}
		send(tcell.KeyEnter, "")
		if !waitForPatch("added.txt") {
			return
		}
		send(tcell.KeyDown, "")
		if !waitForPatch("deleted file.txt") {
			return
		}
		checkFocus := func(want string) bool {
			focused := make(chan bool, 1)
			gui.Update(func(*gocui.Gui) error {
				got := gui.CurrentView().Name()
				ok := got == want && a.detailFocused == (want == detailView)
				focused <- ok
				if !ok {
					return fmt.Errorf("focused view = %q, want %q (detailFocused = %v)", got, want, a.detailFocused)
				}
				return nil
			})
			return <-focused
		}
		send(tcell.KeyEnter, "")
		if !checkFocus(detailView) {
			return
		}
		coords := make(chan [2]int, 1)
		gui.Update(func(*gocui.Gui) error {
			files, err := gui.View(paneTitles[commitFilesPane])
			if err != nil {
				close(coords)
				return err
			}
			x, y, _, _ := files.Dimensions()
			coords <- [2]int{x + 1, y + 1}
			return nil
		})
		pos, ok := <-coords
		if !ok {
			return
		}
		for _, button := range []tcell.ButtonMask{tcell.Button1, tcell.ButtonNone} {
			ev := tcell.NewEventMouse(pos[0], pos[1], button, tcell.ModNone)
			gui.ReplayMouseEvent(gocui.NewTcellMouseEventWrapper(ev))
			gui.WaitUntilIdle()
		}
		if !waitForPatch("added.txt") || !checkFocus(paneTitles[commitFilesPane]) {
			return
		}
		send(tcell.KeyEsc, "")
		send(tcell.KeyRune, "q")
	}()
	if err := gui.MainLoop(); !errors.Is(err, gocui.ErrQuit) {
		t.Fatal(err)
	}
	if a.pane != commitsPane || a.selected[commitsPane] != 1 || a.commit.id != "" {
		t.Fatal("Esc should return to the same commit")
	}
}

func TestSearchInLists(t *testing.T) {
	for pane, title := range paneTitles {
		t.Run(title, func(t *testing.T) {
			gui, err := gocui.NewGui(gocui.NewGuiOpts{Headless: true, PlayRecording: true, Width: 80, Height: 24})
			if err != nil {
				t.Fatal(err)
			}
			defer gui.Close()
			a := &app{gui: gui, pane: pane, remoteBranches: pane == remoteBranchesPane}
			defer a.stopLabelScroll()
			if pane == commitFilesPane {
				a.commit = entry{id: "commit"}
			}
			a.loading[pane] = true
			a.rows[pane] = []entry{
				{id: "first", label: "first"},
				{id: "second", label: strings.Repeat("directory/", 6) + "Снег"},
				{id: "third", label: "Снег"},
			}
			a.redrawRows[pane] = true
			a.configure()
			if err := a.layout(gui); err != nil {
				t.Fatal(err)
			}

			timeout := time.AfterFunc(5*time.Second, func() {
				gui.Update(func(*gocui.Gui) error { return errors.New("list search test timed out") })
			})
			defer timeout.Stop()
			go func() {
				send := func(key tcell.Key, text string) {
					event := tcell.NewEventKey(key, text, tcell.ModNone)
					gui.WaitUntilDone(gui.ReplayKeyEvent(gocui.NewTcellKeyEventWrapper(event)))
				}
				check := func(row int, status string, searching bool) bool {
					done := make(chan bool, 1)
					gui.Update(func(*gocui.Gui) error {
						view := gui.CurrentView()
						wantScroll := searching && row == 1
						ok := a.pane == pane && view.Name() == title && a.selected[pane] == row &&
							view.IsSearching() == searching && view.Footer == status &&
							(view.OriginX() > 0) == wantScroll
						done <- ok
						if !ok {
							return fmt.Errorf("current view %q, row %d, search status %q, horizontal origin %d",
								view.Name(), a.selected[pane], view.Footer, view.OriginX())
						}
						return nil
					})
					return <-done
				}
				send(tcell.KeyRune, ".")
				shifted := tcell.NewEventKeyEx(tcell.KeyRune, "С", tcell.ModShift, true, tcell.KeyC, 1)
				gui.WaitUntilDone(gui.ReplayKeyEvent(gocui.NewTcellKeyEventWrapper(shifted)))
				for _, ch := range "нег" {
					send(tcell.KeyRune, string(ch))
				}
				send(tcell.KeyEnter, "")
				if !check(1, "1/2", true) {
					return
				}
				send(tcell.KeyRune, "т")
				if !check(2, "2/2", true) {
					return
				}
				previous := tcell.NewEventKeyEx(tcell.KeyRune, "т", tcell.ModShift, true, tcell.KeyN, 1)
				gui.WaitUntilDone(gui.ReplayKeyEvent(gocui.NewTcellKeyEventWrapper(previous)))
				if !check(1, "1/2", true) {
					return
				}
				send(tcell.KeyEsc, "")
				if !check(1, "", false) {
					return
				}
				send(tcell.KeyRune, "q")
			}()
			if err := gui.MainLoop(); !errors.Is(err, gocui.ErrQuit) {
				t.Fatal(err)
			}
		})
	}
}

func TestDetailPager(t *testing.T) {
	gui, err := gocui.NewGui(gocui.NewGuiOpts{Headless: true, PlayRecording: true, Width: 80, Height: 24})
	if err != nil {
		t.Fatal(err)
	}
	defer gui.Close()
	a := &app{gui: gui, pane: filesPane}
	a.rows[filesPane] = []entry{{id: "working.txt", changed: "M"}}
	a.detail = strings.Repeat("line\n", 25) + "needle\n" + strings.Repeat("line\n", 25) +
		"needle\n" + strings.Repeat("line\n", 25)
	a.configure()
	if err := a.layout(gui); err != nil {
		t.Fatal(err)
	}
	view, _ := gui.View(detailView)

	timeout := time.AfterFunc(5*time.Second, func() {
		gui.Update(func(*gocui.Gui) error { return errors.New("preview test timed out") })
	})
	defer timeout.Stop()
	go func() {
		send := func(key tcell.Key, text string) {
			ev := gocui.NewTcellKeyEventWrapper(tcell.NewEventKey(key, text, tcell.ModNone))
			gui.WaitUntilDone(gui.ReplayKeyEvent(ev))
		}
		check := func(message string, ok func() bool) bool {
			result := make(chan bool, 1)
			gui.Update(func(*gocui.Gui) error {
				passed := ok()
				result <- passed
				if !passed {
					return errors.New(message)
				}
				return nil
			})
			return <-result
		}
		send(tcell.KeyEnter, "")
		if !check("Enter in Files should focus the preview", func() bool {
			return a.detailFocused && gui.CurrentView().Name() == detailView
		}) {
			return
		}
		send(tcell.KeyRune, " ")
		if !check("Space should page down in the preview", func() bool { return a.detailScroll == view.InnerHeight()-1 }) {
			return
		}
		send(tcell.KeyRune, "G")
		if !check("G should show the last page", func() bool { return view.OriginY() == view.ViewLinesHeight()-view.InnerHeight() }) {
			return
		}
		send(tcell.KeyRune, "g")
		if !check("g should return to the start", func() bool { return view.OriginY() == 0 }) {
			return
		}
		send(tcell.KeyRune, "/")
		for _, ch := range "needle" {
			send(tcell.KeyRune, string(ch))
		}
		send(tcell.KeyEnter, "")
		if !check("/ should show the first match", func() bool { return view.Subtitle == "1/2" && a.detailScroll > 0 }) {
			return
		}
		send(tcell.KeyRune, "n")
		if !check("n should show the second match", func() bool { return view.Subtitle == "2/2" }) {
			return
		}
		send(tcell.KeyRune, "N")
		if !check("N should return to the first match", func() bool { return view.Subtitle == "1/2" }) {
			return
		}
		send(tcell.KeyRune, "q")
		if !check("q should return to the list and clear search", func() bool {
			return !a.detailFocused && !view.IsSearching() && gui.CurrentView().Name() == paneTitles[filesPane]
		}) {
			return
		}
		send(tcell.KeyRune, "q")
	}()

	if err := gui.MainLoop(); !errors.Is(err, gocui.ErrQuit) {
		t.Fatal(err)
	}
}

func TestMouseNavigationAndDialogs(t *testing.T) {
	gui, err := gocui.NewGui(gocui.NewGuiOpts{Headless: true, PlayRecording: true, Width: 80, Height: 24})
	if err != nil {
		t.Fatal(err)
	}
	defer gui.Close()

	a := &app{gui: gui, pane: filesPane}
	a.loading[filesPane], a.loading[branchesPane] = true, true
	a.rows[filesPane] = []entry{{id: "a"}, {id: "b"}, {id: "c"}, {id: "d"}, {id: "e"}, {id: "f"}, {id: "g"}}
	a.rows[branchesPane] = []entry{{id: "trunk"}, {id: "topic"}}
	a.configure()
	if err := a.layout(gui); err != nil {
		t.Fatal(err)
	}
	files, _ := gui.View(paneTitles[filesPane])
	branches, _ := gui.View(paneTitles[branchesPane])
	detail, _ := gui.View(detailView)
	dialog, _ := gui.View(dialogView)
	prompt, _ := gui.View(promptView)
	fileX, fileY, _, _ := files.Dimensions()
	branchX, branchY, _, _ := branches.Dimensions()
	detailX, detailY, _, _ := detail.Dimensions()

	timeout := time.AfterFunc(5*time.Second, func() {
		gui.Update(func(*gocui.Gui) error { return errors.New("mouse test timed out") })
	})
	defer timeout.Stop()
	go func() {
		mouse := func(x, y int, button tcell.ButtonMask) {
			event := gocui.NewTcellMouseEventWrapper(tcell.NewEventMouse(x, y, button, tcell.ModNone))
			gui.ReplayMouseEvent(event)
			gui.WaitUntilIdle()
		}
		click := func(x, y int) {
			mouse(x, y, tcell.Button1)
			mouse(x, y, tcell.ButtonNone)
		}
		check := func(f func() error) bool {
			done := make(chan bool, 1)
			gui.Update(func(*gocui.Gui) error {
				err := f()
				done <- err == nil
				return err
			})
			return <-done
		}

		click(branchX+2, branchY+2)
		mouse(fileX+2, fileY+1, tcell.WheelDown)
		if !check(func() error {
			if a.pane != branchesPane || a.selected[branchesPane] != 1 || files.OriginY() != 3 {
				return errors.New("click should select the second branch and wheel should scroll Files without taking focus")
			}
			return nil
		}) {
			return
		}
		click(fileX+2, fileY+2)
		if !check(func() error {
			if a.pane != filesPane || a.selected[filesPane] != 4 || a.detailFocused || gui.CurrentView() != files {
				return errors.New("click should select the correct file and focus the Files list")
			}
			a.detail = strings.Repeat("a preview line\n", 30)
			return a.layout(gui)
		}) {
			return
		}
		click(detailX+2, detailY+2)
		mouse(detailX+2, detailY+2, tcell.WheelDown)
		if !check(func() error {
			if !a.detailFocused || a.detailScroll != 3 {
				return errors.New("click and wheel should focus and scroll the preview")
			}
			return nil
		}) {
			return
		}
		click(fileX+2, fileY+2)
		var dialogX, dialogY int
		if !check(func() error {
			if a.detailFocused || gui.CurrentView() != files || a.selected[filesPane] != 4 {
				return errors.New("clicking the selected file should return focus from the preview to Files")
			}
			a.openResetMenu()
			err := a.layout(gui)
			dialogX, dialogY, _, _ = dialog.Dimensions()
			return err
		}) {
			return
		}
		click(branchX+2, branchY+1)
		click(dialogX+2, dialogY+2)
		var inputX, inputY int
		if !check(func() error {
			if a.pane != filesPane || len(a.menu) != 0 || a.submit == nil || a.busy || a.promptTitle != "Discard all changes?" {
				return errors.New("the dialog should block clicks behind it and open confirmation when an option is clicked")
			}
			a.ask("Commit message", "", true, func(string) {})
			err := a.layout(gui)
			inputX, inputY, _, _ = prompt.Dimensions()
			return err
		}) {
			return
		}
		click(inputX+2, inputY+1)
		gui.Update(func(*gocui.Gui) error {
			if gui.CurrentView() != prompt || prompt.TextArea.GetUnwrappedContent() != "" {
				return errors.New("clicking an empty field should keep it focused")
			}
			return gocui.ErrQuit
		})
	}()
	if err := gui.MainLoop(); !errors.Is(err, gocui.ErrQuit) {
		t.Fatal(err)
	}
}

func TestDiffPreviewColors(t *testing.T) {
	input := "Unstaged\n\ndiff --git a/file b/file\n--- a/file\n+++ b/file\n@@ -1 +1 @@\n-old\n+++new\n\nStaged\n"
	want := "Unstaged\n\n\x1b[1mdiff --git a/file b/file\x1b[0m\n--- a/file\n+++ b/file\n" +
		"\x1b[36m@@ -1 +1 @@\x1b[0m\n\x1b[31m-old\x1b[0m\n\x1b[32m+++new\x1b[0m\n\nStaged\n"
	if got := previewText(input, true); got != want {
		t.Fatalf("colored diff = %q, want %q", got, want)
	}
	if got := previewText(input, false); got != input {
		t.Fatalf("plain preview = %q, want %q", got, input)
	}
	if got := previewText("\x1b[2J", true); got != "�[2J" {
		t.Fatalf("escaped input = %q", got)
	}
}

func TestToggleDeltaForFilePreview(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Arc and delta fixtures use shell scripts")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	fakeArc := `#!/bin/sh
test "$1" = diff || exit 1
printf '%s\n' 'diff --git a/test.go b/test.go' '@@ -1 +1 @@' '-old' '+new'
`
	fakeDelta := `#!/bin/sh
test "$*" = '--paging=never --true-color=always --width=52' || exit 1
input=$(cat)
case "$input" in
  *Unstaged*Staged*+new*) printf '\033[38;2;1;2;3mDelta diff\033[0m\n%s\n' "$input";;
  *) exit 1;;
esac
`
	for name, script := range map[string]string{"arc": fakeArc, "delta": fakeDelta} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	gui, err := gocui.NewGui(gocui.NewGuiOpts{Headless: true, PlayRecording: true, Width: 80, Height: 24, OutputMode: gocui.OutputTrue})
	if err != nil {
		t.Fatal(err)
	}
	defer gui.Close()
	a := &app{
		gui: gui, repo: repository{dir: dir}, pane: filesPane, detailTitle: previewTitles[filesPane],
		diffRendererFile: filepath.Join(dir, "config", "diff-renderer"),
	}
	defer a.stopReads()
	a.rows[filesPane] = []entry{{id: "test.go", label: "test.go", changed: "M", staged: "M"}}
	a.configure()
	if err := a.layout(gui); err != nil {
		t.Fatal(err)
	}

	timeout := time.AfterFunc(5*time.Second, func() {
		gui.Update(func(*gocui.Gui) error {
			return fmt.Errorf("diff renderer did not switch: delta = %q, preview = %q", a.deltaPath, a.detail)
		})
	})
	defer timeout.Stop()
	go func() {
		send := func(key tcell.Key, text string) {
			gui.WaitUntilDone(gui.ReplayKeyEvent(gocui.NewTcellKeyEventWrapper(tcell.NewEventKey(key, text, tcell.ModNone))))
		}
		send(tcell.KeyRune, "Ё")
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		switchingBack := false
		for {
			select {
			case <-gui.LoopExited():
				return
			case <-ticker.C:
				gui.UpdateContentOnlyBackground(func(*gocui.Gui) error {
					if switchingBack {
						if a.deltaPath == "" && strings.HasPrefix(a.detail, "Unstaged\n\n\x1b[1m") {
							restarted := &app{diffRendererFile: a.diffRendererFile}
							restarted.restoreDiffRenderer()
							if restarted.preferDelta || restarted.deltaPath != "" || restarted.notice != "" {
								return errors.New("a new session did not restore the built-in renderer")
							}
							return gocui.ErrQuit
						}
						return nil
					}
					if !strings.HasPrefix(a.detail, "\x1b[38;2;1;2;3mDelta diff") {
						return nil
					}
					view, err := gui.View(detailView)
					if err != nil {
						return err
					}
					x, y, _, _ := view.Dimensions()
					text, style, _ := gocui.Screen.Get(x+1, y+1)
					if text != "D" {
						return nil
					}
					if style.GetForeground() != tcell.NewRGBColor(1, 2, 3) {
						return fmt.Errorf("delta color = %v, want RGB(1,2,3)", style.GetForeground())
					}
					restarted := &app{diffRendererFile: a.diffRendererFile}
					restarted.restoreDiffRenderer()
					if !restarted.preferDelta || restarted.deltaPath != a.deltaPath {
						return errors.New("a new session did not restore delta")
					}
					switchingBack = true
					go func() {
						send(tcell.KeyEnter, "")
						send(tcell.KeyRune, "\\")
					}()
					return nil
				})
			}
		}
	}()
	if err := gui.MainLoop(); !errors.Is(err, gocui.ErrQuit) {
		t.Fatal(err)
	}
}

func TestBranchGraphPreview(t *testing.T) {
	first := "26a57cbcc43cb2c6a09b8f088760484fcea248b9"
	second := "426bf956ad693a7ebd1595662b5854b98a44f1bf"
	input := "*   " + first + " (HEAD -> topic) Merge\n" +
		"|\\  \n" +
		"| * " + second + " Follow up on " + first + "\n" +
		"|/  \n" +
		"note: \x1b[2J"
	want := styled("*", cyanSGR) + "   " + styled("26a57cbc", yellowSGR) + " (HEAD -> topic) Merge\n" +
		styled("|", cyanSGR) + styled("\\", magentaSGR) + "  \n" +
		styled("|", cyanSGR) + " " + styled("*", magentaSGR) + " " + styled("426bf956", yellowSGR) + " Follow up on " + first + "\n" +
		styled("|", cyanSGR) + styled("/", magentaSGR) + "  \n" +
		"note: �[2J"
	if got := branchGraphPreview(input); got != want {
		t.Fatalf("branch graph = %q, want %q", got, want)
	}
}

func TestResetMenuCanBeCancelledFromConfirmation(t *testing.T) {
	gui, err := gocui.NewGui(gocui.NewGuiOpts{Headless: true, PlayRecording: true, Width: 80, Height: 24})
	if err != nil {
		t.Fatal(err)
	}
	defer gui.Close()

	a := &app{gui: gui, pane: filesPane}
	a.rows[filesPane] = []entry{{id: "changed.txt", changed: "M"}}
	a.configure()
	if err := a.layout(gui); err != nil {
		t.Fatal(err)
	}

	timeout := time.AfterFunc(5*time.Second, func() {
		gui.Update(func(*gocui.Gui) error { return errors.New("reset menu test timed out") })
	})
	defer timeout.Stop()
	go func() {
		send := func(key tcell.Key, text string) {
			event := gocui.NewTcellKeyEventWrapper(tcell.NewEventKey(key, text, tcell.ModNone))
			gui.WaitUntilDone(gui.ReplayKeyEvent(event))
		}
		send(tcell.KeyRune, "В")
		send(tcell.KeyRune, "ч")
		confirmation := make(chan bool, 1)
		gui.Update(func(*gocui.Gui) error {
			ready := len(a.menu) == 0 && a.submit != nil && !a.busy
			confirmation <- ready
			if !ready {
				return errors.New("expected the reset confirmation to be open")
			}
			return nil
		})
		if <-confirmation {
			send(tcell.KeyEsc, "")
			send(tcell.KeyRune, "q")
		}
	}()

	if err := gui.MainLoop(); !errors.Is(err, gocui.ErrQuit) {
		t.Fatal(err)
	}
	if len(a.menu) != 0 || a.submit != nil || a.busy {
		t.Fatal("cancelling reset left an active operation")
	}
}

func TestDialogsAreCenteredAndWrapTheirMessage(t *testing.T) {
	for _, size := range []struct {
		name string
		w, h int
	}{
		{"narrow", 38, 19},
		{"wide", 101, 28},
	} {
		t.Run(size.name, func(t *testing.T) {
			gui, err := gocui.NewGui(gocui.NewGuiOpts{Headless: true, Width: size.w, Height: size.h})
			if err != nil {
				t.Fatal(err)
			}
			defer gui.Close()

			a := &app{gui: gui, pane: filesPane}
			a.configure()
			layout := func() {
				t.Helper()
				if err := a.layout(gui); err != nil {
					t.Fatal(err)
				}
			}
			layout()
			dialog, _ := gui.View(dialogView)
			prompt, _ := gui.View(promptView)
			footer, _ := gui.View(footerView)
			assertCentered := func() {
				t.Helper()
				left, top, right, bottom := dialog.Dimensions()
				if !dialog.Visible || !footer.Visible || left != (size.w-dialog.Width())/2 ||
					top != (size.h-dialog.Height())/2 || right >= size.w || bottom >= size.h {
					t.Fatalf("dialog bounds = (%d, %d)–(%d, %d) for terminal %dx%d",
						left, top, right, bottom, size.w, size.h)
				}
			}

			a.openResetMenu()
			layout()
			assertCentered()
			if gui.CurrentView() != dialog || prompt.Visible {
				t.Fatal("reset menu should focus the dialog")
			}

			path := strings.Repeat("directory/", 8) + "file.txt?"
			a.confirm("Delete tracked file?", path+"\n\nUpdates the index.", "rm")
			layout()
			assertCentered()
			rows := dialog.ViewBufferLines()
			if dialog.Title != "Delete tracked file?" ||
				len(rows) > dialog.InnerHeight() || !strings.Contains(strings.Join(rows, ""), path) {
				t.Fatalf("confirmation message was clipped: %q", rows)
			}

			a.confirm("Push current branch?", "", "push")
			layout()
			if dialog.Title != "Push current branch?" || strings.TrimSpace(dialog.Buffer()) != "" {
				t.Fatalf("push dialog title = %q, body = %q", dialog.Title, dialog.Buffer())
			}

			a.ask("Commit message", "", true, func(string) {})
			layout()
			assertCentered()
			if dialog.Title != "Commit message" || strings.TrimSpace(dialog.Buffer()) != "" {
				t.Fatalf("commit dialog title = %q, body = %q", dialog.Title, dialog.Buffer())
			}
			if gui.CurrentView() != prompt || !prompt.Visible || prompt.ParentView != dialog {
				t.Fatal("input should receive focus inside the dialog")
			}
			_, dialogTop, _, _ := dialog.Dimensions()
			_, promptTop, _, _ := prompt.Dimensions()
			if promptTop != dialogTop || dialog.InnerHeight() != 1 {
				t.Fatal("commit input should sit immediately below the title")
			}
		})
	}
}

func TestPanelFramesFollowFocus(t *testing.T) {
	gui, err := gocui.NewGui(gocui.NewGuiOpts{Headless: true, Width: 80, Height: 24})
	if err != nil {
		t.Fatal(err)
	}
	defer gui.Close()

	a := &app{gui: gui, pane: filesPane, detailTitle: "Diff"}
	a.configure()
	if err := a.layout(gui); err != nil {
		t.Fatal(err)
	}
	gui.ForceFlushViewsContentOnly(gui.Views())

	files, _ := gui.View(paneTitles[filesPane])
	detail, _ := gui.View(detailView)
	x, y, right, bottom := files.Dimensions()
	for _, cell := range []struct {
		x, y int
		want string
	}{
		{x, y, "╭"}, {right, y, "╮"}, {x, bottom, "╰"}, {right, bottom, "╯"},
		{x + 2, y, "["}, {x + 3, y, "2"}, {x + 4, y, "]"},
	} {
		if got, _, _ := gocui.Screen.Get(cell.x, cell.y); got != cell.want {
			t.Errorf("cell (%d, %d) = %q, want %q", cell.x, cell.y, got, cell.want)
		}
	}
	detailX, detailY, _, _ := detail.Dimensions()
	assertFocus := func(x, y int, focused bool) {
		t.Helper()
		_, style, _ := gocui.Screen.Get(x, y)
		wantColor, wantAttrs := tcell.ColorDefault, tcell.AttrNone
		if focused {
			wantColor, wantAttrs = tcell.ColorGreen, tcell.AttrBold
		}
		if style.GetForeground() != wantColor || style.GetAttributes() != wantAttrs {
			t.Errorf("cell (%d, %d) style = %v, want focused=%t", x, y, style, focused)
		}
	}
	assertFocus(x, y, true)
	assertFocus(x+2, y, true)
	assertFocus(detailX, detailY, false)

	a.detailFocused = true
	if err := a.setFocus(); err != nil {
		t.Fatal(err)
	}
	files.Clear()
	detail.Clear()
	gui.ForceFlushViewsContentOnly(gui.Views())
	assertFocus(x, y, false)
	assertFocus(detailX, detailY, true)
}

func TestListColorsRenderOnScreen(t *testing.T) {
	gui, err := gocui.NewGui(gocui.NewGuiOpts{Headless: true, Width: 80, Height: 24})
	if err != nil {
		t.Fatal(err)
	}
	defer gui.Close()

	a := &app{gui: gui, pane: filesPane}
	a.rows[filesPane] = []entry{
		{label: "mixed.go", staged: "M", changed: "M"},
		{label: "new.go", changed: "?", untracked: true},
		{label: "conflict.go", changed: "U", conflicted: true},
	}
	a.rows[branchesPane] = []entry{{label: "trunk", current: true}, {label: "feature"}}
	a.rows[commitsPane] = []entry{{id: "abcdef1234", label: "Subject", author: "Kirill Volkov"}}
	a.redrawRows[filesPane], a.redrawRows[branchesPane], a.redrawRows[commitsPane] = true, true, true
	a.configure()
	if err := a.layout(gui); err != nil {
		t.Fatal(err)
	}
	gui.ForceFlushViewsContentOnly(gui.Views())

	for _, cell := range []struct {
		pane, x, y int
		text       string
		color      tcell.Color
	}{
		{filesPane, 0, 0, "M", tcell.ColorGreen},
		{filesPane, 1, 0, "M", tcell.ColorMaroon},
		{filesPane, 3, 0, "m", tcell.ColorMaroon},
		{filesPane, 1, 1, "?", tcell.ColorOlive},
		{filesPane, 1, 2, "U", tcell.ColorPurple},
		{branchesPane, 0, 0, "*", tcell.ColorGreen},
		{branchesPane, 2, 1, "f", tcell.ColorTeal},
		{commitsPane, 0, 0, "a", tcell.ColorOlive},
		{commitsPane, 9, 0, "K", tcell.ColorPurple},
		{commitsPane, 12, 0, "S", tcell.ColorDefault},
	} {
		view, err := gui.View(paneTitles[cell.pane])
		if err != nil {
			t.Fatal(err)
		}
		x, y, _, _ := view.Dimensions()
		got, style, _ := gocui.Screen.Get(x+1+cell.x, y+1+cell.y)
		if got != cell.text || style.GetForeground() != cell.color {
			t.Errorf("%s cell (%d, %d) = %q in %v, want %q in %v",
				paneTitles[cell.pane], cell.x, cell.y, got, style.GetForeground(), cell.text, cell.color)
		}
	}
}

func TestLocalBranchAgesStayRightAlignedDuringSearch(t *testing.T) {
	gui, err := gocui.NewGui(gocui.NewGuiOpts{Headless: true, Width: 80, Height: 24})
	if err != nil {
		t.Fatal(err)
	}
	defer gui.Close()

	const longBranch = "users/example/" + "修理修理修理修理修理" + "/find-this-tail"
	now := time.Now()
	a := &app{gui: gui, pane: branchesPane, detailTitle: previewTitles[branchesPane]}
	a.rows[branchesPane] = []entry{
		{id: longBranch, label: longBranch, current: true, commitDate: now.Add(-25*time.Minute - 15*time.Second), ahead: true, behind: true},
		{id: "hour", label: "hour", commitDate: now.Add(-90 * time.Minute), behind: true},
		{id: "days", label: "days", commitDate: now.Add(-80 * time.Hour)},
	}
	a.redrawRows[branchesPane] = true
	a.configure()
	if err := a.layout(gui); err != nil {
		t.Fatal(err)
	}
	defer a.stopLabelScroll()
	view, err := gui.View(paneTitles[branchesPane])
	if err != nil {
		t.Fatal(err)
	}
	if a.labelScroll == nil || a.labelScroll.width != view.InnerWidth()-uniseg.StringWidth("*  ↑ ↓ 25m") {
		t.Fatal("long branch should scroll within the columns left of its age")
	}
	left, top, right, _ := view.Dimensions()
	checkAges := func() {
		if err := gui.ForceLayoutAndRedraw(); err != nil {
			t.Fatal(err)
		}
		for i, want := range []string{" ↑ ↓ 25m", " ↓ 1h", " 3d"} {
			var got strings.Builder
			for x := right - uniseg.StringWidth(want); x < right; x++ {
				cell, style, _ := gocui.Screen.Get(x, top+1+i)
				got.WriteString(cell)
				if cell == "↑" && style.GetForeground() != tcell.ColorGreen {
					t.Errorf("row %d: push arrow color = %v", i, style.GetForeground())
				}
				if cell == "↓" && style.GetForeground() != tcell.ColorMaroon {
					t.Errorf("row %d: pull arrow color = %v", i, style.GetForeground())
				}
			}
			if got.String() != want {
				t.Errorf("right edge of row %d = %q, want %q", i, got.String(), want)
			}
		}
	}
	checkAges()

	view.Search("find-this-tail", nil)
	if _, matches := view.GetSearchStatus(); matches != 1 || view.OriginX() == 0 {
		t.Fatal("search should find and scroll to the hidden part of the branch name")
	}
	checkAges()
	var visible strings.Builder
	for x := left + 1; x < right-uniseg.StringWidth(" ↑ ↓ 25m"); x++ {
		cell, _, _ := gocui.Screen.Get(x, top+1)
		visible.WriteString(cell)
	}
	if !strings.Contains(visible.String(), "find-this-tail") {
		t.Errorf("visible branch name after search = %q", visible.String())
	}
}
