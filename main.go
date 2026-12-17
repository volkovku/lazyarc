package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"lazyarc/pkg/gocui"
)

func main() {
	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), "Usage: lazyarc [directory]")
	}
	flag.Parse()
	if flag.NArg() > 1 {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(flag.Arg(0)); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(dir string) error {
	repo, err := openRepo(dir)
	if err != nil {
		return err
	}
	gui, err := gocui.NewGui(gocui.NewGuiOpts{OutputMode: gocui.OutputTrue})
	if err != nil {
		return err
	}
	defer gui.Close()

	app := &app{repo: repo, gui: gui, pane: filesPane}
	if configDir, err := os.UserConfigDir(); err == nil {
		app.diffRendererFile = filepath.Join(configDir, "lazyarc", "diff-renderer")
		app.restoreDiffRenderer()
	}
	app.configure()
	defer app.stopLabelScroll()
	app.refresh()
	defer app.stopReads()
	watchCtx, stopWatch := context.WithCancel(context.Background())
	defer stopWatch()
	go app.watchFiles(watchCtx)
	err = gui.MainLoop()
	if errors.Is(err, gocui.ErrQuit) {
		return nil
	}
	return err
}
