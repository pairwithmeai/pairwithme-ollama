# Configuration binding

`Bind(flags, &cfg)` registers exported fields on a pflag flag set and applies defaults. Parse with Cobra or pflag, then call `Validate(flags, &cfg)` before using the configuration. Bind once per target and flag set.

Supported values are string, bool, int, int64, float64, time.Duration, and []string. Nested structs and pointers to structs produce dot-separated flag paths; nil nested pointers are allocated during binding. Recursive struct schemas are rejected.

Field tags:

| Tag | Meaning |
| --- | --- |
| `config:"github"` | Override the kebab-case field name; `config:"-"` skips a field |
| `default:"8080"` | Set a typed default during binding |
| `required:"true"` | Require explicit flag presence, even with a default |
| `usage:"Listener port"` | Set flag help text |
| `secret:"true"` | Hide the value and default in flag help/value formatting |

Names must be lowercase kebab-case segments. For example, `GitHub` becomes `git-hub`; use `config:"github"` when that spelling is preferred. Metadata for defaults, required presence, and secrecy belongs on leaf fields. Untagged exported fields are included. Unexported fields must be skipped explicitly.

String slices use CSV syntax; each occurrence replaces the slice. Boolean flags support `--enabled` and `--enabled=false`. Required flags check presence, so explicitly supplied empty strings, false, and zero satisfy the requirement. Domain-specific validation belongs to the consuming command or service.

Schema errors and default-validation errors omit values. Secret tags redact help and value formatting, but pflag's own parse errors can quote supplied command-line arguments. Pass secret file paths or Secret Manager references, as established by the project baseline; do not pass credentials on the command line or log raw arguments/parse errors containing credentials. This package does not load files, resolve secrets, read environment variables, or parse configuration files.
