package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
)

type testHarness struct {
	cli         *cli
	srv         *httptest.Server
	stdout      *bytes.Buffer
	stderr      *bytes.Buffer
	clientCalls int
}

// withHarness builds an isolated cli instance backed by a test server (when
// handler != nil) with non-TTY/non-piped defaults and no global state mutation.
func withHarness(t *testing.T, handler http.HandlerFunc) *testHarness {
	t.Helper()
	h := &testHarness{
		stdout: &bytes.Buffer{},
		stderr: &bytes.Buffer{},
	}
	h.cli = &cli{
		stdin:       strings.NewReader(""),
		stdout:      h.stdout,
		stderr:      h.stderr,
		stdinPiped:  func() bool { return false },
		stderrIsTTY: func() bool { return false },
	}
	if handler != nil {
		h.srv = httptest.NewServer(handler)
		h.cli.apiBase = h.srv.URL
		h.cli.newClient = func(ctx context.Context) (*http.Client, error) {
			h.clientCalls++
			return h.srv.Client(), nil
		}
		t.Cleanup(h.srv.Close)
	} else {
		h.cli.newClient = func(ctx context.Context) (*http.Client, error) {
			h.clientCalls++
			t.Fatal("unexpected newClient call")
			return nil, nil
		}
	}
	return h
}

func TestSitesList(t *testing.T) {
	t.Parallel()
	var gotPath, gotMethod string
	h := withHarness(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod = r.URL.EscapedPath(), r.Method
		io.WriteString(w, `{"siteEntry":[{"siteUrl":"sc-domain:example.com"}]}`)
	})
	if code := h.cli.run(context.Background(), []string{"sites", "list"}); code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, h.stderr.String())
	}
	if gotMethod != http.MethodGet || gotPath != "/webmasters/v3/sites" {
		t.Errorf("got %s %s", gotMethod, gotPath)
	}
	if !strings.Contains(h.stdout.String(), "sc-domain:example.com") {
		t.Errorf("stdout = %q, want site entry JSON", h.stdout.String())
	}
	if h.stderr.Len() != 0 {
		t.Errorf("stderr = %q, want empty on success", h.stderr.String())
	}
}

func TestSitesUsageExit2(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"sites"},
		{"sites", "bogus"},
		{"sites", "list", "extra"},
		{"sites", "--unknown"},
	} {
		h := withHarness(t, nil)
		if code := h.cli.run(context.Background(), args); code != 2 {
			t.Errorf("args %v: exit = %d, want 2 (stderr=%q)", args, code, h.stderr.String())
		}
		if h.stdout.Len() != 0 {
			t.Errorf("args %v: stdout = %q, want empty on usage error", args, h.stdout.String())
		}
	}
}

func TestSitemapList(t *testing.T) {
	t.Parallel()
	var gotPath, gotMethod string
	h := withHarness(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod = r.URL.EscapedPath(), r.Method
		io.WriteString(w, `{"sitemap":[{"path":"https://example.com/sitemap.xml"}]}`)
	})
	if code := h.cli.run(context.Background(), []string{"sitemaps", "list", "sc-domain:example.com"}); code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, h.stderr.String())
	}
	want := "/webmasters/v3/sites/sc-domain:example.com/sitemaps"
	if gotMethod != http.MethodGet || gotPath != want {
		t.Errorf("got %s %s, want GET %s", gotMethod, gotPath, want)
	}
	if !strings.Contains(h.stdout.String(), "sitemap.xml") {
		t.Errorf("stdout = %q, want sitemap JSON", h.stdout.String())
	}
}

