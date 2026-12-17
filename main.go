// gsc is a minimal CLI for the Google Search Console API.
//
// Authentication is a service account only. The service account's email must
// be added as a user on each Search Console property (Full permission is
// required for sitemap submit/delete).
//
// Credentials are resolved in order:
//  1. GSC_CREDENTIALS_JSON — inline service account JSON (for CI secrets)
//  2. GSC_CREDENTIALS — path to a service account JSON file
//  3. GOOGLE_APPLICATION_CREDENTIALS — path to a service account JSON file
//
// Data commands print raw API JSON to stdout (NDJSON when streaming URLs from
// stdin). Errors go to stderr with exit code 1 (runtime) or 2 (usage).
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

const scope = "https://www.googleapis.com/auth/webmasters"

// version is set at release time via -ldflags "-X main.version=...".
// For `go install` builds it falls back to the module version Go embeds.
var version = "dev"

func resolveVersion() string {
	if version != "dev" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return strings.TrimPrefix(info.Main.Version, "v")
	}
	return version
}

// Swapped out in tests.
var (
	apiBase               = "https://searchconsole.googleapis.com"
	newClient             = credentialClient
	stdin       io.Reader = os.Stdin
	stdout      io.Writer = os.Stdout
	stderr      io.Writer = os.Stderr
	stdinPiped            = defaultStdinPiped
	stderrIsTTY           = defaultStderrIsTTY
)

func defaultStdinPiped() bool {
	fi, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice == 0
}

