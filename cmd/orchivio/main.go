// Command orchivio checks, draws and simulates workflow files. It needs no
// server and runs nothing.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/orchivio/orchestrator/internal/workflow"
)

const (
	exitOK = iota
	exitFailed
	exitUsage
)

const usage = `Usage:
  orchivio workflow check [dir]
  orchivio workflow diagram [dir] [name]
  orchivio workflow simulate <name> --case <file> [--dir <dir>] [--verbose]

dir contains workflows/ and agents/, default is the current directory.
`

var errUsage = errors.New("usage")

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	commands := map[string]func([]string, io.Writer) error{"check": check, "diagram": diagram, "simulate": simulate}
	err := errUsage
	if len(args) >= 2 && args[0] == "workflow" && commands[args[1]] != nil {
		err = commands[args[1]](args[2:], stdout)
	}
	switch {
	case err == nil:
		return exitOK
	case errors.Is(err, errUsage):
		fmt.Fprint(stderr, usage)
		return exitUsage
	}
	fmt.Fprintln(stderr, err)
	return exitFailed
}

// parse returns the arguments that are not flags; flags may stand anywhere.
func parse(fs *flag.FlagSet, args []string, atMost int) ([]string, error) {
	fs.SetOutput(io.Discard)
	var rest []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, fmt.Errorf("%w: %w", errUsage, err)
		}
		if fs.NArg() == 0 {
			break
		}
		rest = append(rest, fs.Arg(0))
		args = fs.Args()[1:]
	}
	if len(rest) > atMost {
		return nil, errUsage
	}
	return rest, nil
}

func load(dir string) (*workflow.Set, []workflow.Problem, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, nil, err
	}
	if !info.IsDir() {
		return nil, nil, fmt.Errorf("%s is not a directory", dir)
	}
	set, problems := workflow.Load(os.DirFS(dir))
	return set, problems, nil
}

// program loads and checks dir; every error is returned as text.
func program(dir string) (*workflow.Program, error) {
	set, problems, err := load(dir)
	if err != nil {
		return nil, err
	}
	var p *workflow.Program
	if !workflow.HasErrors(problems) {
		p, problems = workflow.Check(set)
	}
	if p == nil {
		problems = slices.DeleteFunc(problems, func(p workflow.Problem) bool { return p.Severity != workflow.Error })
		return nil, errors.New(strings.TrimSuffix(lines(problems), "\n"))
	}
	return p, nil
}

func lines(problems []workflow.Problem) string {
	var b strings.Builder
	for _, p := range problems {
		b.WriteString(p.String() + "\n")
	}
	return b.String()
}

func check(args []string, out io.Writer) error {
	rest, err := parse(flag.NewFlagSet("check", flag.ContinueOnError), args, 1)
	if err != nil {
		return err
	}
	set, problems, err := load(first(rest, "."))
	if err != nil {
		return err
	}
	if !workflow.HasErrors(problems) {
		_, problems = workflow.Check(set)
	}
	failed := 0
	for _, p := range problems {
		if p.Severity == workflow.Error {
			failed++
		}
	}
	fmt.Fprint(out, lines(problems))
	fmt.Fprintf(out, "%s, %s, %s\n", count(len(set.Workflows), "workflow"), count(failed, "error"), count(len(problems)-failed, "warning"))
	fmt.Fprintln(out, "Not checked without a server: images, commands, groups, repositories.")
	if failed > 0 {
		return errors.New("check failed")
	}
	return nil
}

func first(args []string, def string) string {
	if len(args) > 0 {
		return args[0]
	}
	return def
}

func count(n int, what string) string {
	if n != 1 {
		what += "s"
	}
	return fmt.Sprintf("%d %s", n, what)
}

func diagram(args []string, out io.Writer) error {
	rest, err := parse(flag.NewFlagSet("diagram", flag.ContinueOnError), args, 2)
	if err != nil {
		return err
	}
	p, err := program(first(rest, "."))
	if err != nil {
		return err
	}
	if len(rest) == 2 {
		w := p.Set.Workflows[rest[1]]
		if w == nil {
			return fmt.Errorf("unknown workflow %q", rest[1])
		}
		fmt.Fprint(out, workflow.Diagram(w))
		return nil
	}
	var names []string
	for name := range p.Set.Workflows {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		fmt.Fprintf(out, "%%%% %s\n%s\n", name, workflow.Diagram(p.Set.Workflows[name]))
	}
	return nil
}

func simulate(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("simulate", flag.ContinueOnError)
	file := fs.String("case", "", "case file")
	dir := fs.String("dir", ".", "directory with workflows/ and agents/")
	verbose := fs.Bool("verbose", false, "show prompts and texts")
	rest, err := parse(fs, args, 1)
	if err != nil {
		return err
	}
	if len(rest) != 1 || *file == "" {
		return errUsage
	}
	p, err := program(*dir)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(*file)
	if err != nil {
		return err
	}
	c, problems := workflow.ParseCase(*file, data)
	if workflow.HasErrors(problems) {
		return errors.New(strings.TrimSuffix(lines(problems), "\n"))
	}
	trace, err := p.Simulate(rest[0], c)
	if err != nil {
		return fmt.Errorf("%s: %w", *file, err)
	}
	for _, s := range trace.Steps {
		printStep(out, s, *verbose)
	}
	fmt.Fprintln(out, "Outcome: "+trace.Outcome)
	if trace.Reason != "" {
		fmt.Fprintln(out, "Reason: "+trace.Reason)
	}
	return nil
}

func printStep(out io.Writer, s workflow.Step, verbose bool) {
	path := s.Path
	if s.Visit > 1 {
		path += fmt.Sprintf(" (%d)", s.Visit)
	}
	if s.Note != "" {
		fmt.Fprintf(out, "%s  [%s]\n", path, s.Note)
		return
	}
	fmt.Fprintf(out, "%s  %s → %s\n", path, strings.Join(strings.Fields(s.Condition), " "), s.To)
	if verbose && s.Text != "" {
		fmt.Fprintln(out, "    "+strings.ReplaceAll(strings.TrimSpace(s.Text), "\n", "\n    "))
	}
}