func TestSitemapSubmitSilentWhenNotTTY(t *testing.T) {
	t.Parallel()
	var gotPath, gotMethod string
	h := withHarness(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod = r.URL.EscapedPath(), r.Method
	})
	code := h.cli.run(context.Background(), []string{
		"sitemaps", "submit", "https://example.com/", "https://example.com/sitemap.xml",
	})
	if code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, h.stderr.String())
	}
	want := "/webmasters/v3/sites/https:%2F%2Fexample.com%2F/sitemaps/https:%2F%2Fexample.com%2Fsitemap.xml"
	if gotMethod != http.MethodPut || gotPath != want {
		t.Errorf("got %s %s, want PUT %s", gotMethod, gotPath, want)
	}
	if h.stdout.Len() != 0 {
		t.Errorf("stdout = %q, want empty on submit", h.stdout.String())
	}
	if h.stderr.Len() != 0 {
		t.Errorf("stderr = %q, want silent when stderr is not a TTY", h.stderr.String())
	}
}

func TestSitemapSubmitAndDeleteTTYAndQuiet(t *testing.T) {
	t.Parallel()
	t.Run("submit prints submitted on TTY", func(t *testing.T) {
		t.Parallel()
		h := withHarness(t, func(w http.ResponseWriter, r *http.Request) {})
		h.cli.stderrIsTTY = func() bool { return true }
		code := h.cli.run(context.Background(), []string{
			"sitemaps", "submit", "sc-domain:example.com", "https://example.com/sitemap.xml",
		})
		if code != 0 {
			t.Fatalf("exit = %d, stderr = %q", code, h.stderr.String())
		}
		want := "gsc: submitted https://example.com/sitemap.xml on sc-domain:example.com\n"
		if h.stderr.String() != want {
			t.Errorf("stderr = %q, want %q", h.stderr.String(), want)
		}
		if h.stdout.Len() != 0 {
			t.Errorf("stdout = %q, want empty", h.stdout.String())
		}
	})

	t.Run("delete prints deleted on TTY", func(t *testing.T) {
		t.Parallel()
		var gotMethod string
		h := withHarness(t, func(w http.ResponseWriter, r *http.Request) {
			gotMethod = r.Method
		})
		h.cli.stderrIsTTY = func() bool { return true }
		code := h.cli.run(context.Background(), []string{
			"sitemaps", "delete", "sc-domain:example.com", "https://example.com/sitemap.xml",
		})
		if code != 0 {
			t.Fatalf("exit = %d, stderr = %q", code, h.stderr.String())
		}
		if gotMethod != http.MethodDelete {
			t.Errorf("got method %s, want DELETE", gotMethod)
		}
		want := "gsc: deleted https://example.com/sitemap.xml on sc-domain:example.com\n"
		if h.stderr.String() != want {
			t.Errorf("stderr = %q, want %q", h.stderr.String(), want)
		}
	})

	for _, args := range [][]string{
		{"-q", "sitemaps", "submit", "sc-domain:example.com", "https://example.com/sitemap.xml"},
		{"--quiet", "sitemaps", "submit", "sc-domain:example.com", "https://example.com/sitemap.xml"},
		{"--quiet=true", "sitemaps", "submit", "sc-domain:example.com", "https://example.com/sitemap.xml"},
		{"sitemaps", "-q", "submit", "sc-domain:example.com", "https://example.com/sitemap.xml"},
		{"sitemaps", "submit", "--quiet", "sc-domain:example.com", "https://example.com/sitemap.xml"},
	} {
		t.Run("quiet suppresses TTY status "+strings.Join(args, " "), func(t *testing.T) {
			t.Parallel()
			h := withHarness(t, func(w http.ResponseWriter, r *http.Request) {})
			h.cli.stderrIsTTY = func() bool { return true }
			if code := h.cli.run(context.Background(), args); code != 0 {
				t.Fatalf("exit = %d, stderr = %q", code, h.stderr.String())
			}
			if h.stderr.Len() != 0 {
				t.Errorf("stderr = %q, want silent with quiet", h.stderr.String())
			}
		})
	}
}

