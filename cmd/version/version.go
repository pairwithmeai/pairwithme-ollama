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
	JSON     bool `config:"json" default:"false" usage:"Print the version as JSON"`
	Verbose  bool `config:"verbose" default:"false" usage:"Print additional build metadata"`
}

// Metadata holds verbose build information.
type Metadata struct {
	GoVersion   string `json:"go_version"`
	Revision    string `json:"revision"`
	Modified    bool   `json:"modified"`
}

func buildFlags(opts *options) (*pflag.FlagSet, error) {
	flags := pflag.NewFlagSet("version", pflag.ContinueOnError)
	return flags, config.Bind(flags, opts)
}

// FlagUsages returns help text for the flags bound by Run.
func FlagUsages() (string, error) {
	flags, err := buildFlags(new(options))
	if err != nil {
		return "", err
	}
	return flags.FlagUsages(), nil
}

// Run prints the module version, or dev for an unversioned local build.
func Run(_ context.Context, args []string, stdout, stderr io.Writer) int {
	var opts options
	flags, err := buildFlags(&opts)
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

	var version string
	var metadata *Metadata

	info, ok := debug.ReadBuildInfo()
	if !ok {
		fmt.Fprintf(stderr, "version: failed to read build info\n")
		return 1
	}

	// Base version (required for both plain and JSON output)
	if info.Main.Version != "" && info.Main.Version != "(devel)" {
		version = info.Main.Version
	} else {
		version = "dev"
	}

	if opts.Verbose {
		// Build metadata only available for built binaries, not for current development builds
		goVersion := info.GoVersion
		revision := version // Use the version as revision; may be empty or "dev" for local builds

		modified := false
		// Check for modification stamp in build settings (set by Go during build if source was modified)
		for _, s := range info.Settings {
			if s.Key == "modified" && s.Value == "true" {
				modified = true
			}
		}

		metadata = &Metadata{
			GoVersion:   goVersion,
			Revision:    revision,
			Modified:    modified,
		}

		if opts.JSON {
			err = json.NewEncoder(stdout).Encode(struct {
				Version  string   `json:"version"`
				Metadata *Metadata `json:"metadata"`
			}{
				Version:  version,
				Metadata: metadata,
			})
		} else {
			fmt.Fprintln(stdout, version)
			fmt.Fprintf(stdout, "go_version %s\n", goVersion)
			fmt.Fprintf(stdout, "revision %q\n", revision)
			if modified {
				fmt.Fprintln(stdout, "modified true")
			} else {
				fmt.Fprintln(stdout, "modified false")
			}
		}
	} else {
		if opts.JSON {
			err = json.NewEncoder(stdout).Encode(struct {
				Version string `json:"version"`
			}{Version: version})
		} else {
			_, err = fmt.Fprintln(stdout, version)
		}
	}

	if err != nil {
		fmt.Fprintf(stderr, "version: %v\n", err)
		return 1
	}
	return 0
}
