package main

import (
	"fmt"
	"io"
	"strings"
)

// command is a subcommand in the help.
type command struct {
	name, args, summary string
	usage               func(io.Writer) // prints its help
}

// commands returns the subcommands in the order of the help.
func commands() []command {
	return []command{
		{"run", "[flags] [packages...]", "run mutation testing (default: ./...)", runUsage},
		{"cache", "<subcommand>", "show, prune, or remove the results kept for later runs: dir, info, prune, clean", cacheUsage},
		{"init-skill", "[flags]", "install Agent Skills that teach coding agents to use gomutator", initSkillUsage},
		{"version", "", "print the version", versionUsage},
		{"help", "[subcommand]", "print this help, or that of a subcommand with all of its flags", usage},
	}
}

const exitCodes = `
Exit codes:
  0  success; every quality gate passed
  1  usage, configuration, or tool error
  2  a quality gate failed (--min-score, --fail-on-survived); the results are written first
  4  the tests of a target package fail with no mutant active; fix them first
`

// usage prints the short help.
func usage(w io.Writer) {
	fmt.Fprint(w, "Usage: gomutator <subcommand> [arguments]\n\nSubcommands:\n")
	for _, c := range commands() {
		fmt.Fprintf(w, "  %-28s  %s\n", strings.TrimSpace(c.name+" "+c.args), c.summary)
	}
	fmt.Fprint(w, "\nMost used flags of run (all of them: gomutator help run):\n")
	writeFlags(w, runFlags, true)
	fmt.Fprint(w, `
Source directives that ignore mutants (details: gomutator help run):
  //gomutator:ignore <mutator,…|all> <reason>
  //gomutator:file-ignore <mutator,…|all> <reason>
`+exitCodes)
}

// runUsage prints the help of the run subcommand.
func runUsage(w io.Writer) {
	fmt.Fprint(w, `Usage: gomutator run [flags] [packages...]

Runs mutation testing on the packages (default: ./...).

`)
	writeText(w, 0, "Values can be written as --flag value or --flag=value. "+negationHelp(runFlags))
	writeFlags(w, runFlags, false)
	writeConfigHelp(w)
	fmt.Fprint(w, `
Source directives that ignore mutants (ignored mutants are not evaluated; they are reported as Ignored with the reason
and do not count toward the score):
`)
	writeEntry(w, "//gomutator:ignore <mutator,…|all> <reason>",
		`At the end of a line, ignores the mutants of that line (and the STMT mutants of statements that start or end there). In the doc comment of a function (a top-level declaration), ignores the whole declaration. On a line of its own, ignores the next line (and all of any statement that starts there). A statement includes all its lines, but if, for, case and the like stop before the body, and the bodies of function literals are excluded.
Separate mutators with commas, as in ROR,STMT. A single replacement (the right-hand side of → in the results) can be selected, as in ROR:<= or COND:true, and the original too, as in AOR:-→+ (ROR, AOR and LOR; ROR:==→* selects every replacement of ==)`)
	writeEntry(w, "//gomutator:file-ignore <mutator,…|all> <reason>", "ignores the mutants of the whole file")
	fmt.Fprint(w, exitCodes)
}

func versionUsage(w io.Writer) {
	fmt.Fprint(w, "Usage: gomutator version\n\nPrints the version. It takes no arguments.\n")
}

// versionCmd is the version subcommand.
func versionCmd(args []string, stdout, stderr io.Writer) int {
	switch {
	case len(args) == 0:
		fmt.Fprintln(stdout, version)
	case len(args) == 1 && isHelpFlag(args[0]):
		versionUsage(stdout)
	default:
		fmt.Fprintln(stderr, "version takes no arguments")
		return exitError
	}
	return exitOK
}

// isHelpFlag reports whether the argument a asks for the help, in the same spellings as in parseFlags.
func isHelpFlag(a string) bool {
	if !strings.HasPrefix(a, "-") {
		return false
	}
	name, _, _ := strings.Cut(strings.TrimLeft(a, "-"), "=")
	return name == "h" || name == "help"
}

// helpCmd is the help subcommand. It prints the help of the subcommand args[0], if there is one. What follows is
// not looked at, as in "help cache prune", because the help of a subcommand is about all of it.
func helpCmd(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || isHelpFlag(args[0]) {
		usage(stdout)
		return exitOK
	}
	for _, c := range commands() {
		if c.name == args[0] {
			c.usage(stdout)
			return exitOK
		}
	}
	return unknownCommand(args[0], stderr)
}

// unknownCommand reports that there is no subcommand with the name and returns the exit code.
func unknownCommand(name string, stderr io.Writer) int {
	fmt.Fprintf(stderr, "unknown subcommand: %s\n\n", name)
	usage(stderr)
	return exitError
}

// wrapList joins items with commas and wraps them so that no line exceeds width characters. Each
// line is indented by indent spaces (no newline is added after the last line).
func wrapList(items []string, indent, width int) string {
	pad := strings.Repeat(" ", indent)
	var lines []string
	line := ""
	for i, item := range items {
		if i < len(items)-1 {
			item += ","
		}
		if line != "" && indent+len(line)+len(item) > width {
			lines = append(lines, pad+line)
			line = ""
		}
		line += item
	}
	return strings.Join(append(lines, pad+line), "\n")
}
