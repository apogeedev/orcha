package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"orcha/internal/config"
	"orcha/internal/projectdb"
)

var projectDBInit = projectdb.Init

func runDB(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		_, _ = fmt.Fprintln(stderr, "Usage: orcha db <subcommand> [flags]\n\nSubcommands:\n  init      Create the local bdd workspace")
		if len(args) > 0 {
			return 0
		}
		return 1
	}
	switch args[0] {
	case "init":
		if err := runDBInit(args[1:], stdout, stderr); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	default:
		_, _ = fmt.Fprintf(stderr, "orcha db: unknown subcommand %q\n", args[0])
		return 1
	}
}

func runDBInit(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("db init", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {
		_, _ = fmt.Fprintf(stderr, "Usage: orcha db init [flags]\n\nCreates the local bdd workspace for a new orcha project.\n\nFlags:\n")
		flags.PrintDefaults()
	}
	nameOverride := flags.String("name", "", "project name (defaults to project.name from .orcha/config.yaml)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("db init: unexpected arguments: %s", strings.Join(flags.Args(), " "))
	}

	projectDir, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("db init: get working directory: %w", err)
	}

	name := strings.TrimSpace(*nameOverride)
	if cfg, cerr := config.Load(projectDir); cerr == nil {
		if name == "" {
			name = cfg.Project.Name
		}
	} else if name == "" {
		return fmt.Errorf("db init: --name not given and no .orcha/config.yaml found: %w", cerr)
	}

	prefix, err := projectDBInit(context.Background(), projectdb.InitOptions{
		ProjectDir: projectDir,
		Name:       name,
	})
	if err != nil {
		return err
	}

	_, _ = fmt.Fprintf(stdout, "Initialized local bdd workspace with prefix %q.\n", prefix)
	return nil
}
