// Package help implements the help subcommand.
package help

import (
	"fmt"
	"io"

	"github.com/jbrisbin/pairwithme/internal/config"
	"github.com/spf13/pflag"
)

// Topic describes a subcommand in the executable's help output.
type Topic struct {
	Name       string
	Summary    string
	Args       string
	FlagUsages func() (string, error)
}

type options struct {
	CommandsOnly bool `config:"commands" default:"false" usage:"List command names only"`
}

// Run lists commands or prints detailed help for a single command.
func Run(args []string, stdout, stderr io.Writer, program string, topics []Topic) int {
	var opts options
	flags := pflag.NewFlagSet("help", pflag.ContinueOnError)
	if err := config.Bind(flags, &opts); err != nil {
		fmt.Fprintf(stderr, "help: %v\n", err)
		return 1
	}
	helpTopic := Topic{
		Name: "help", Summary: "Show help for a command", Args: "[command]",
		FlagUsages: func() (string, error) { return flags.FlagUsages(), nil },
	}
	flags.Usage = func() { detail(stdout, stderr, program, helpTopic) }
	if err := flags.Parse(args); err != nil {
		if err == pflag.ErrHelp {
			return 0
		}
		fmt.Fprintf(stderr, "help: %v\n", err)
		return 2
	}
	if err := config.Validate(flags, &opts); err != nil {
		fmt.Fprintf(stderr, "help: %v\n", err)
		return 2
	}

	if flags.NArg() > 1 || (opts.CommandsOnly && flags.NArg() != 0) {
		fmt.Fprintf(stderr, "Usage: %s help [--commands | command]\n", program)
		return 2
	}
	topics = append([]Topic{helpTopic}, topics...)
	if flags.NArg() == 0 {
		if opts.CommandsOnly {
			for _, topic := range topics {
				fmt.Fprintln(stdout, topic.Name)
			}
		} else {
			overview(stdout, program, topics)
		}
		return 0
	}
	for _, topic := range topics {
		if topic.Name == flags.Arg(0) {
			return detail(stdout, stderr, program, topic)
		}
	}
	fmt.Fprintf(stderr, "%s: unknown command %q\n\n", program, flags.Arg(0))
	overview(stderr, program, topics)
	return 2
}

func overview(w io.Writer, program string, topics []Topic) {
	fmt.Fprintf(w, "Usage: %s <command> [args]\n\nCommands:\n", program)
	for _, topic := range topics {
		fmt.Fprintf(w, "  %-12s %s\n", topic.Name, topic.Summary)
	}
}

func detail(stdout, stderr io.Writer, program string, topic Topic) int {
	var flags string
	if topic.FlagUsages != nil {
		var err error
		flags, err = topic.FlagUsages()
		if err != nil {
			fmt.Fprintf(stderr, "%s: %v\n", topic.Name, err)
			return 1
		}
	}
	fmt.Fprintf(stdout, "Usage: %s %s", program, topic.Name)
	if flags != "" {
		fmt.Fprint(stdout, " [flags]")
	}
	if topic.Args != "" {
		fmt.Fprintf(stdout, " %s", topic.Args)
	}
	fmt.Fprintf(stdout, "\n\n%s\n", topic.Summary)
	if flags != "" {
		fmt.Fprintf(stdout, "\nFlags:\n%s", flags)
	}
	return 0
}