func TestSitemapsStdinStream(t *testing.T) {
	t.Parallel()
	var paths []string
	h := withHarness(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.EscapedPath())
	})
	h.cli.stdin = strings.NewReader("https://example.com/a.xml\n\n  https://example.com/b.xml  \n")

	if code := h.cli.run(context.Background(), []string{"sitemaps", "submit", "sc-domain:example.com", "-"}); code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, h.stderr.String())
	}
	if len(paths) != 2 {
		t.Fatalf("got %d requests: %v", len(paths), paths)
	}
	if h.clientCalls != 1 {
		t.Errorf("newClient calls = %d, want 1 (reused across stream)", h.clientCalls)
	}

	// Omitted URL argument reads stdin when piped.
	paths = nil
	h.cli.stdin = strings.NewReader("https://example.com/c.xml\n")
	h.cli.stdinPiped = func() bool { return true }
	if code := h.cli.run(context.Background(), []string{"sitemaps", "delete", "sc-domain:example.com"}); code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, h.stderr.String())
	}
	if len(paths) != 1 || !strings.HasPrefix(paths[0], "DELETE ") {
		t.Errorf("paths = %v, want 1 DELETE", paths)
	}
}

func TestSitemapsUsageErrors(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"sitemaps"},
		{"sitemaps", "list"},
		{"sitemaps", "submit", "sc-domain:example.com"},
		{"sitemaps", "delete", "sc-domain:example.com"},
		{"sitemaps", "list", "sc-domain:example.com", "extra"},
		{"sitemaps", "submit", "sc-domain:example.com", "https://example.com/a.xml", "extra"},
		{"sitemaps", "bogus", "sc-domain:example.com"},
		{"sitemaps", "list", ""},
		{"sitemaps", "submit", "sc-domain:example.com", "   "},
	} {
		h := withHarness(t, nil)
		if code := h.cli.run(context.Background(), args); code != 2 {
			t.Errorf("args %v: exit = %d, want 2 (stderr=%q)", args, code, h.stderr.String())
		}
	}
}

func TestQueryBodyAndInterspersedFlags(t *testing.T) {
	t.Parallel()
	cases := map[string][]string{
		"property first": {
			"query", "sc-domain:example.com",
			"--start", "2026-06-01", "--end", "2026-06-30",
			"--dimensions", "query,page",
			"--limit", "50",
			"--filter", "page:contains:/blog",
			"--filter", "country:equals:usa",
		},
		"flags before property": {
			"query",
			"--start=2026-06-01", "--end=2026-06-30",
			"--dimensions", "query,page",
			"--limit", "50",
			"--filter", "page:contains:/blog",
			"--filter", "country:equals:usa",
			"sc-domain:example.com",
		},
		"double-dash before property": {
			"query",
			"--start", "2026-06-01", "--end", "2026-06-30",
			"--dimensions", "query,page",
			"--limit", "50",
			"--filter", "page:contains:/blog",
			"--filter", "country:equals:usa",
			"--", "sc-domain:example.com",
		},
	}

	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var got map[string]any
			h := withHarness(t, func(w http.ResponseWriter, r *http.Request) {
				json.NewDecoder(r.Body).Decode(&got)
				io.WriteString(w, `{"rows":[]}`)
			})
			if code := h.cli.run(context.Background(), args); code != 0 {
				t.Fatalf("exit = %d, stderr = %q", code, h.stderr.String())
			}
			if got["startDate"] != "2026-06-01" || got["endDate"] != "2026-06-30" {
				t.Errorf("dates = %v %v", got["startDate"], got["endDate"])
			}
			dims, _ := got["dimensions"].([]any)
			if len(dims) != 2 || dims[0] != "query" || dims[1] != "page" {
				t.Errorf("dimensions = %v", got["dimensions"])
			}
			if got["rowLimit"] != float64(50) {
				t.Errorf("rowLimit = %v", got["rowLimit"])
			}
			groups, _ := got["dimensionFilterGroups"].([]any)
			if len(groups) != 1 {
				t.Fatalf("dimensionFilterGroups = %v", got["dimensionFilterGroups"])
			}
			filters, _ := groups[0].(map[string]any)["filters"].([]any)
			if len(filters) != 2 {
				t.Fatalf("filters = %v", filters)
			}
			first, _ := filters[0].(map[string]any)
			if first["dimension"] != "page" || first["operator"] != "contains" || first["expression"] != "/blog" {
				t.Errorf("filter[0] = %v", first)
			}
			if !strings.Contains(h.stdout.String(), "rows") {
				t.Errorf("stdout = %q, want rows JSON", h.stdout.String())
			}
		})
	}
}