func defaultStderrIsTTY() bool {
	fi, err := os.Stderr.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// usageError marks CLI syntax, flag, or argument validation errors (exit code 2).
type usageError struct {
	err error
}

func (e usageError) Error() string { return e.err.Error() }
func (e usageError) Unwrap() error { return e.err }

func errUsage(format string, args ...any) error {
	return usageError{err: fmt.Errorf(format, args...)}
}

// errBrokenPipe signals that stdout closed downstream (e.g. piped to head).
var errBrokenPipe = errors.New("broken pipe")

// Single source of truth for allowed query parameter values.
var (
	allowedDimensions       = []string{"query", "page", "country", "device", "date", "searchAppearance"}
	allowedFilterDimensions = []string{"query", "page", "country", "device", "searchAppearance"}
	allowedFilterOperators  = []string{"contains", "notContains", "equals", "notEquals", "includingRegex", "excludingRegex"}
	allowedSearchTypes      = []string{"web", "image", "video", "news", "discover", "googleNews"}
	allowedDataStates       = []string{"final", "all"}
)

const usageText = `gsc — Google Search Console CLI

Usage:
  gsc [flags] <command> [args]

Commands:
  sites list                                    List verified properties
  sitemaps list <property>                      List submitted sitemaps
  sitemaps submit <property> [sitemap-url|-]    Submit sitemap(s) (or read stdin)
  sitemaps delete <property> [sitemap-url|-]    Delete sitemap(s) (or read stdin)
  query <property> --start DATE --end DATE      Query search analytics
  inspect <property> [url|-]                    Inspect URL(s) (or read stdin)
  version                                       Print version
  help [command]                                Show help

Global flags:
  -q, --quiet    Suppress status messages on stderr
  -h, --help     Show help
  --version      Print version

Property is either a URL-prefix property ("https://example.com/") or a
domain property ("sc-domain:example.com"), exactly as shown in Search Console.

Auth (service account JSON):
  GSC_CREDENTIALS_JSON    inline JSON (for CI secrets), or
  GSC_CREDENTIALS         path to JSON file, or
  GOOGLE_APPLICATION_CREDENTIALS

Output: raw API JSON on stdout (NDJSON when streaming stdin).
Exit codes: 0 success, 1 runtime error, 2 usage error.
Run "gsc help <command>" or "gsc <command> --help" for command flags.
`

const sitesUsage = `Usage: gsc sites list

Lists all verified Search Console properties and permission levels.

Flags:
  -q, --quiet    Suppress status messages on stderr
  -h, --help     Show help
`

const sitemapsUsage = `Usage:
  gsc sitemaps list <property>
  gsc sitemaps submit <property> [sitemap-url|-]
  gsc sitemaps delete <property> [sitemap-url|-]

For submit and delete, pass "-" or pipe URLs on stdin (one per line) to
process multiple sitemaps in one authenticated session.

Flags:
  -q, --quiet    Suppress status messages on stderr
  -h, --help     Show help
`

var queryUsage = fmt.Sprintf(`Usage: gsc query <property> --start YYYY-MM-DD --end YYYY-MM-DD [flags]

Flags:
  --start        start date, YYYY-MM-DD (required)
  --end          end date, YYYY-MM-DD (required)
  --dimensions   comma-separated: %s
  --type         %s (default web)
  --limit        max rows, 1-25000 (default 1000)
  --start-row    pagination offset, >= 0 (default 0)
  --data-state   %s (default final)
  --filter       dimension:operator:expression, repeatable
                 dimensions: %s
                 operators: %s
                 e.g. --filter page:contains:/blog --filter country:equals:usa
  -q, --quiet    Suppress status messages on stderr
  -h, --help     Show help
`,
	strings.Join(allowedDimensions, ","),
	strings.Join(allowedSearchTypes, "|"),
	strings.Join(allowedDataStates, "|"),
	strings.Join(allowedFilterDimensions, "|"),
	strings.Join(allowedFilterOperators, "|"),
)

const inspectUsage = `Usage: gsc inspect <property> [url|-]

Checks Google index status for a URL. Pass "-" or pipe newline-delimited URLs
on stdin to stream compact NDJSON (one response per line).

Flags:
  -q, --quiet    Suppress status messages on stderr
  -h, --help     Show help
`

const versionUsage = `Usage: gsc version

Prints the gsc version.

Flags:
  -q, --quiet    Suppress status messages on stderr
  -h, --help     Show help
`

var commandUsages = map[string]string{
	"sites":    sitesUsage,
	"sitemaps": sitemapsUsage,
	"query":    queryUsage,
	"inspect":  inspectUsage,
	"version":  versionUsage,
	"help":     usageText,
}

type runOptions struct {
	quiet bool
}

func main() {
	os.Exit(run(context.Background(), os.Args[1:]))
}

func run(ctx context.Context, args []string) int {
	opts := runOptions{}

	// Parse leading global flags before the subcommand.
	for len(args) > 0 {
		arg := args[0]
		if arg == "--" {
			args = args[1:]
			break
		}
		switch arg {
		case "-h", "--help":
			fmt.Fprint(stdout, usageText)
			return 0
		case "--version":
			if len(args) > 1 {
				fmt.Fprintf(stderr, "gsc: version takes no arguments\n")
				return 2
			}
			fmt.Fprintln(stdout, resolveVersion())
			return 0
		case "-q", "--quiet":
			opts.quiet = true
			args = args[1:]
		default:
			if strings.HasPrefix(arg, "-") {
				fmt.Fprintf(stderr, "gsc: unknown flag %q\n\n%s", arg, usageText)
				return 2
			}
			goto dispatch
		}
	}

dispatch:
	if len(args) == 0 {
		fmt.Fprint(stderr, usageText)
		return 2
	}

	cmd, rest := args[0], args[1:]
	var err error
	switch cmd {
	case "sites":
		err = cmdSites(ctx, rest, opts)
	case "sitemaps":
		err = cmdSitemaps(ctx, rest, opts)
	case "query":
		err = cmdQuery(ctx, rest, opts)
	case "inspect":
		err = cmdInspect(ctx, rest, opts)
	case "version":
		err = cmdVersion(rest, opts)
	case "help":
		err = cmdHelp(rest, opts)
	default:
		fmt.Fprintf(stderr, "gsc: unknown command %q\n\n%s", cmd, usageText)
		return 2
	}

	if err != nil {
		if errors.Is(err, errBrokenPipe) {
			return 0
		}
		fmt.Fprintln(stderr, "gsc:", err)
		var ue usageError
		if errors.As(err, &ue) {
			return 2
		}
		return 1
	}
	return 0
}

func cmdVersion(args []string, opts runOptions) error {
	fs := newFlagSet("version", &opts.quiet)
	pos, help, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if help {
		fmt.Fprint(stdout, versionUsage)
		return nil
	}
	if len(pos) != 0 {
		return errUsage("version: unexpected argument %q", pos[0])
	}
	fmt.Fprintln(stdout, resolveVersion())
	return nil
}

func cmdHelp(args []string, opts runOptions) error {
	fs := newFlagSet("help", &opts.quiet)
	pos, help, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if help || len(pos) == 0 {
		fmt.Fprint(stdout, usageText)
		return nil
	}
	if len(pos) > 1 {
		return errUsage("help: too many arguments")
	}
	u, ok := commandUsages[pos[0]]
	if !ok {
		return errUsage("help: unknown command %q", pos[0])
	}
	fmt.Fprint(stdout, u)
	return nil
}

func cmdSites(ctx context.Context, args []string, opts runOptions) error {
	fs := newFlagSet("sites", &opts.quiet)
	pos, help, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if help {
		fmt.Fprint(stdout, sitesUsage)
		return nil
	}
	if len(pos) != 1 || pos[0] != "list" {
		return errUsage("usage: gsc sites list")
	}
	out, err := call(ctx, http.MethodGet, "/webmasters/v3/sites", nil)
	if err != nil {
		return err
	}
	return emit(out)
}

func cmdSitemaps(ctx context.Context, args []string, opts runOptions) error {
	fs := newFlagSet("sitemaps", &opts.quiet)
	pos, help, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if help {
		fmt.Fprint(stdout, sitemapsUsage)
		return nil
	}
	usage := errUsage("usage: gsc sitemaps list|submit|delete <property> [sitemap-url|-]")
	if len(pos) < 2 {
		return usage
	}
	sub, property := pos[0], pos[1]
	if strings.TrimSpace(property) == "" {
		return errUsage("sitemaps: property cannot be empty")
	}
	base := "/webmasters/v3/sites/" + url.PathEscape(property) + "/sitemaps"

	switch sub {
	case "list":
		if len(pos) != 2 {
			return usage
		}
		out, err := call(ctx, http.MethodGet, base, nil)
		if err != nil {
			return err
		}
		return emit(out)

	case "submit", "delete":
		var fromStdin bool
		var singleSitemap string
		switch len(pos) {
		case 2:
			if !stdinPiped() {
				return usage
			}
			fromStdin = true
		case 3:
			if pos[2] == "-" {
				fromStdin = true
			} else {
				if strings.TrimSpace(pos[2]) == "" {
					return errUsage("sitemaps %s: sitemap URL cannot be empty", sub)
				}
				singleSitemap = pos[2]
			}
		default:
			return usage
		}

		method := http.MethodPut
		past := "submitted"
		if sub == "delete" {
			method = http.MethodDelete
			past = "deleted"
		}

		submitOne := func(c *http.Client, sitemap string) error {
			if _, err := doCall(ctx, c, method, base+"/"+url.PathEscape(sitemap), nil); err != nil {
				return err
			}
			if !opts.quiet && stderrIsTTY() {
				fmt.Fprintf(stderr, "gsc: %s %s on %s\n", past, sitemap, property)
			}
			return nil
		}

		if !fromStdin {
			c, err := newClient(ctx)
			if err != nil {
				return err
			}
			return submitOne(c, singleSitemap)
		}

		var c *http.Client
		return forEachStdinLine(func(sitemap string) error {
			if c == nil {
				var err error
				c, err = newClient(ctx)
				if err != nil {
					return err
				}
			}
			if err := submitOne(c, sitemap); err != nil {
				return fmt.Errorf("sitemaps %s %s: %w", sub, sitemap, err)
			}
			return nil
		})

	default:
		return usage
	}
}

// filterFlag collects repeated --filter values.
type filterFlag []string

func (f *filterFlag) String() string     { return strings.Join(*f, ",") }
func (f *filterFlag) Set(s string) error { *f = append(*f, s); return nil }

func cmdQuery(ctx context.Context, args []string, opts runOptions) error {
	fs := newFlagSet("query", &opts.quiet)
	start := fs.String("start", "", "")
	end := fs.String("end", "", "")
	dimensions := fs.String("dimensions", "", "")
	searchType := fs.String("type", "web", "")
	limit := fs.Int("limit", 1000, "")
	startRow := fs.Int("start-row", 0, "")
	dataState := fs.String("data-state", "final", "")
	var filters filterFlag
	fs.Var(&filters, "filter", "")

	pos, help, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if help {
		fmt.Fprint(stdout, queryUsage)
		return nil
	}
	if len(pos) == 0 {
		return errUsage("usage: gsc query <property> --start YYYY-MM-DD --end YYYY-MM-DD [flags]")
	}
	if len(pos) > 1 {
		return errUsage("query: unexpected argument %q", pos[1])
	}
	property := pos[0]
	if strings.TrimSpace(property) == "" {
		return errUsage("query: property cannot be empty")
	}

	if *start == "" || *end == "" {
		return errUsage("query: --start and --end are required")
	}
	startTime, err := time.Parse("2006-01-02", *start)
	if err != nil {
		return errUsage("query: invalid --start %q, want YYYY-MM-DD", *start)
	}
	endTime, err := time.Parse("2006-01-02", *end)
	if err != nil {
		return errUsage("query: invalid --end %q, want YYYY-MM-DD", *end)
	}
	if startTime.After(endTime) {
		return errUsage("query: --start %s is after --end %s", *start, *end)
	}
	if !slices.Contains(allowedSearchTypes, *searchType) {
		return errUsage("query: invalid --type %q, want %s", *searchType, strings.Join(allowedSearchTypes, "|"))
	}
	if *limit < 1 || *limit > 25000 {
		return errUsage("query: --limit must be between 1 and 25000, got %d", *limit)
	}
	if *startRow < 0 {
		return errUsage("query: --start-row must be >= 0, got %d", *startRow)
	}
	if !slices.Contains(allowedDataStates, *dataState) {
		return errUsage("query: invalid --data-state %q, want %s", *dataState, strings.Join(allowedDataStates, "|"))
	}

	body := map[string]any{
		"startDate": *start,
		"endDate":   *end,
		"type":      *searchType,
		"rowLimit":  *limit,
		"startRow":  *startRow,
		"dataState": *dataState,
	}
	if *dimensions != "" {
		dims := strings.Split(*dimensions, ",")
		for _, d := range dims {
			if !slices.Contains(allowedDimensions, d) {
				return errUsage("query: invalid dimension %q, want %s", d, strings.Join(allowedDimensions, ","))
			}
		}
		body["dimensions"] = dims
	}
	if len(filters) > 0 {
		var fl []map[string]string
		for _, f := range filters {
			parts := strings.SplitN(f, ":", 3)
			if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
				return errUsage("query: bad --filter %q, want dimension:operator:expression", f)
			}
			if !slices.Contains(allowedFilterDimensions, parts[0]) {
				return errUsage("query: invalid --filter dimension %q, want %s", parts[0], strings.Join(allowedFilterDimensions, "|"))
			}
			if !slices.Contains(allowedFilterOperators, parts[1]) {
				return errUsage("query: invalid --filter operator %q, want %s", parts[1], strings.Join(allowedFilterOperators, "|"))
			}
			fl = append(fl, map[string]string{
				"dimension":  parts[0],
				"operator":   parts[1],
				"expression": parts[2],
			})
		}
		body["dimensionFilterGroups"] = []map[string]any{{"filters": fl}}
	}

	path := "/webmasters/v3/sites/" + url.PathEscape(property) + "/searchAnalytics/query"
	out, err := call(ctx, http.MethodPost, path, body)
	if err != nil {
		return err
	}
	return emit(out)
}

