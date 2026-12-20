package config

import (
	"strings"
	"testing"
	"time"

	"github.com/spf13/pflag"
)

func TestBindParseValidate(t *testing.T) {
	type nested struct {
		AppID int64  `required:"true" default:"42"`
		Key   string `secret:"true" default:"private"`
	}
	cfg := struct {
		GitHub  *nested
		Name    string `default:"demo" usage:"Display name"`
		Enabled bool
		Count   int
		Ratio   float64
		Timeout time.Duration `default:"5s"`
		Labels  []string
	}{}
	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	if err := Bind(fs, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.GitHub == nil || cfg.GitHub.AppID != 42 || cfg.Timeout != 5*time.Second {
		t.Fatalf("defaults not applied: %+v", cfg)
	}
	if err := Validate(fs, &cfg); err == nil || !strings.Contains(err.Error(), "--git-hub.app-id") {
		t.Fatalf("required default must need explicit flag: %v", err)
	}
	if err := fs.Parse([]string{"--git-hub.app-id=0", "--enabled", "--count=-3", "--ratio=1.25", "--timeout=2m", "--labels=a,b", "--name=changed"}); err != nil {
		t.Fatal(err)
	}
	if err := Validate(fs, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.GitHub.AppID != 0 || !cfg.Enabled || cfg.Count != -3 || cfg.Ratio != 1.25 || cfg.Timeout != 2*time.Minute || cfg.Name != "changed" || strings.Join(cfg.Labels, ",") != "a,b" {
		t.Fatalf("incorrect parsed config: %+v", cfg)
	}
	if strings.Contains(fs.FlagUsages(), "private") || strings.Contains(fs.Lookup("git-hub.key").Value.String(), "private") {
		t.Fatal("secret exposed")
	}
}
func TestSchemaErrors(t *testing.T) {
	cases := []struct {
		name   string
		target any
	}{
		{"nil", nil}, {"value", struct{}{}}, {"nil pointer", (*struct{})(nil)},
		{"unsupported", &struct{ N uint }{}}, {"bad default", &struct {
			N int `default:"bad"`
		}{}},
		{"duplicate", &struct {
			A string `config:"same"`
			B string `config:"same"`
		}{}},
		{"bad name", &struct {
			A string `config:"bad.name"`
		}{}},
		{"bad tag", &struct {
			A string `required:"maybe"`
		}{}},
		{"private", &struct{ a string }{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
			if err := Bind(fs, tc.target); err == nil {
				t.Fatal("expected schema error")
			}
			if fs.NFlag() != 0 || fs.HasFlags() {
				t.Fatal("partial flag registration")
			}
		})
	}
	type recursive struct{ Child *recursive }
	if err := Bind(pflag.NewFlagSet("", pflag.ContinueOnError), &recursive{}); err == nil {
		t.Fatal("recursive schema accepted")
	}
}
func TestInvalidInputs(t *testing.T) {
	for _, arg := range []string{"--count=no", "--timeout=no", "--unknown=x"} {
		t.Run(arg, func(t *testing.T) {
			cfg := struct {
				Count   int
				Timeout time.Duration
			}{}
			fs := pflag.NewFlagSet("", pflag.ContinueOnError)
			if err := Bind(fs, &cfg); err != nil {
				t.Fatal(err)
			}
			if err := fs.Parse([]string{arg}); err == nil {
				t.Fatal("expected parse error")
			}
		})
	}
}
func TestBindFailureDoesNotMutateTarget(t *testing.T) {
	type child struct {
		Value string `default:"new"`
	}
	c := &child{Value: "old"}
	cfg := struct {
		Child   *child
		Invalid int `default:"bad"`
	}{Child: c}
	if err := Bind(pflag.NewFlagSet("", pflag.ContinueOnError), &cfg); err == nil {
		t.Fatal("expected error")
	}
	if cfg.Child != c || c.Value != "old" {
		t.Fatal("failed bind changed target")
	}
}
func TestExplicitNamesAndExistingFlags(t *testing.T) {
	cfg := struct {
		GitHub struct {
			AppID int64 `config:"app-id"`
		} `config:"github"`
		Ignored chan int `config:"-"`
	}{}
	fs := pflag.NewFlagSet("", pflag.ContinueOnError)
	if err := Bind(fs, &cfg); err != nil {
		t.Fatal(err)
	}
	if fs.Lookup("github.app-id") == nil {
		t.Fatal("explicit nested name missing")
	}
	if err := Bind(fs, &cfg); err == nil {
		t.Fatal("existing flag collision accepted")
	}
}
