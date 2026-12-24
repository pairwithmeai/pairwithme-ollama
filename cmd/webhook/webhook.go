// Package webhook implements the GitHub webhook server subcommand.
package webhook

import (
	"context"
	"fmt"
	"io"

	"github.com/jbrisbin/pairwithme/internal/config"
	"github.com/jbrisbin/pairwithme/internal/telemetry"
	"github.com/jbrisbin/pairwithme/internal/webhook"
	"github.com/spf13/pflag"
)

func newFlags(cfg *webhook.Config) (*pflag.FlagSet, error) {
	flags := pflag.NewFlagSet("webhook", pflag.ContinueOnError)
	return flags, config.Bind(flags, cfg)
}

// FlagUsages returns help text for the flags bound by Run.
func FlagUsages() (string, error) {
	flags, err := newFlags(new(webhook.Config))
	if err != nil {
		return "", err
	}
	return flags.FlagUsages(), nil
}

// Run starts the webhook service and waits for cancellation or a server error.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	var cfg webhook.Config
	flags, err := newFlags(&cfg)
	if err != nil {
		fmt.Fprintf(stderr, "webhook: %v\n", err)
		return 1
	}
	flags.SetOutput(stdout)
	if err := flags.Parse(args); err != nil {
		if err == pflag.ErrHelp {
			return 0
		}
		fmt.Fprintf(stderr, "webhook: %v\n", err)
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(stderr, "webhook: unexpected arguments")
		return 2
	}
	if err := config.Validate(flags, &cfg); err != nil {
		fmt.Fprintf(stderr, "webhook: %v\n", err)
		return 2
	}
	if ctx.Err() != nil {
		return 0
	}
	shutdown, err := telemetry.Start(ctx, "pairwithme-webhook", cfg.TraceProject, cfg.GCP.CredentialsFile)
	if err != nil {
		fmt.Fprintf(stderr, "webhook tracing: %v\n", err)
		return 1
	}
	defer shutdown()
	if err := webhook.New(cfg).Run(ctx); err != nil {
		fmt.Fprintf(stderr, "webhook: %v\n", err)
		return 1
	}
	return 0
}
