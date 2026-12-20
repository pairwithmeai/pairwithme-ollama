// Package version implements the version subcommand.
package version

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"runtime/debug"

	"github.com/jbrisbin/pairwithme/internal/config"
	"github.com/spf13/pflag"
)

type options struct {
	JSON bool `config:"json" default:"false" usage:"Print the version as JSON"`
}

func newFlags(opts *options) (*pflag.FlagSet, error) {
	flags := pflag.NewFlagSet("version", pflag.ContinueOnError)
	return flags, config.Bind(flags, opts)
}

// FlagUsages returns help text for the flags bound by Run.
func FlagUsages() (string, error) {
	flags, err := newFlags(new(options))
	if err != nil {
		return "", err
	}
	return flags.FlagUsages(), nil
}

// Run prints the module version, or dev for an unversioned local build.
func Run(_ context.Context, args []string, stdout, stderr io.Writer) int {
	var opts options
	flags, err := newFlags(&opts)
	if err != nil {
		fmt.Fprintf(stderr, "version: %v\n", err)
		return 1
	}
	flags.SetOutput(stdout)
	if err := flags.Parse(args); err != nil {
		if err == pflag.ErrHelp {
			return 0
		}
		fmt.Fprintf(stderr, "version: %v\n", err)
		return 2
	}
	if err := config.Validate(flags, &opts); err != nil {
		fmt.Fprintf(stderr, "version: %v\n", err)
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(stderr, "version: unexpected arguments")
		return 2
	}

	version := "dev"
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		version = info.Main.Version
	}
	if opts.JSON {
		err = json.NewEncoder(stdout).Encode(struct {
			Version string `json:"version"`
		}{Version: version})
	} else {
		_, err = fmt.Fprintln(stdout, version)
	}
	if err != nil {
		fmt.Fprintf(stderr, "version: %v\n", err)
		return 1
	}
	return 0
}
