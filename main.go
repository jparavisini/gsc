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
// All commands print the raw API JSON response to stdout. Errors go to
// stderr with a non-zero exit.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime/debug"
	"strings"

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
	apiBase             = "https://searchconsole.googleapis.com"
	newClient           = credentialClient
	stdout    io.Writer = os.Stdout
)

const usageText = `gsc — Google Search Console CLI

Usage:
  gsc sites list
  gsc sitemaps list <property>
  gsc sitemaps submit <property> <sitemap-url>
  gsc sitemaps delete <property> <sitemap-url>
  gsc query <property> --start YYYY-MM-DD --end YYYY-MM-DD [flags]
  gsc inspect <property> <url>
  gsc version

Property is either a URL-prefix property ("https://example.com/") or a
domain property ("sc-domain:example.com"), exactly as shown in Search Console.

Query flags:
  --start        start date, YYYY-MM-DD (required)
  --end          end date, YYYY-MM-DD (required)
  --dimensions   comma-separated: query,page,country,device,date,searchAppearance
  --type         web|image|video|news|discover|googleNews (default web)
  --limit        max rows, up to 25000 (default 1000)
  --start-row    pagination offset (default 0)
  --data-state   final|all (default final)
  --filter       dimension:operator:expression, repeatable
                 e.g. --filter page:contains:/blog --filter country:equals:usa

Auth (service account JSON):
  GSC_CREDENTIALS_JSON    inline JSON (for CI secrets), or
  GSC_CREDENTIALS         path to JSON file, or
  GOOGLE_APPLICATION_CREDENTIALS

Output: raw API JSON on stdout. Errors on stderr, exit code 1.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usageText)
		os.Exit(2)
	}
	ctx := context.Background()
	var err error
	switch os.Args[1] {
	case "sites":
		err = cmdSites(ctx, os.Args[2:])
	case "sitemaps":
		err = cmdSitemaps(ctx, os.Args[2:])
	case "query":
		err = cmdQuery(ctx, os.Args[2:])
	case "inspect":
		err = cmdInspect(ctx, os.Args[2:])
	case "version", "--version":
		fmt.Println(resolveVersion())
	case "help", "-h", "--help":
		fmt.Print(usageText)
	default:
		fmt.Fprintf(os.Stderr, "gsc: unknown command %q\n\n%s", os.Args[1], usageText)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "gsc:", err)
		os.Exit(1)
	}
}

func cmdSites(ctx context.Context, args []string) error {
	if len(args) != 1 || args[0] != "list" {
		return fmt.Errorf("usage: gsc sites list")
	}
	out, err := call(ctx, http.MethodGet, "/webmasters/v3/sites", nil)
	if err != nil {
		return err
	}
	return emit(out)
}

func cmdSitemaps(ctx context.Context, args []string) error {
	usage := fmt.Errorf("usage: gsc sitemaps list|submit|delete <property> [sitemap-url]")
	if len(args) < 2 {
		return usage
	}
	sub, property := args[0], args[1]
	base := "/webmasters/v3/sites/" + url.PathEscape(property) + "/sitemaps"
	switch sub {
	case "list":
		if len(args) != 2 {
			return usage
		}
		out, err := call(ctx, http.MethodGet, base, nil)
		if err != nil {
			return err
		}
		return emit(out)
	case "submit", "delete":
		if len(args) != 3 {
			return usage
		}
		sitemap := args[2]
		method := http.MethodPut
		if sub == "delete" {
			method = http.MethodDelete
		}
		if _, err := call(ctx, method, base+"/"+url.PathEscape(sitemap), nil); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "gsc: %sd %s on %s\n", sub, sitemap, property)
		return nil
	default:
		return usage
	}
}

// filterFlag collects repeated --filter values.
type filterFlag []string

func (f *filterFlag) String() string     { return strings.Join(*f, ",") }
func (f *filterFlag) Set(s string) error { *f = append(*f, s); return nil }

func cmdQuery(ctx context.Context, args []string) error {
	if len(args) < 1 || strings.HasPrefix(args[0], "-") {
		return fmt.Errorf("usage: gsc query <property> --start YYYY-MM-DD --end YYYY-MM-DD [flags]")
	}
	property := args[0]

	fs := flag.NewFlagSet("query", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	start := fs.String("start", "", "start date YYYY-MM-DD (required)")
	end := fs.String("end", "", "end date YYYY-MM-DD (required)")
	dimensions := fs.String("dimensions", "", "comma-separated dimensions")
	searchType := fs.String("type", "web", "search type")
	limit := fs.Int("limit", 1000, "max rows (up to 25000)")
	startRow := fs.Int("start-row", 0, "pagination offset")
	dataState := fs.String("data-state", "final", "final|all")
	var filters filterFlag
	fs.Var(&filters, "filter", "dimension:operator:expression (repeatable)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *start == "" || *end == "" {
		return fmt.Errorf("query: --start and --end are required")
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
		body["dimensions"] = strings.Split(*dimensions, ",")
	}
	if len(filters) > 0 {
		var fl []map[string]string
		for _, f := range filters {
			parts := strings.SplitN(f, ":", 3)
			if len(parts) != 3 {
				return fmt.Errorf("query: bad --filter %q, want dimension:operator:expression", f)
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

func cmdInspect(ctx context.Context, args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("usage: gsc inspect <property> <url>")
	}
	body := map[string]string{
		"siteUrl":       args[0],
		"inspectionUrl": args[1],
	}
	out, err := call(ctx, http.MethodPost, "/v1/urlInspection/index:inspect", body)
	if err != nil {
		return err
	}
	return emit(out)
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
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%s %s: %s\n%s", method, path, resp.Status, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func emit(out []byte) error {
	out = bytes.TrimSpace(out)
	if len(out) == 0 {
		return nil
	}
	_, err := stdout.Write(append(out, '\n'))
	return err
}