func cmdInspect(ctx context.Context, args []string, opts runOptions) error {
	fs := newFlagSet("inspect", &opts.quiet)
	pos, help, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if help {
		fmt.Fprint(stdout, inspectUsage)
		return nil
	}

	var property string
	var fromStdin bool
	var singleURL string
	switch len(pos) {
	case 1:
		if !stdinPiped() {
			return errUsage("usage: gsc inspect <property> [url|-]")
		}
		property = pos[0]
		fromStdin = true
	case 2:
		property = pos[0]
		if pos[1] == "-" {
			fromStdin = true
		} else {
			if strings.TrimSpace(pos[1]) == "" {
				return errUsage("inspect: url cannot be empty")
			}
			singleURL = pos[1]
		}
	default:
		return errUsage("usage: gsc inspect <property> [url|-]")
	}
	if strings.TrimSpace(property) == "" {
		return errUsage("inspect: property cannot be empty")
	}

	inspectOne := func(c *http.Client, target string) ([]byte, error) {
		body := map[string]string{
			"siteUrl":       property,
			"inspectionUrl": target,
		}
		return doCall(ctx, c, http.MethodPost, "/v1/urlInspection/index:inspect", body)
	}

	if !fromStdin {
		c, err := newClient(ctx)
		if err != nil {
			return err
		}
		out, err := inspectOne(c, singleURL)
		if err != nil {
			return err
		}
		return emit(out)
	}

	var c *http.Client
	return forEachStdinLine(func(target string) error {
		if c == nil {
			var err error
			c, err = newClient(ctx)
			if err != nil {
				return err
			}
		}
		out, err := inspectOne(c, target)
		if err != nil {
			return fmt.Errorf("inspect %s: %w", target, err)
		}
		return emitCompact(out)
	})
}