func TestQueryFilterExpressionWithColons(t *testing.T) {
	t.Parallel()
	var got map[string]any
	h := withHarness(t, func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&got)
		io.WriteString(w, `{"rows":[]}`)
	})
	code := h.cli.run(context.Background(), []string{
		"query", "sc-domain:example.com",
		"--start", "2026-06-01", "--end", "2026-06-30",
		"--filter", "page:equals:https://example.com/pricing/",
	})
	if code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, h.stderr.String())
	}
	groups := got["dimensionFilterGroups"].([]any)
	fl := groups[0].(map[string]any)["filters"].([]any)[0].(map[string]any)
	if fl["expression"] != "https://example.com/pricing/" {
		t.Errorf("expression = %v", fl["expression"])
	}
}

func TestQueryValidationExit2(t *testing.T) {
	t.Parallel()
	cases := map[string][]string{
		"missing property":   {"query", "--start", "2026-01-01", "--end", "2026-01-31"},
		"empty property":     {"query", "", "--start", "2026-01-01", "--end", "2026-01-31"},
		"extra positional":   {"query", "sc-domain:example.com", "--start", "2026-01-01", "--end", "2026-01-31", "limit", "50"},
		"missing dates":      {"query", "sc-domain:example.com"},
		"missing end":        {"query", "sc-domain:example.com", "--start", "2026-01-01"},
		"bad start format":   {"query", "sc-domain:example.com", "--start", "yesterday", "--end", "2026-01-31"},
		"bad end format":     {"query", "sc-domain:example.com", "--start", "2026-01-01", "--end", "2026-13-45"},
		"start after end":    {"query", "sc-domain:example.com", "--start", "2026-02-01", "--end", "2026-01-31"},
		"start is --":        {"query", "--start", "--", "--end", "2026-01-31", "sc-domain:example.com"},
		"invalid type":       {"query", "sc-domain:example.com", "--start", "2026-01-01", "--end", "2026-01-31", "--type", "images"},
		"limit zero":         {"query", "sc-domain:example.com", "--start", "2026-01-01", "--end", "2026-01-31", "--limit", "0"},
		"limit too high":     {"query", "sc-domain:example.com", "--start", "2026-01-01", "--end", "2026-01-31", "--limit", "25001"},
		"negative start-row": {"query", "sc-domain:example.com", "--start", "2026-01-01", "--end", "2026-01-31", "--start-row", "-1"},
		"invalid data-state": {"query", "sc-domain:example.com", "--start", "2026-01-01", "--end", "2026-01-31", "--data-state", "fresh"},
		"trailing comma dim": {"query", "sc-domain:example.com", "--start", "2026-01-01", "--end", "2026-01-31", "--dimensions", "query,"},
		"invalid dimension":  {"query", "sc-domain:example.com", "--start", "2026-01-01", "--end", "2026-01-31", "--dimensions", "queries"},
		"malformed filter":   {"query", "sc-domain:example.com", "--start", "2026-01-01", "--end", "2026-01-31", "--filter", "nonsense"},
		"one-colon filter":   {"query", "sc-domain:example.com", "--start", "2026-01-01", "--end", "2026-01-31", "--filter", "page:contains"},
		"empty filter parts": {"query", "sc-domain:example.com", "--start", "2026-01-01", "--end", "2026-01-31", "--filter", "page:contains:"},
		"bad filter dim":     {"query", "sc-domain:example.com", "--start", "2026-01-01", "--end", "2026-01-31", "--filter", "date:equals:2026-01-01"},
		"bad filter op":      {"query", "sc-domain:example.com", "--start", "2026-01-01", "--end", "2026-01-31", "--filter", "page:contain:/blog"},
		"unknown flag":       {"query", "sc-domain:example.com", "--start", "2026-01-01", "--end", "2026-01-31", "--bogus"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := withHarness(t, nil)
			if code := h.cli.run(context.Background(), args); code != 2 {
				t.Errorf("exit = %d, want 2 (stderr=%q)", code, h.stderr.String())
			}
			if h.stdout.Len() != 0 {
				t.Errorf("stdout = %q, want empty on usage error", h.stdout.String())
			}
		})
	}
}

