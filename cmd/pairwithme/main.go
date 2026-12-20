package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/jbrisbin/pairwithme/cmd/version"
	"github.com/jbrisbin/pairwithme/cmd/webhook"
	"github.com/jbrisbin/pairwithme/cmd/worker"
	"github.com/jbrisbin/pairwithme/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cli.Run(ctx, os.Args[1:], os.Stdout, os.Stderr, []cli.Command{
		{
			Name: "version", Summary: "Print the executable version",
			FlagUsages: version.FlagUsages, Run: version.Run,
		},
		{
			Name: "webhook", Summary: "Run the GitHub webhook server",
			FlagUsages: webhook.FlagUsages, Run: webhook.Run,
		},
		{
			Name: "worker", Summary: "Consume Pub/Sub requests and launch gVisor sandboxes",
			FlagUsages: worker.FlagUsages, Run: worker.Run,
		},
	})
	stop()
	os.Exit(code)
}
