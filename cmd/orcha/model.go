package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"

	"orcha/internal/config"
	"orcha/internal/llmserver"
)

func runModel(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		_, _ = fmt.Fprintln(stderr, "Usage: orcha model <subcommand> [flags]\n\nSubcommands:\n  pull    Download the default local LLM model (~6.7 GB)")
		if len(args) > 0 {
			return nil
		}
		return fmt.Errorf("model: subcommand required")
	}
	switch args[0] {
	case "pull":
		return runModelPull(args[1:], stdout, stderr)
	default:
		return fmt.Errorf("model: unknown subcommand %q (want: pull)", args[0])
	}
}

func runModelPull(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("model pull", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {
		_, _ = fmt.Fprintf(stderr, "Usage: orcha model pull [flags]\n\nDownloads the local LLM model (~6.7 GB) configured in .orcha/config.yaml.\nSee docs/config.md for llm.* settings.\n\nFlags:\n")
		flags.PrintDefaults()
	}
	force := flags.Bool("force", false, "re-download even if file already exists")
	if err := flags.Parse(args); err != nil {
		return err
	}

	projectDir, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("model pull: get working directory: %w", err)
	}

	cfg, err := config.Load(projectDir)
	if err != nil {
		return err
	}

	modelPath := llmserver.ModelFilePath(cfg.LLM)
	draftPath := llmserver.DraftModelFilePath(cfg.LLM)

	if !*force {
		_, mainErr := os.Stat(modelPath)
		mainExists := mainErr == nil
		var draftOK bool
		if draftPath == "" {
			draftOK = true
		} else {
			_, err := os.Stat(draftPath)
			draftOK = err == nil
		}
		if mainExists && draftOK {
			_, _ = fmt.Fprintf(stdout, "Model already at %s\n", modelPath)
			return nil
		}
	} else {
		// Remove existing files to force fresh download.
		_ = os.Remove(modelPath)
		if draftPath != "" {
			_ = os.Remove(draftPath)
		}
	}

	// Print hint if llama-server is not in PATH.
	if _, err := exec.LookPath(cfg.LLM.ServerBinary); err != nil {
		_, _ = fmt.Fprintf(stdout, "Note: %s not found in PATH. Install via: brew install llama.cpp\n", cfg.LLM.ServerBinary)
	}

	_, _ = fmt.Fprintf(stdout, "Downloading %s to %s\n", cfg.LLM.ModelFile, modelPath)
	if cfg.LLM.DraftModelFile != "" {
		_, _ = fmt.Fprintf(stdout, "Also downloading drafter %s\n", cfg.LLM.DraftModelFile)
	}

	var lastPct float64
	progress := func(downloaded, total int64) {
		if total > 0 {
			pct := float64(downloaded) / float64(total) * 100
			if pct-lastPct >= 1 || downloaded == total {
				_, _ = fmt.Fprintf(stdout, "\r%.1f%% (%d / %d bytes)    ", pct, downloaded, total)
				lastPct = pct
			}
		} else {
			_, _ = fmt.Fprintf(stdout, "\r%d bytes downloaded", downloaded)
		}
	}

	if err := llmserver.PullModel(context.Background(), cfg.LLM, progress); err != nil {
		_, _ = fmt.Fprintln(stdout)
		return fmt.Errorf("model pull: %w", err)
	}
	_, _ = fmt.Fprintln(stdout)
	_, _ = fmt.Fprintf(stdout, "Downloaded to %s\n", modelPath)
	return nil
}
