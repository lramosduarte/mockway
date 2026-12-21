package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/lramosduarte/mockway/internal/docs"
)

func runDocs(args []string) error {
	return runDocsTo(args, os.Stdout)
}

func runDocsTo(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("docs", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	listTopics := fs.Bool("list", false, "List available embedded documentation topics")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, `Usage:
  mockway docs [topic]       Print offline embedded documentation (default: skill)
  mockway docs --list        List available embedded documentation topics

Topics:
  skill   Concise operational quick reference and AI Agent Skill (default)
  dsl     Mock Language Guide (.md cookbook, templates, when, and cheat sheet)
  cli     CLI, Admin API, CI/ephemeral runner, Git sync, and deployment guide
  api     Complete HTTP contract for the Admin API (/_admin/*)
  llms    Curated llms.txt documentation index
  all     Concatenate skill, dsl, cli, and api references`)
	}
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}

	if *listTopics {
		tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "TOPIC\tSOURCE\tDESCRIPTION")
		for _, t := range docs.Topics() {
			fmt.Fprintf(tw, "%s\t%s\t%s\n", t.Name, t.Path, t.Description)
		}
		fmt.Fprintf(tw, "all\t(combined)\tConcatenate skill, dsl, cli, and api references\n")
		return tw.Flush()
	}

	topic := "skill"
	if fs.NArg() > 0 {
		topic = fs.Arg(0)
	}

	content, err := docs.Get(topic)
	if err != nil {
		return err
	}
	_, err = io.WriteString(out, content)
	return err
}

func runSkill(args []string) error {
	return runSkillTo(args, os.Stdout)
}

func runSkillTo(args []string, out io.Writer) error {
	if len(args) == 0 {
		content, err := docs.SkillContent()
		if err != nil {
			return err
		}
		_, err = io.WriteString(out, content)
		return err
	}

	sub := strings.ToLower(strings.TrimSpace(args[0]))
	switch sub {
	case "print":
		content, err := docs.SkillContent()
		if err != nil {
			return err
		}
		_, err = io.WriteString(out, content)
		return err
	case "install":
		return runSkillInstallTo(args[1:], out)
	case "help", "-h", "--help":
		printSkillUsage(out)
		return nil
	default:
		return fmt.Errorf("unknown skill subcommand %q (expected 'print' or 'install')", args[0])
	}
}

func printSkillUsage(out io.Writer) {
	fmt.Fprintln(out, `Usage:
  mockway skill [print]             Print the embedded AI Agent Skill (SKILL.md) to stdout
  mockway skill install [flags]     Install SKILL.md into project or user agent skill directories

Install flags:
  --target <list>   Target agent(s): agents (default), claude, gemini, codex, cursor, all (comma-separated)
  --global          Install into the user's home directory instead of the current project
  --dir <path>      Base project directory when --global is not set (default ".")
  --out <path>      Explicit destination directory or .md file path (overrides --target and --global)
  --force           Overwrite an existing SKILL.md if its contents differ
  --dry-run         Preview destination path(s) without writing files`)
}

func runSkillInstallTo(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("skill install", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	target := fs.String("target", "agents", "Target agent(s): agents, claude, gemini, codex, cursor, all (comma-separated)")
	global := fs.Bool("global", false, "Install into user home directory instead of current project")
	dir := fs.String("dir", ".", "Base project directory (ignored with --global or --out)")
	outPath := fs.String("out", "", "Explicit destination directory or .md file path")
	force := fs.Bool("force", false, "Overwrite existing SKILL.md when contents differ")
	dryRun := fs.Bool("dry-run", false, "Preview target path(s) without writing")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}

	results, err := docs.InstallSkill(docs.InstallOptions{
		Targets: []string{*target},
		Global:  *global,
		Dir:     *dir,
		OutPath: *outPath,
		Force:   *force,
		DryRun:  *dryRun,
	})
	if err != nil {
		return err
	}

	for _, r := range results {
		fmt.Fprintf(out, "%s: %s\n", r.Status, r.Path)
	}
	return nil
}