func newFlagSet(name string, quiet *bool) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	if quiet != nil {
		fs.BoolVar(quiet, "q", *quiet, "suppress status messages on stderr")
		fs.BoolVar(quiet, "quiet", *quiet, "suppress status messages on stderr")
	}
	return fs
}

type boolFlag interface {
	IsBoolFlag() bool
}

// parseArgs parses flags interspersed with positional arguments, honoring "--"
// as end-of-options. Returns positional arguments, whether help was requested,
// or a usageError on invalid flag syntax.
func parseArgs(fs *flag.FlagSet, args []string) (pos []string, help bool, err error) {
	var flagArgs []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if arg == "-" || !strings.HasPrefix(arg, "-") {
			pos = append(pos, arg)
			continue
		}
		if strings.HasPrefix(arg, "---") {
			flagArgs = append(flagArgs, arg)
			continue
		}
		spec := strings.TrimPrefix(arg, "--")
		if spec == arg {
			spec = strings.TrimPrefix(arg, "-")
		}
		if strings.Contains(spec, "=") {
			flagArgs = append(flagArgs, arg)
			continue
		}
		f := fs.Lookup(spec)
		if f == nil {
			flagArgs = append(flagArgs, arg)
			continue
		}
		flagArgs = append(flagArgs, arg)
		if bf, ok := f.Value.(boolFlag); !ok || !bf.IsBoolFlag() {
			if i+1 < len(args) {
				i++
				flagArgs = append(flagArgs, args[i])
			}
		}
	}
	if err := fs.Parse(flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil, true, nil
		}
		return nil, false, errUsage("%s: %v", fs.Name(), err)
	}
	return pos, false, nil
}

