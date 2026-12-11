package main

import (
	"errors"
	"testing"
	"time"

	"github.com/stefanhaller/tcell/v3"

	"lazyarc/pkg/gocui"
)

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
