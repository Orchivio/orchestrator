// Command orchivio checks, draws and simulates workflow files. It runs nothing
// and needs no server, but refuses to work beside one of another version.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/orchivio/orchestrator/internal/workflow"
)

const (
	exitOK = iota
	exitFailed
	exitUsage
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	started := false // errors before a command starts are wrong usage
	root := &cobra.Command{Use: "orchivio", Short: "Command line tool for Orchivio", Version: version,
		SilenceErrors: true, SilenceUsage: true}
	var server string
	root.PersistentFlags().StringVar(&server, "server", "", "address of the Orchivio server, default is $"+serverVar)
	wf := &cobra.Command{Use: "workflow", Short: "Check, draw and simulate workflow files"}
	for _, group := range []*cobra.Command{root, wf} {
		group.Args = cobra.NoArgs
		group.RunE = func(*cobra.Command, []string) error { return errors.New("a command is missing") }
	}
	for _, c := range []*cobra.Command{checkCommand(), diagramCommand(), simulateCommand(), schemaCommand()} {
		runE := c.RunE
		c.RunE = func(c *cobra.Command, args []string) error {
			started = true
			if !c.Flags().Changed("server") {
				server = os.Getenv(serverVar)
			}
			if err := compareVersion(server, stderr); err != nil {
				return err
			}
			return runE(c, args)
		}
		wf.AddCommand(c)
	}
	root.AddCommand(wf)
	root.SetArgs(args)
	root.SetOut(stdout)
	root.SetErr(stderr)
	c, err := root.ExecuteC()
	switch {
	case err == nil:
		return exitOK
	case started:
		fmt.Fprintln(stderr, err)
		return exitFailed
	}
	fmt.Fprintf(stderr, "%v\n\n%s", err, c.UsageString())
	return exitUsage
}

func checkCommand() *cobra.Command {
	return &cobra.Command{
		Use:               "check [dir]",
		Short:             "Report mistakes in workflow files",
		Long:              "Report mistakes in workflow files. dir contains workflows/, agents/ and skills/, default is the current directory.",
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeDir,
		RunE:              func(c *cobra.Command, args []string) error { return check(first(args, "."), c.OutOrStdout()) },
	}
}

func diagramCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "diagram [dir] [workflow]",
		Short: "Print workflows as Mermaid diagrams",
		Args:  cobra.MaximumNArgs(2),
		ValidArgsFunction: func(c *cobra.Command, args []string, typed string) ([]string, cobra.ShellCompDirective) {
			if len(args) == 1 {
				return workflowNames(args[0], typed), cobra.ShellCompDirectiveNoFileComp
			}
			return completeDir(c, args, typed)
		},
		RunE: func(c *cobra.Command, args []string) error { return diagram(args, c.OutOrStdout()) },
	}
}

func simulateCommand() *cobra.Command {
	var file, dir string
	var verbose bool
	c := &cobra.Command{
		Use:   "simulate <workflow> --case <file>",
		Short: "Walk through a workflow with made-up results",
		Args:  cobra.ExactArgs(1),
		ValidArgsFunction: func(_ *cobra.Command, args []string, typed string) ([]string, cobra.ShellCompDirective) {
			if len(args) > 0 {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}
			return workflowNames(dir, typed), cobra.ShellCompDirectiveNoFileComp
		},
		RunE: func(c *cobra.Command, args []string) error {
			return simulate(args[0], file, dir, verbose, c.OutOrStdout())
		},
	}
	c.Flags().StringVar(&file, "case", "", "file with the event and the result of each stage")
	c.Flags().StringVar(&dir, "dir", ".", "directory with workflows/ and agents/")
	c.Flags().BoolVar(&verbose, "verbose", false, "show prompts and texts")
	// These only fail for flags that do not exist.
	_ = c.MarkFlagRequired("case")
	_ = c.MarkFlagFilename("case", "yaml", "yml")
	_ = c.MarkFlagDirname("dir")
	return c
}

func schemaCommand() *cobra.Command {
	return &cobra.Command{
		Use:       "schema <agent|workflow>",
		Short:     "Print the JSON Schema editors use for completion",
		Args:      cobra.MatchAll(cobra.ExactArgs(1), cobra.OnlyValidArgs),
		ValidArgs: []string{"agent", "workflow"},
		RunE: func(c *cobra.Command, args []string) error {
			_, err := c.OutOrStdout().Write(workflow.JSONSchema(args[0]))
			return err
		},
	}
}

func completeDir(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	return nil, cobra.ShellCompDirectiveFilterDirs
}

// workflowNames completes names, also from files that have mistakes.
func workflowNames(dir, typed string) []string {
	set, _ := workflow.Load(os.DirFS(dir))
	var names []string
	for name := range set.Workflows {
		if strings.HasPrefix(name, typed) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

func load(dir string) (*workflow.Set, *workflow.Program, []workflow.Problem, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, nil, nil, err
	}
	if !info.IsDir() {
		return nil, nil, nil, fmt.Errorf("%s is not a directory", dir)
	}
	set, p, problems := workflow.LoadAndCheck(os.DirFS(dir))
	return set, p, problems, nil
}

// program loads and checks dir; every error is returned as text.
func program(dir string) (*workflow.Program, error) {
	_, p, problems, err := load(dir)
	if err != nil {
		return nil, err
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

func check(dir string, out io.Writer) error {
	set, _, problems, err := load(dir)
	if err != nil {
		return err
	}
	failed := 0
	for _, p := range problems {
		if p.Severity == workflow.Error {
			failed++
		}
	}
	fmt.Fprint(out, lines(problems))
	fmt.Fprintf(out, "%s, %s, %s\n", count(len(set.Workflows), "workflow"), count(failed, "error"), count(len(problems)-failed, "warning"))
	fmt.Fprintln(out, "Not checked without a server: images, commands, groups, repositories, MCP servers.")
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
	p, err := program(first(args, "."))
	if err != nil {
		return err
	}
	if len(args) == 2 {
		w := p.Set.Workflows[args[1]]
		if w == nil {
			return fmt.Errorf("unknown workflow %q", args[1])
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

func simulate(name, file, dir string, verbose bool, out io.Writer) error {
	p, err := program(dir)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	c, problems := workflow.ParseCase(file, data)
	if workflow.HasErrors(problems) {
		return errors.New(strings.TrimSuffix(lines(problems), "\n"))
	}
	trace, err := p.Simulate(name, c)
	if err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	for _, s := range trace.Steps {
		printStep(out, s, verbose)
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