func forEachStdinLine(fn func(line string) error) error {
	sc := bufio.NewScanner(stdin)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if err := fn(line); err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("reading stdin: %w", err)
	}
	return nil
}

func credentialClient(ctx context.Context) (*http.Client, error) {
	var data []byte
	if inline := os.Getenv("GSC_CREDENTIALS_JSON"); inline != "" {
		data = []byte(inline)
	} else {
		path := os.Getenv("GSC_CREDENTIALS")
		if path == "" {
			path = os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")
		}
		if path == "" {
			return nil, fmt.Errorf("no credentials: set GSC_CREDENTIALS_JSON (inline service account JSON), GSC_CREDENTIALS, or GOOGLE_APPLICATION_CREDENTIALS (path to JSON file)")
		}
		var err error
		data, err = os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("reading credentials: %w", err)
		}
	}
	creds, err := google.CredentialsFromJSON(ctx, data, scope)
	if err != nil {
		return nil, fmt.Errorf("parsing credentials: %w", err)
	}
	return oauth2.NewClient(ctx, creds.TokenSource), nil
}

func call(ctx context.Context, method, path string, body any) ([]byte, error) {
	c, err := newClient(ctx)
	if err != nil {
		return nil, err
	}
	return doCall(ctx, c, method, path, body)
}

func doCall(ctx context.Context, c *http.Client, method, path string, body any) ([]byte, error) {
	var payload io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		payload = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, apiBase+path, payload)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			return nil, fmt.Errorf("%s %s: %s", method, path, resp.Status)
		}
		return nil, fmt.Errorf("%s %s: %s\n%s", method, path, resp.Status, msg)
	}
	return out, nil
}

func emit(out []byte) error {
	out = bytes.TrimSpace(out)
	if len(out) == 0 {
		return nil
	}
	return writeStdout(append(out[:len(out):len(out)], '\n'))
}

func emitCompact(out []byte) error {
	out = bytes.TrimSpace(out)
	if len(out) == 0 {
		return nil
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, out); err != nil {
		return emit(out)
	}
	buf.WriteByte('\n')
	return writeStdout(buf.Bytes())
}

func writeStdout(b []byte) error {
	_, err := stdout.Write(b)
	if errors.Is(err, syscall.EPIPE) {
		return errBrokenPipe
	}
	return err
}
