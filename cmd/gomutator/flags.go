package main

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"
)

// flagKind is the form of the value of a flag.
type flagKind int

const (
	valueFlag flagKind = iota // --name value or --name=value
	listFlag                  // like valueFlag; the value has items separated by commas
	boolFlag                  // --name, without a value
	modeFlag                  // --name=mode with one of modes, or --name for the first of them
)

// Values that set gets for a boolFlag, and for the negation of a modeFlag.
const (
	flagOn  = "true"
	flagOff = "false"
)

// numberKind says whether the value of a valueFlag is a number.
type numberKind int

const (
	noNumber numberKind = iota
	integer
	decimal // with or without decimal places
)

// flagDef describes a flag of a subcommand whose options are a T. A table of them is the only place that knows
// the flags: the parser (parseFlags), the suggestions for unknown flags, the help (writeFlags), and the
// configuration file (parseConfig) use it.
type flagDef[T any] struct {
	name string // without dashes
	kind flagKind

	// set checks the value and stores it in the options. A flag that can be repeated adds to them. Checks that
	// involve several flags do not belong here, because the order of the flags does not matter.
	set func(o *T, value string) error

	example string   // valueFlag and listFlag: a value for the error message if there is none
	dash    bool     // valueFlag and listFlag: set gets values that start with - too, and says what is allowed
	modes   []string // modeFlag: the accepted values
	oneWay  bool     // boolFlag: there is no negation

	number numberKind // valueFlag: which type the value has in the configuration file (noNumber: a string)
	perRun bool       // what the flag selects is for one run, so it cannot be in the configuration file
	// fromConfig stores the value from the configuration file c instead of set, if it means something else there. A
	// listFlag can have several items.
	fromConfig func(o *T, c *configFile, items []string) error

	section string // heading in the help; empty means that of the flag before it
	arg     string // value in the help, such as <dir>
	summary string // one line for the help
	details string // more text for the help (writeText); not in the short help
	key     bool   // also listed in the short help
}

// errHelp is returned by parseFlags if the arguments ask for the help.
var errHelp = errors.New("help requested")

// takesValue reports whether f needs a value.
func (f *flagDef[T]) takesValue() bool { return f.kind == valueFlag || f.kind == listFlag }

// negation returns the name of the flag that turns f off again, such as no-dry-run for dry-run and cache for
// no-cache. It is an empty string if there is none, as for flags with a value.
func (f *flagDef[T]) negation() string {
	if f.takesValue() || f.oneWay {
		return ""
	}
	if name, ok := strings.CutPrefix(f.name, "no-"); ok {
		return name
	}
	return "no-" + f.name
}

// apply stores value in o. An empty value and a value starting with - (the next flag mistaken for a value) are
// errors.
func (f *flagDef[T]) apply(o *T, value string) error {
	if f.takesValue() && (value == "" || !f.dash && strings.HasPrefix(value, "-")) {
		return fmt.Errorf("invalid value for --%s: %q", f.name, value)
	}
	return f.set(o, value)
}

// parseFlags parses args, stores the flags in o, and calls arg for each argument that is not a flag. It does not
// use the flag package, so that the error messages are worded by gomutator itself, and flags can come after other
// arguments. Flags can be written as either -name or --name, and values as either "--since ref" or
// "--since=ref". For --help and -h, it returns errHelp.
func parseFlags[T any](flags []flagDef[T], args []string, o *T, arg func(string) error) error {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			if err := arg(a); err != nil {
				return err
			}
			continue
		}
		name, value, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if isHelpFlag(a) {
			return errHelp
		}
		f, negated := findFlag(flags, name)
		switch {
		case f == nil:
			return unknownFlag(flags, a, name)
		case f.takesValue():
			if !hasValue {
				if i+1 >= len(args) {
					return fmt.Errorf("--%s requires a value (for example: --%s %s)", name, name, f.example)
				}
				i++
				value = args[i]
			}
		case negated || f.kind == boolFlag:
			if hasValue {
				return fmt.Errorf("--%s takes no value: %s", name, a)
			}
			value = flagOn
			if negated {
				value = flagOff
			}
		case hasValue: // modeFlag
			if !slices.Contains(f.modes, value) {
				return fmt.Errorf("--%s accepts only %s (%s if omitted): %s", name, strings.Join(f.modes, " or "), f.modes[0], a)
			}
		default:
			// "--cross-package all" is an error that points to the = form, instead of silently taking all
			// as an argument.
			if i+1 < len(args) && slices.Contains(f.modes, args[i+1]) {
				return fmt.Errorf("write the mode as --%s=%s (in --%s %s, %s is taken as a package pattern)",
					name, args[i+1], name, args[i+1], args[i+1])
			}
			value = f.modes[0]
		}
		if err := f.apply(o, value); err != nil {
			return err
		}
	}
	return nil
}