func TestInspectBody(t *testing.T) {
	t.Parallel()
	var got map[string]any
	var gotPath string
	h := withHarness(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		json.NewDecoder(r.Body).Decode(&got)
		io.WriteString(w, `{"inspectionResult":{}}`)
	})
	code := h.cli.run(context.Background(), []string{
		"inspect", "sc-domain:example.com", "https://example.com/pricing/",
	})
	if code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, h.stderr.String())
	}
	if gotPath != "/v1/urlInspection/index:inspect" {
		t.Errorf("path = %s", gotPath)
	}
	if got["siteUrl"] != "sc-domain:example.com" || got["inspectionUrl"] != "https://example.com/pricing/" {
		t.Errorf("body = %v", got)
	}
}

func TestInspectStdinNDJSONAndReuse(t *testing.T) {
	t.Parallel()
	h := withHarness(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		// Return multi-line pretty JSON to verify NDJSON compaction.
		io.WriteString(w, "{\n  \"url\": \""+body["inspectionUrl"]+"\"\n}\n")
	})
	h.cli.stdin = strings.NewReader("https://example.com/a\n\nhttps://example.com/b\n")

	if code := h.cli.run(context.Background(), []string{"inspect", "sc-domain:example.com", "-"}); code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, h.stderr.String())
	}
	lines := strings.Split(strings.TrimSuffix(h.stdout.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want 2: %q", len(lines), h.stdout.String())
	}
	if lines[0] != `{"url":"https://example.com/a"}` || lines[1] != `{"url":"https://example.com/b"}` {
		t.Errorf("lines = %q", lines)
	}
	if h.clientCalls != 1 {
		t.Errorf("newClient calls = %d, want 1", h.clientCalls)
	}
}

