package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// withServer points the package at a test server with no real auth and
// captures stdout. It restores everything on cleanup.
func withServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *bytes.Buffer) {
	t.Helper()
	srv := httptest.NewServer(handler)
	origBase, origClient, origStdout := apiBase, newClient, stdout
	buf := &bytes.Buffer{}
	apiBase = srv.URL
	newClient = func(ctx context.Context) (*http.Client, error) { return srv.Client(), nil }
	stdout = buf
	t.Cleanup(func() {
		srv.Close()
		apiBase, newClient, stdout = origBase, origClient, origStdout
	})
	return srv, buf
}

func TestSitesList(t *testing.T) {
	var gotPath, gotMethod string
	_, buf := withServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod = r.URL.EscapedPath(), r.Method
		io.WriteString(w, `{"siteEntry":[{"siteUrl":"sc-domain:example.com"}]}`)
	})
	if err := cmdSites(context.Background(), []string{"list"}); err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodGet || gotPath != "/webmasters/v3/sites" {
		t.Errorf("got %s %s", gotMethod, gotPath)
	}
	if !strings.Contains(buf.String(), "sc-domain:example.com") {
		t.Errorf("stdout = %q, want site entry JSON", buf.String())
	}
}

func TestSitesUsage(t *testing.T) {
	if err := cmdSites(context.Background(), nil); err == nil {
		t.Error("want usage error for missing subcommand")
	}
}

func TestSitemapSubmitEscapesProperty(t *testing.T) {
	var gotPath, gotMethod string
	_, buf := withServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod = r.URL.EscapedPath(), r.Method
	})
	err := cmdSitemaps(context.Background(), []string{
		"submit", "https://example.com/", "https://example.com/sitemap.xml",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := "/webmasters/v3/sites/https:%2F%2Fexample.com%2F/sitemaps/https:%2F%2Fexample.com%2Fsitemap.xml"
	if gotMethod != http.MethodPut || gotPath != want {
		t.Errorf("got %s %s, want PUT %s", gotMethod, gotPath, want)
	}
	if buf.Len() != 0 {
		t.Errorf("stdout = %q, want empty on submit", buf.String())
	}
}

func TestSitemapDelete(t *testing.T) {
	var gotMethod string
	withServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
	})
	err := cmdSitemaps(context.Background(), []string{
		"delete", "sc-domain:example.com", "https://example.com/sitemap.xml",
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodDelete {
		t.Errorf("got method %s, want DELETE", gotMethod)
	}
}

func TestSitemapsUsageErrors(t *testing.T) {
	ctx := context.Background()
	for _, args := range [][]string{
		nil,
		{"list"},
		{"submit", "sc-domain:example.com"},
		{"list", "sc-domain:example.com", "extra"},
		{"bogus", "sc-domain:example.com"},
	} {
		if err := cmdSitemaps(ctx, args); err == nil {
			t.Errorf("args %v: want usage error", args)
		}
	}
}

func TestQueryBody(t *testing.T) {
	var got map[string]any
	_, buf := withServer(t, func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&got)
		io.WriteString(w, `{"rows":[]}`)
	})
	err := cmdQuery(context.Background(), []string{
		"sc-domain:example.com",
		"--start", "2026-06-01", "--end", "2026-06-30",
		"--dimensions", "query,page",
		"--limit", "50",
		"--filter", "page:contains:/blog",
		"--filter", "country:equals:usa",
	})
	if err != nil {
		t.Fatal(err)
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
	if !strings.Contains(buf.String(), "rows") {
		t.Errorf("stdout = %q, want rows JSON", buf.String())
	}
}

func TestQueryValidation(t *testing.T) {
	ctx := context.Background()
	cases := map[string][]string{
		"missing property": {"--start", "2026-01-01"},
		"missing dates":    {"sc-domain:example.com"},
		"missing end":      {"sc-domain:example.com", "--start", "2026-01-01"},
		"malformed filter": {"sc-domain:example.com", "--start", "2026-01-01", "--end", "2026-01-31", "--filter", "nonsense"},
		"one-colon filter": {"sc-domain:example.com", "--start", "2026-01-01", "--end", "2026-01-31", "--filter", "page:contains"},
	}
	for name, args := range cases {
		if err := cmdQuery(ctx, args); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func TestInspectBody(t *testing.T) {
	var got map[string]any
	var gotPath string
	withServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		json.NewDecoder(r.Body).Decode(&got)
		io.WriteString(w, `{"inspectionResult":{}}`)
	})
	err := cmdInspect(context.Background(), []string{
		"sc-domain:example.com", "https://example.com/pricing/",
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v1/urlInspection/index:inspect" {
		t.Errorf("path = %s", gotPath)
	}
	if got["siteUrl"] != "sc-domain:example.com" || got["inspectionUrl"] != "https://example.com/pricing/" {
		t.Errorf("body = %v", got)
	}
}

func TestInspectUsage(t *testing.T) {
	if err := cmdInspect(context.Background(), []string{"only-one-arg"}); err == nil {
		t.Error("want usage error")
	}
}

func TestAPIErrorSurfaced(t *testing.T) {
	withServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `{"error":{"message":"User does not have sufficient permission"}}`)
	})
	err := cmdSites(context.Background(), []string{"list"})
	if err == nil {
		t.Fatal("want error on 403")
	}
	for _, want := range []string{"403", "sufficient permission"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err, want)
		}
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
