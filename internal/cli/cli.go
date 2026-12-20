// Package cli routes subcommands for the executable.
package cli

import (
	"context"
	"fmt"
	"io"

	"github.com/jbrisbin/pairwithme/cmd/help"
)

const program = "pairwithme"

// Command describes a utility linked into the executable.
type Command struct {
	Name       string
	Summary    string
	Args       string // Optional positional argument synopsis for help.
	FlagUsages func() (string, error)
	Run        func(ctx context.Context, args []string, stdout, stderr io.Writer) int
}

// Run dispatches args (excluding the executable name) and returns an exit code.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer, commands []Command) int {
	runHelp := func(args []string, stdout io.Writer) int {
		topics := make([]help.Topic, 0, len(commands))
		for _, cmd := range commands {
			topics = append(topics, help.Topic{
				Name: cmd.Name, Summary: cmd.Summary, Args: cmd.Args, FlagUsages: cmd.FlagUsages,
			})
		}
		return help.Run(args, stdout, stderr, program, topics)
	}

	if len(args) == 0 || isHelpFlag(args[0]) {
		return runHelp(nil, stdout)
	}
	if args[0] == "help" {
		return runHelp(args[1:], stdout)
	}
	for _, cmd := range commands {
		if cmd.Name == args[0] {
			if len(args) == 2 && isHelpFlag(args[1]) {
				return runHelp([]string{cmd.Name}, stdout)
			}
			return cmd.Run(ctx, args[1:], stdout, stderr)
		}
	}
	fmt.Fprintf(stderr, "%s: unknown command %q\n\n", program, args[0])
	runHelp(nil, stderr)
	return 2
}

func isHelpFlag(arg string) bool {
	return arg == "-h" || arg == "--help"
}
