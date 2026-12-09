//go:build uidebug

// Command ui-debug is a temporary manual-testing gallery for the capsulad
// installer TUI. It never executes device commands.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"capsulad/installer/internal/ui"
)

func main() {
	list := flag.Bool("list", false, "list state names and exit")
	start := flag.Int("state", 1, "one-based state number to open")
	flag.Parse()

	if *list {
		for i, name := range ui.DebugGalleryStateNames() {
			fmt.Printf("%2d  %s\n", i+1, name)
		}
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := ui.RunDebugGallery(ctx, ui.DebugGalleryOptions{Start: *start - 1}); err != nil {
		fmt.Fprintf(os.Stderr, "ui-debug: %v\n", err)
		os.Exit(1)
	}
}