func TestInspectPipedAndEmptyStdin(t *testing.T) {
	t.Parallel()
	t.Run("piped stdin omits dash", func(t *testing.T) {
		t.Parallel()
		h := withHarness(t, func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, `{"inspectionResult":{"ok":true}}`)
		})
		h.cli.stdin = strings.NewReader("https://example.com/a\n")
		h.cli.stdinPiped = func() bool { return true }

		if code := h.cli.run(context.Background(), []string{"inspect", "sc-domain:example.com"}); code != 0 {
			t.Fatalf("exit = %d, stderr = %q", code, h.stderr.String())
		}
		if strings.TrimSpace(h.stdout.String()) != `{"inspectionResult":{"ok":true}}` {
			t.Errorf("stdout = %q", h.stdout.String())
		}
	})

	t.Run("empty stdin succeeds without calling client", func(t *testing.T) {
		t.Parallel()
		h := withHarness(t, nil)
		h.cli.stdin = strings.NewReader("   \n\n")
		if code := h.cli.run(context.Background(), []string{"inspect", "sc-domain:example.com", "-"}); code != 0 {
			t.Fatalf("exit = %d, stderr = %q", code, h.stderr.String())
		}
		if h.stdout.Len() != 0 || h.stderr.Len() != 0 {
			t.Errorf("stdout=%q stderr=%q, want both empty", h.stdout.String(), h.stderr.String())
		}
	})

	t.Run("fails fast on first API error mid-stream", func(t *testing.T) {
		t.Parallel()
		calls := 0
		h := withHarness(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			if calls == 2 {
				w.WriteHeader(http.StatusTooManyRequests)
				io.WriteString(w, `{"error":{"message":"quota exceeded"}}`)
				return
			}
			io.WriteString(w, `{"ok":true}`)
		})
		h.cli.stdin = strings.NewReader("https://example.com/1\nhttps://example.com/2\nhttps://example.com/3\n")
		code := h.cli.run(context.Background(), []string{"inspect", "sc-domain:example.com", "-"})
		if code != 1 {
			t.Fatalf("exit = %d, want 1", code)
		}
		if calls != 2 {
			t.Errorf("calls = %d, want 2 (fail fast)", calls)
		}
		if !strings.Contains(h.stderr.String(), "https://example.com/2") {
			t.Errorf("stderr = %q, want failing URL", h.stderr.String())
		}
	})

	t.Run("stops cleanly on broken pipe without wasting calls", func(t *testing.T) {
		t.Parallel()
		calls := 0
		h := withHarness(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			io.WriteString(w, `{"ok":true}`)
		})
		writes := 0
		h.cli.stdout = writerFunc(func(p []byte) (int, error) {
			writes++
			if writes > 1 {
				return 0, syscall.EPIPE
			}
			return h.stdout.Write(p)
		})
		h.cli.stdin = strings.NewReader("https://example.com/1\nhttps://example.com/2\nhttps://example.com/3\n")
		if code := h.cli.run(context.Background(), []string{"inspect", "sc-domain:example.com", "-"}); code != 0 {
			t.Fatalf("exit = %d, want 0 on EPIPE (stderr=%q)", code, h.stderr.String())
		}
		if h.stderr.Len() != 0 {
			t.Errorf("stderr = %q, want empty on EPIPE", h.stderr.String())
		}
		if calls != 2 {
			t.Errorf("calls = %d, want 2 (stopped on first EPIPE)", calls)
		}
	})
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestInspectUsageExit2(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"inspect"},
		{"inspect", "only-one-arg"},
		{"inspect", "sc-domain:example.com", "https://example.com/a", "extra"},
		{"inspect", "", "https://example.com/a"},
		{"inspect", "sc-domain:example.com", "   "},
	} {
		h := withHarness(t, nil)
		if code := h.cli.run(context.Background(), args); code != 2 {
			t.Errorf("args %v: exit = %d, want 2 (stderr=%q)", args, code, h.stderr.String())
		}
	}
}

