package config

import (
	"reflect"
	"testing"

	"github.com/spf13/pflag"
)

func TestJSONMapFlags(t *testing.T) {
	type tier struct {
		Model string `json:"model"`
		Cap   int    `json:"maxOutputTokens"`
	}
	type configuration struct {
		Models   map[string]tier   `default:"{\"reasoning\":{\"model\":\"sol\",\"maxOutputTokens\":100}}" required:"true"`
		Commands map[string]string `default:"{\"spec\":\"reasoning\",\"implement\":\"fast\"}"`
	}
	var cfg, other configuration
	fs, fs2 := pflag.NewFlagSet("one", pflag.ContinueOnError), pflag.NewFlagSet("two", pflag.ContinueOnError)
	if err := Bind(fs, &cfg); err != nil {
		t.Fatal(err)
	}
	if err := Bind(fs2, &other); err != nil {
		t.Fatal(err)
	}
	if fs.Lookup("commands").DefValue != `{"implement":"fast","spec":"reasoning"}` {
		t.Fatal("defaults are not deterministic JSON")
	}
	if Validate(fs, &cfg) == nil {
		t.Fatal("required default treated as explicit")
	}
	for _, bad := range []string{`null`, `[]`, `1`, `"x"`, `{`, `{} {}`, `{"fast":"bad"}`, `{"fast":null}`, `{"fast":{"model":"m","maxOutputTokens":"1"}}`, `{"fast":{"model":"m","unknown":1}}`, `{"fast":{"model":null}}`} {
		before := cfg.Models
		if err := fs.Set("models", bad); err == nil {
			t.Fatalf("accepted %s", bad)
		}
		if !reflect.DeepEqual(before, cfg.Models) {
			t.Fatalf("mutated after %s", bad)
		}
	}
	if err := fs.Parse([]string{`--models={"fast":{"model":"luna","maxOutputTokens":30}}`, `--commands={"implement":"reasoning"}`}); err != nil {
		t.Fatal(err)
	}
	if err := Validate(fs, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Models) != 1 || cfg.Models["fast"].Cap != 30 || len(cfg.Commands) != 1 {
		t.Fatalf("maps not replaced: %+v", cfg)
	}
	if other.Models["reasoning"].Model != "sol" || len(other.Commands) != 2 {
		t.Fatal("independent instance mutated")
	}
	cfg.Models["fast"] = tier{Model: "changed"}
	if len(other.Models) != 1 {
		t.Fatal("shared map defaults")
	}
}

func TestMapBindFailureAtomicity(t *testing.T) {
	cfg := struct {
		Models  map[string]string `default:"{\"new\":\"value\"}"`
		Invalid int               `default:"bad"`
	}{Models: map[string]string{"old": "value"}}
	if err := Bind(pflag.NewFlagSet("", pflag.ContinueOnError), &cfg); err == nil {
		t.Fatal("accepted bad default")
	}
	if !reflect.DeepEqual(cfg.Models, map[string]string{"old": "value"}) {
		t.Fatal("bind mutated existing map")
	}
}
