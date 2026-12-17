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

// cli holds the runtime dependencies and per-invocation state for one CLI run,
// keeping tests isolated and lazily reusing one authenticated HTTP client
// across multi-URL stdin streams.
type cli struct {
	apiBase     string
	newClient   func(context.Context) (*http.Client, error)
	client      *http.Client
	stdin       io.Reader
	stdout      io.Writer
	stderr      io.Writer
	stdinPiped  func() bool
	stderrIsTTY func() bool
	quiet       bool
}

func defaultCLI() *cli {
	return &cli{
		apiBase:     "https://searchconsole.googleapis.com",
		newClient:   credentialClient,
		stdin:       os.Stdin,
		stdout:      os.Stdout,
		stderr:      os.Stderr,
		stdinPiped:  defaultStdinPiped,
		stderrIsTTY: defaultStderrIsTTY,
	}
}

// defaultStdinPiped reports whether stdin is a pipe or redirected file rather
// than a character device. Checking ModeCharDevice == 0 intentionally excludes
// both interactive TTYs and /dev/null so forgetting a required URL argument in
// CI or tests exits 2 instead of silently reading zero lines.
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

var (
	// errHelp signals that a subcommand received -h/--help so run prints its usage.
	errHelp = errors.New("help")
	// errBrokenPipe signals that stdout closed downstream (e.g. piped to head).
	errBrokenPipe = errors.New("broken pipe")
)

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

func main() {
	os.Exit(defaultCLI().run(context.Background(), os.Args[1:]))
}

func (c *cli) run(ctx context.Context, args []string) int {
	gfs := c.newFlagSet("gsc")
	showVersion := gfs.Bool("version", false, "")
	if err := gfs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(c.stdout, usageText)
			return 0
		}
		fmt.Fprintf(c.stderr, "gsc: %v\n\n%s", err, usageText)
		return 2
	}
	if *showVersion {
		if gfs.NArg() != 0 {
			fmt.Fprintln(c.stderr, "gsc: version takes no arguments")
			return 2
		}
		fmt.Fprintln(c.stdout, resolveVersion())
		return 0
	}

	rest := gfs.Args()
	if len(rest) == 0 {
		fmt.Fprint(c.stderr, usageText)
		return 2
	}

	cmd, cmdArgs := rest[0], rest[1:]
	var err error
	switch cmd {
	case "sites":
		err = c.cmdSites(ctx, cmdArgs)
	case "sitemaps":
		err = c.cmdSitemaps(ctx, cmdArgs)
	case "query":
		err = c.cmdQuery(ctx, cmdArgs)
	case "inspect":
		err = c.cmdInspect(ctx, cmdArgs)
	case "version":
		err = c.cmdVersion(cmdArgs)
	case "help":
		err = c.cmdHelp(cmdArgs)
	default:
		fmt.Fprintf(c.stderr, "gsc: unknown command %q\n\n%s", cmd, usageText)
		return 2
	}

	if err != nil {
		if errors.Is(err, errHelp) {
			fmt.Fprint(c.stdout, commandUsages[cmd])
			return 0
		}
		if errors.Is(err, errBrokenPipe) {
			return 0
		}
		fmt.Fprintln(c.stderr, "gsc:", err)
		var ue usageError
		if errors.As(err, &ue) {
			return 2
		}
		return 1
	}
	return 0
}

func (c *cli) cmdVersion(args []string) error {
	pos, err := parseArgs(c.newFlagSet("version"), args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return errUsage("version: unexpected argument %q", pos[0])
	}
	fmt.Fprintln(c.stdout, resolveVersion())
	return nil
}

func (c *cli) cmdHelp(args []string) error {
	pos, err := parseArgs(c.newFlagSet("help"), args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		fmt.Fprint(c.stdout, usageText)
		return nil
	}
	if len(pos) > 1 {
		return errUsage("help: too many arguments")
	}
	u, ok := commandUsages[pos[0]]
	if !ok {
		return errUsage("help: unknown command %q", pos[0])
	}
	fmt.Fprint(c.stdout, u)
	return nil
}