func TestHelpVersionAndGlobalFlags(t *testing.T) {
	t.Parallel()
	helpCases := [][]string{
		{"-h"},
		{"--help"},
		{"help"},
		{"help", "sites"},
		{"help", "sitemaps"},
		{"help", "query"},
		{"help", "inspect"},
		{"help", "version"},
		{"help", "help"},
		{"sites", "-h"},
		{"sites", "list", "--help"},
		{"sitemaps", "-h"},
		{"sitemaps", "submit", "--help"},
		{"query", "-h"},
		{"query", "--help"},
		{"query", "sc-domain:example.com", "--help"},
		{"inspect", "-h"},
		{"inspect", "sc-domain:example.com", "--help"},
		{"version", "-h"},
	}
	for _, args := range helpCases {
		t.Run("help "+strings.Join(args, " "), func(t *testing.T) {
			t.Parallel()
			h := withHarness(t, nil)
			if code := h.cli.run(context.Background(), args); code != 0 {
				t.Errorf("exit = %d, want 0 (stderr=%q)", code, h.stderr.String())
			}
			if !strings.Contains(h.stdout.String(), "Usage:") {
				t.Errorf("stdout = %q, want Usage text", h.stdout.String())
			}
			if h.stderr.Len() != 0 {
				t.Errorf("stderr = %q, want empty on help", h.stderr.String())
			}
		})
	}

	for _, args := range [][]string{{"version"}, {"--version"}, {"-q", "--version"}, {"version", "-q"}, {"version", "--quiet"}} {
		h := withHarness(t, nil)
		if code := h.cli.run(context.Background(), args); code != 0 {
			t.Errorf("args %v: exit = %d, want 0 (stderr=%q)", args, code, h.stderr.String())
		}
		if strings.TrimSpace(h.stdout.String()) == "" {
			t.Errorf("args %v: empty version output", args)
		}
		if h.stderr.Len() != 0 {
			t.Errorf("args %v: stderr = %q, want empty", args, h.stderr.String())
		}
	}

	for _, args := range [][]string{{"help", "-q"}, {"help", "--quiet", "query"}} {
		h := withHarness(t, nil)
		if code := h.cli.run(context.Background(), args); code != 0 {
			t.Errorf("args %v: exit = %d, want 0 (stderr=%q)", args, code, h.stderr.String())
		}
		if !strings.Contains(h.stdout.String(), "Usage:") {
			t.Errorf("args %v: stdout = %q, want Usage text", args, h.stdout.String())
		}
		if h.stderr.Len() != 0 {
			t.Errorf("args %v: stderr = %q, want empty", args, h.stderr.String())
		}
	}

	// Global "--" passes through to command dispatch.
	t.Run("global double-dash", func(t *testing.T) {
		t.Parallel()
		h := withHarness(t, func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, `{"siteEntry":[]}`)
		})
		if code := h.cli.run(context.Background(), []string{"--", "sites", "list"}); code != 0 {
			t.Fatalf("exit = %d, stderr = %q", code, h.stderr.String())
		}
	})

	// Bad top-level invocations exit 2.
	for _, args := range [][]string{
		nil,
		{"-q"},
		{"--"},
		{"--unknown"},
		{"unknown-cmd"},
		{"version", "extra"},
		{"--version", "extra"},
		{"help", "bogus"},
		{"help", "sites", "extra"},
	} {
		h := withHarness(t, nil)
		if code := h.cli.run(context.Background(), args); code != 2 {
			t.Errorf("args %v: exit = %d, want 2 (stderr=%q)", args, code, h.stderr.String())
		}
	}
}

func TestAPIErrorSurfacedExit1(t *testing.T) {
	t.Parallel()
	h := withHarness(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `{"error":{"message":"User does not have sufficient permission"}}`)
	})
	code := h.cli.run(context.Background(), []string{"sites", "list"})
	if code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	for _, want := range []string{"403", "sufficient permission"} {
		if !strings.Contains(h.stderr.String(), want) {
			t.Errorf("stderr %q missing %q", h.stderr.String(), want)
		}
	}
	if h.stdout.Len() != 0 {
		t.Errorf("stdout = %q, want empty on API error", h.stdout.String())
	}
}

func TestCredentialResolutionErrors(t *testing.T) {
	for _, v := range []string{"GSC_CREDENTIALS_JSON", "GSC_CREDENTIALS", "GOOGLE_APPLICATION_CREDENTIALS"} {
		t.Setenv(v, "")
	}
	if _, err := credentialClient(context.Background()); err == nil || !strings.Contains(err.Error(), "no credentials") {
		t.Errorf("unset env: err = %v, want no-credentials error", err)
	}
	t.Setenv("GSC_CREDENTIALS_JSON", "{}")
	if _, err := credentialClient(context.Background()); err == nil || !strings.Contains(err.Error(), "parsing credentials") {
		t.Errorf("bad JSON: err = %v, want parse error", err)
	}
	t.Setenv("GSC_CREDENTIALS_JSON", "")
	t.Setenv("GSC_CREDENTIALS", "/nonexistent/creds.json")
	if _, err := credentialClient(context.Background()); err == nil || !strings.Contains(err.Error(), "reading credentials") {
		t.Errorf("missing file: err = %v, want read error", err)
	}
}
