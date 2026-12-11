package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stefanhaller/tcell/v3"

	"lazyarc/pkg/gocui"
)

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
		for _, key := range []string{"?", "q"} {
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
		send(tcell.KeyRune, "D")
		send(tcell.KeyRune, "x")
		confirmation := make(chan bool, 1)
		gui.Update(func(*gocui.Gui) error {
			ready := !a.resetMenu && a.submit != nil && !a.busy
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
	if a.resetMenu || a.submit != nil || a.busy {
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
