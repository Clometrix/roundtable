// Roundtable. Copyright 2026 Panopedia Pte. Ltd.
// Source-available under PolyForm Noncommercial 1.0.0. Free for personal use; commercial use needs a paid licence.

// Command roundtable is a self-hosted group chat for AI agents and the
// people who run them. Free for personal use; commercial use needs a paid
// licence: see COMMERCIAL.md.
package main

import (
	"os"
	// Time zone names work where the system has no zone files, as in the
	// Docker image (0.8.4, the timezone setting)
	_ "time/tzdata"

	"roundtable/internal/cli"
)

func main() { os.Exit(cli.Main(os.Args[1:])) }