// findFlag returns the flag with the name, or nil. negated means that name is its negation.
func findFlag[T any](flags []flagDef[T], name string) (f *flagDef[T], negated bool) {
	for i := range flags {
		f := &flags[i]
		if name == f.name {
			return f, false
		}
		if name != "" && name == f.negation() {
			return f, true
		}
	}
	return nil, false
}

// unknownFlag returns the error for the argument a, whose name is not in flags. It suggests the closest name.
func unknownFlag[T any](flags []flagDef[T], a, name string) error {
	names := []string{"help"}
	for i := range flags {
		names = append(names, flags[i].name)
		if n := flags[i].negation(); n != "" {
			names = append(names, n)
		}
	}
	best := closest(name, names)
	if best == "" {
		return fmt.Errorf("unknown flag: %s", a)
	}
	return fmt.Errorf("unknown flag: %s (did you mean --%s?)", a, best)
}

// closest returns the one of names with the smallest edit distance to name, if that is at most 2 and less than the
// length of name (or else any name would match a very short one). It returns an empty string if there is none.
func closest(name string, names []string) string {
	best, limit := "", min(2, utf8.RuneCountInString(name)-1)
	for _, n := range names {
		if d := editDistance(name, n); d <= limit {
			best, limit = n, d-1
		}
	}
	return best
}

// editDistance returns the Levenshtein distance of a and b: how many characters have to be inserted, deleted, or
// replaced to turn one into the other.
func editDistance(a, b string) int {
	from, to := []rune(a), []rune(b)
	row := make([]int, len(to)+1) // distances of the part of from so far to each prefix of to
	for j := range row {
		row[j] = j
	}
	for i, r := range from {
		diagonal := row[0]
		row[0] = i + 1
		for j, s := range to {
			replace := diagonal
			if r != s {
				replace++
			}
			diagonal = row[j+1]
			row[j+1] = min(replace, row[j]+1, row[j+1]+1)
		}
	}
	return row[len(to)]
}

const (
	helpIndent = 23  // column at which the descriptions in the help start
	helpWidth  = 120 // maximum length of a line of the help
)

// writeFlags writes the help of flags by section. If short, it writes only the summaries of the key flags, and no
// headings.
func writeFlags[T any](w io.Writer, flags []flagDef[T], short bool) {
	for i := range flags {
		f := &flags[i]
		if short && !f.key {
			continue
		}
		if f.section != "" && !short {
			fmt.Fprintf(w, "\n%s:\n", f.section)
		}
		head := "--" + f.name
		if f.kind != modeFlag && f.arg != "" {
			head += " "
		}
		text := f.summary
		if f.details != "" && !short {
			text += ". " + f.details
		}
		writeEntry(w, head+f.arg, text)
	}
}

// negationHelp returns a sentence for the help with the negations of flags.
func negationHelp[T any](flags []flagDef[T]) string {
	var names []string
	for i := range flags {
		if n := flags[i].negation(); n != "" {
			names = append(names, "--"+n)
		}
	}
	return "To turn off a flag that was given before: " + strings.Join(names, ", ") + "."
}

// writeEntry writes an entry of a list in the help: head, and text in the column helpIndent.
func writeEntry(w io.Writer, head, text string) {
	if utf8.RuneCountInString(head) > helpIndent-4 {
		fmt.Fprintf(w, "  %s\n%*s", head, helpIndent, "")
	} else {
		fmt.Fprintf(w, "  %s%*s", head, helpIndent-2-utf8.RuneCountInString(head), "")
	}
	writeText(w, helpIndent, text)
}

// writeText writes text at the column indent, which the caller has reached already, and wraps it at helpWidth. A
// line break in text is kept. If a line of text has a tab, that is removed, and what is wrapped continues in the
// column where it was, as for the items of a list.
func writeText(w io.Writer, indent int, text string) {
	for i, line := range strings.Split(text, "\n") {
		if i > 0 {
			fmt.Fprintf(w, "%*s", indent, "")
		}
		label, rest, ok := strings.Cut(line, "\t")
		if !ok {
			label, rest = "", line
		}
		start := indent + utf8.RuneCountInString(label)
		column := start
		io.WriteString(w, label)
		for j, word := range strings.Fields(rest) {
			n := utf8.RuneCountInString(word)
			switch {
			case j == 0:
			case column+1+n > helpWidth:
				fmt.Fprintf(w, "\n%*s", start, "")
				column = start
			default:
				io.WriteString(w, " ")
				column++
			}
			io.WriteString(w, word)
			column += n
		}
		io.WriteString(w, "\n")
	}
}
