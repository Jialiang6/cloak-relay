package cli

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"cloakrelay/internal/config"
)

func Run(rawArgs []string, version string) int {
	args, err := hoistGlobalFlags(rawArgs)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if len(args) == 0 {
		printUsage(os.Stdout)
		return 0
	}
	command, cmdArgs := args[0], args[1:]
	switch command {
	case "help", "-h", "--help":
		printUsage(os.Stdout)
		return 0
	case "version", "--version", "-v":
		fmt.Println("cloakrelay " + version)
		return 0
	case "init":
		return cmdInit(cmdArgs)
	case "serve":
		return cmdServe(cmdArgs, version)
	case "check":
		return cmdCheck(cmdArgs)
	case "status":
		return cmdStatus(cmdArgs)
	case "reload":
		return cmdReload(cmdArgs)
	case "password":
		return cmdPassword(cmdArgs)
	case "use":
		return cmdUse(cmdArgs)
	case "upstream":
		return cmdUpstream(cmdArgs)
	case "genpass":
		return cmdGenpass(cmdArgs)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", command)
		printUsage(os.Stderr)
		return 2
	}
}

// hoistGlobalFlags accepts -c/--config before the subcommand by moving those
// flags to the end of the argument list, where each command's splitConfig
// already knows how to extract them.
func hoistGlobalFlags(args []string) ([]string, error) {
	var leading []string
	for len(args) > 0 {
		a := args[0]
		switch {
		case a == "-c" || a == "--config":
			if len(args) < 2 {
				return nil, fmt.Errorf("%s requires a path", a)
			}
			leading = append(leading, a, args[1])
			args = args[2:]
		case strings.HasPrefix(a, "--config=") || strings.HasPrefix(a, "-c="):
			leading = append(leading, a)
			args = args[1:]
		default:
			if len(leading) == 0 {
				return args, nil
			}
			return append(append([]string{}, args...), leading...), nil
		}
	}
	return nil, nil
}

func printUsage(w io.Writer) {
	fmt.Fprint(w, `CloakRelay - hide real upstream proxy credentials behind one shared password

Usage:
  cloakrelay <command> [flags]

Commands:
  init        Create cloakrelay.yaml with a generated shared password and admin token
  serve       Run the relay (proxy + local admin API + config hot reload)
  check       Validate the config file and print a redacted summary
  status      Show the running relay's status
  reload      Reload the config file now
  password    Hot-rotate the shared proxy password ("password [new]")
  use         Hot-switch the active upstream
  upstream    Manage named upstreams: list | add | remove | test
  genpass     Generate a strong password
  version     Print the version

Global flag:
  -c, --config PATH   Config file (default: $CLOAKRELAY_CONFIG or cloakrelay.yaml)

Examples:
  cloakrelay init
  cloakrelay init --upstream http://realuser:realpass@10.0.0.1:3128
  cloakrelay serve
  cloakrelay use backup
  cloakrelay password
  cloakrelay upstream add backup --address 10.0.0.2:3128 --username u --password p
  cloakrelay upstream test corp
`)
}

// splitConfig pulls the global config flag out of the argument list so it may
// appear before or after the subcommand.
func splitConfig(args []string) (cfgPath string, rest []string) {
	rest = make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-c" || a == "--config":
			if i+1 < len(args) {
				cfgPath = args[i+1]
				i++
			} else {
				rest = append(rest, a)
			}
		case strings.HasPrefix(a, "--config="):
			cfgPath = strings.TrimPrefix(a, "--config=")
		case strings.HasPrefix(a, "-c="):
			cfgPath = strings.TrimPrefix(a, "-c=")
		default:
			rest = append(rest, a)
		}
	}
	return cfgPath, rest
}

func resolveConfig(path string) string {
	if path != "" {
		return path
	}
	if env := os.Getenv("CLOAKRELAY_CONFIG"); env != "" {
		return env
	}
	return "cloakrelay.yaml"
}

func loadConfig(path string) (*config.Config, error) {
	cfg, _, err := config.Load(path)
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", path, err)
	}
	return cfg, nil
}

// parseFlexible reorders arguments so flags may appear before or after
// positional arguments. valueFlags names flags that consume the next argument.
func parseFlexible(fs *flag.FlagSet, args []string, valueFlags map[string]bool) error {
	var flags, positional []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			flags = append(flags, a)
			name := a
			if eq := strings.IndexByte(a, '='); eq >= 0 {
				name = a[:eq]
				continue
			}
			if valueFlags[name] && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
		} else {
			positional = append(positional, a)
		}
	}
	return fs.Parse(append(flags, positional...))
}

func randomString(n int) (string, error) {
	if n < 1 {
		return "", errors.New("length must be positive")
	}
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	s := base64.RawURLEncoding.EncodeToString(b)
	if len(s) < n {
		return "", errors.New("password generation failed")
	}
	return s[:n], nil
}

func printWarnings(w io.Writer, cfg config.Config) {
	for _, warning := range cfg.Warnings() {
		fmt.Fprintln(w, "warning: "+warning)
	}
}

func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	return fs
}