func (c *cli) cmdSites(ctx context.Context, args []string) error {
	pos, err := parseArgs(c.newFlagSet("sites"), args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || pos[0] != "list" {
		return errUsage("usage: gsc sites list")
	}
	out, err := c.call(ctx, http.MethodGet, "/webmasters/v3/sites", nil)
	if err != nil {
		return err
	}
	return c.emit(out, false)
}

func (c *cli) cmdSitemaps(ctx context.Context, args []string) error {
	pos, err := parseArgs(c.newFlagSet("sitemaps"), args)
	if err != nil {
		return err
	}
	const usageMsg = "usage: gsc sitemaps list|submit|delete <property> [sitemap-url|-]"
	if len(pos) < 2 {
		return errUsage("%s", usageMsg)
	}
	sub, property := pos[0], pos[1]
	if strings.TrimSpace(property) == "" {
		return errUsage("sitemaps: property cannot be empty")
	}
	base := "/webmasters/v3/sites/" + url.PathEscape(property) + "/sitemaps"

	switch sub {
	case "list":
		if len(pos) != 2 {
			return errUsage("%s", usageMsg)
		}
		out, err := c.call(ctx, http.MethodGet, base, nil)
		if err != nil {
			return err
		}
		return c.emit(out, false)

	case "submit", "delete":
		method := http.MethodPut
		past := "submitted"
		if sub == "delete" {
			method = http.MethodDelete
			past = "deleted"
		}
		return c.forEachTarget(pos[2:], usageMsg, "sitemaps "+sub+": sitemap URL", func(sitemap string, streaming bool) error {
			if _, err := c.call(ctx, method, base+"/"+url.PathEscape(sitemap), nil); err != nil {
				if streaming {
					return fmt.Errorf("sitemaps %s %s: %w", sub, sitemap, err)
				}
				return err
			}
			if !c.quiet && c.stderrIsTTY() {
				fmt.Fprintf(c.stderr, "gsc: %s %s on %s\n", past, sitemap, property)
			}
			return nil
		})

	default:
		return errUsage("%s", usageMsg)
	}
}

// filterFlag collects repeated --filter values.
type filterFlag []string

func (f *filterFlag) String() string     { return strings.Join(*f, ",") }
func (f *filterFlag) Set(s string) error { *f = append(*f, s); return nil }

func (c *cli) cmdQuery(ctx context.Context, args []string) error {
	fs := c.newFlagSet("query")
	start := fs.String("start", "", "")
	end := fs.String("end", "", "")
	dimensions := fs.String("dimensions", "", "")
	searchType := fs.String("type", "web", "")
	limit := fs.Int("limit", 1000, "")
	startRow := fs.Int("start-row", 0, "")
	dataState := fs.String("data-state", "final", "")
	var filters filterFlag
	fs.Var(&filters, "filter", "")

	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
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
	out, err := c.call(ctx, http.MethodPost, path, body)
	if err != nil {
		return err
	}
	return c.emit(out, false)
}

func (c *cli) cmdInspect(ctx context.Context, args []string) error {
	pos, err := parseArgs(c.newFlagSet("inspect"), args)
	if err != nil {
		return err
	}
	const usageMsg = "usage: gsc inspect <property> [url|-]"
	if len(pos) < 1 {
		return errUsage("%s", usageMsg)
	}
	property := pos[0]
	if strings.TrimSpace(property) == "" {
		return errUsage("inspect: property cannot be empty")
	}
	return c.forEachTarget(pos[1:], usageMsg, "inspect: url", func(target string, streaming bool) error {
		out, err := c.call(ctx, http.MethodPost, "/v1/urlInspection/index:inspect", map[string]string{
			"siteUrl":       property,
			"inspectionUrl": target,
		})
		if err != nil {
			if streaming {
				return fmt.Errorf("inspect %s: %w", target, err)
			}
			return err
		}
		return c.emit(out, streaming)
	})
}

// forEachTarget runs fn on either one explicit target argument or each
// non-blank line from stdin when targetArgs is ["-"] or empty on piped stdin.
func (c *cli) forEachTarget(targetArgs []string, usageMsg, emptyPrefix string, fn func(target string, streaming bool) error) error {
	var fromStdin bool
	var single string
	switch len(targetArgs) {
	case 0:
		if !c.stdinPiped() {
			return errUsage("%s", usageMsg)
		}
		fromStdin = true
	case 1:
		if targetArgs[0] == "-" {
			fromStdin = true
		} else {
			if strings.TrimSpace(targetArgs[0]) == "" {
				return errUsage("%s cannot be empty", emptyPrefix)
			}
			single = targetArgs[0]
		}
	default:
		return errUsage("%s", usageMsg)
	}

	if !fromStdin {
		return fn(single, false)
	}

	sc := bufio.NewScanner(c.stdin)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if err := fn(line, true); err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("reading stdin: %w", err)
	}
	return nil
}

func (c *cli) newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	fs.BoolVar(&c.quiet, "q", c.quiet, "")
	fs.BoolVar(&c.quiet, "quiet", c.quiet, "")
	return fs
}

type boolFlag interface {
	IsBoolFlag() bool
}

// parseArgs parses flags interspersed with positional arguments, honoring "--"
// as end-of-options. Returns positional arguments, errHelp on -h/--help, or a
// usageError on invalid flag syntax.
//
// Arguments are partitioned into flagArgs and positional args before calling
// fs.Parse rather than looping fs.Parse, because fs.Parse consumes "--"
// identically whether it is the end-of-options terminator or the value of a
// preceding flag (such as "--start --").
func parseArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos, flagArgs []string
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
			return nil, errHelp
		}
		return nil, errUsage("%s: %v", fs.Name(), err)
	}
	return pos, nil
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

func (c *cli) call(ctx context.Context, method, path string, body any) ([]byte, error) {
	if c.client == nil {
		hc, err := c.newClient(ctx)
		if err != nil {
			return nil, err
		}
		c.client = hc
	}
	var payload io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		payload = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.apiBase+path, payload)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client.Do(req)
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

// emit writes trimmed response bytes followed by a newline to stdout. When
// compact is true (stdin NDJSON streaming), JSON is compacted onto one line.
// EPIPE is translated to errBrokenPipe so piped consumers can close stdout
// cleanly without triggering error output.
func (c *cli) emit(out []byte, compact bool) error {
	out = bytes.TrimSpace(out)
	if len(out) == 0 {
		return nil
	}
	var payload []byte
	if compact {
		var buf bytes.Buffer
		if err := json.Compact(&buf, out); err == nil {
			buf.WriteByte('\n')
			payload = buf.Bytes()
		}
	}
	if payload == nil {
		// Cap slice capacity to len so append allocates instead of mutating out's backing array.
		payload = append(out[:len(out):len(out)], '\n')
	}
	if _, err := c.stdout.Write(payload); err != nil {
		if errors.Is(err, syscall.EPIPE) {
			return errBrokenPipe
		}
		return err
	}
	return nil
}
