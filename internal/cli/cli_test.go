package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/jbrisbin/pairwithme/cmd/version"
	"github.com/jbrisbin/pairwithme/internal/cli"
)

func TestRun(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		code     int
		stdout   string
		stderr   string
		wantArgs []string
	}{
		{name: "no arguments", stdout: "Commands:"},
		{name: "help command", args: []string{"help"}, stdout: "sample"},
		{name: "root help flag", args: []string{"--help"}, stdout: "Commands:"},
		{name: "command help", args: []string{"help", "sample"}, stdout: "sample <value>"},
		{name: "command help flag", args: []string{"sample", "-h"}, stdout: "sample <value>"},
		{name: "help for help", args: []string{"help", "help"}, stdout: "--commands"},
		{name: "help help flag", args: []string{"help", "--help"}, stdout: "--commands"},
		{name: "unknown command", args: []string{"missing"}, code: 2, stderr: `unknown command "missing"`},
		{name: "unknown help topic", args: []string{"help", "missing"}, code: 2, stderr: `unknown command "missing"`},
		{name: "too many help arguments", args: []string{"help", "sample", "extra"}, code: 2, stderr: "help [--commands | command]"},
		{name: "invalid help flag value", args: []string{"help", "--commands=maybe"}, code: 2, stderr: "expected boolean"},
		{name: "dispatch", args: []string{"sample", "hello", "--flag"}, code: 7, wantArgs: []string{"hello", "--flag"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			calls := 0
			commands := []cli.Command{{
				Name: "sample", Summary: "A sample command", Args: "<value>",
				Run: func(ctx context.Context, args []string, _, _ io.Writer) int {
					calls++
					if ctx != t.Context() {
						t.Error("command did not receive the caller's context")
					}
					if !slices.Equal(args, tc.wantArgs) {
						t.Errorf("command got args %q, want %q", args, tc.wantArgs)
					}
					return 7
				},
			}}
			if got := cli.Run(t.Context(), tc.args, &stdout, &stderr, commands); got != tc.code {
				t.Errorf("exit code = %d, want %d", got, tc.code)
			}
			wantCalls := 0
			if tc.wantArgs != nil {
				wantCalls = 1
			}
			if calls != wantCalls {
				t.Errorf("command ran %d times, want %d", calls, wantCalls)
			}
			checkOutput(t, "stdout", stdout.String(), tc.stdout)
			checkOutput(t, "stderr", stderr.String(), tc.stderr)
		})
	}
}

func TestBoundFlags(t *testing.T) {
	commands := []cli.Command{{Name: "version", Run: version.Run, FlagUsages: version.FlagUsages}}
	run := func(args ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if code := cli.Run(t.Context(), args, &stdout, &stderr, commands); code != 0 || stderr.Len() != 0 {
			t.Fatalf("%v: exit code %d, stderr: %s", args, code, &stderr)
		}
		return stdout.String()
	}
	if got := run("help", "--commands"); got != "help\nversion\n" {
		t.Errorf("help --commands = %q", got)
	}
	plain := strings.TrimSpace(run("version"))
	var result struct{ Version string }
	if err := json.Unmarshal([]byte(run("version", "--json")), &result); err != nil || plain == "" || result.Version != plain {
		t.Errorf("version --json: got %+v, err %v; want version %q", result, err, plain)
	}
	for _, args := range [][]string{{"help", "version"}, {"version", "--help"}} {
		checkOutput(t, "stdout", run(args...), "--json")
	}
}

func checkOutput(t *testing.T, stream, got, want string) {
	t.Helper()
	if (want == "" && got != "") || !strings.Contains(got, want) {
		t.Errorf("%s = %q, want %q", stream, got, want)
	}
}
