# gsc

[![ci](https://github.com/jparavisini/gsc/actions/workflows/ci.yml/badge.svg)](https://github.com/jparavisini/gsc/actions/workflows/ci.yml)
[![release](https://img.shields.io/github/v/release/jparavisini/gsc)](https://github.com/jparavisini/gsc/releases)
[![license](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

Minimal CLI for the Google Search Console API. One binary, service-account auth, raw API JSON on stdout. Built for scripting: pipe to `jq`, call from CI, wrap in agent skills.

The API has four resource groups and this tool covers all of them: sites, sitemaps, search analytics, and URL inspection. Nothing else — no config files, no interactive login, no output formats to learn.

## Install

```bash
go install github.com/jparavisini/gsc@latest
```

Or grab a prebuilt binary for macOS, Linux, or Windows from [releases](https://github.com/jparavisini/gsc/releases).

## Auth

Service account only. Resolved in order:

1. `GSC_CREDENTIALS_JSON` — inline service account JSON (for CI secrets)
2. `GSC_CREDENTIALS` — path to a service account JSON file
3. `GOOGLE_APPLICATION_CREDENTIALS` — path to a service account JSON file

One-time setup:

1. In Google Cloud console, enable the **Search Console API** on a project and create a service account with a JSON key. No IAM roles needed.
2. In Search Console, add the service account's email as a user on each property. **Full** permission is required for `sitemaps submit`/`delete`; Restricted is enough for reads.

## Usage

Properties are written exactly as Search Console shows them: `https://example.com/` (URL-prefix) or `sc-domain:example.com` (domain).

```bash
gsc sites list

gsc sitemaps list sc-domain:example.com
gsc sitemaps submit sc-domain:example.com https://example.com/sitemap.xml
gsc sitemaps delete sc-domain:example.com https://example.com/sitemap.xml

# Search analytics: 16 months of history, 25k rows max per call
gsc query sc-domain:example.com --start 2026-06-01 --end 2026-06-30 \
  --dimensions query,page --limit 5000 \
  --filter page:contains:/blog

# Index status for one URL, or stream newline-delimited URLs from stdin (quota: 2000/day, 600/min per property)
gsc inspect sc-domain:example.com https://example.com/services/
cat urls.txt | gsc inspect sc-domain:example.com
```

Output is the unmodified API response (compact NDJSON, one line per URL, when streaming `stdin` into `inspect`). Errors go to `stderr` with exit code `1` (runtime/API/auth) or `2` (usage/flag error). `sitemaps submit`/`delete` are silent when piped or with `-q`/`--quiet` and confirm on `stderr` only on an interactive TTY. Run `gsc <command> --help` for command flags.

```bash
# top queries by clicks
gsc query sc-domain:example.com --start 2026-06-01 --end 2026-06-30 \
  --dimensions query | jq -r '.rows[] | "\(.clicks)\t\(.keys[0])"' | sort -rn | head

# is this page indexed?
gsc inspect sc-domain:example.com https://example.com/pricing/ \
  | jq -r .inspectionResult.indexStatusResult.coverageState

# bulk inspect from stdin (reuses one auth session, streams NDJSON)
cat urls.txt | gsc inspect sc-domain:example.com \
  | jq -r .inspectionResult.indexStatusResult.coverageState
```

## CI example (GitHub Actions)

```yaml
- name: Submit sitemap to Search Console
  env:
    GSC_CREDENTIALS_JSON: ${{ secrets.GSC_SERVICE_ACCOUNT_JSON }}
  run: gsc sitemaps submit "sc-domain:${SITE_DOMAIN}" "https://${SITE_DOMAIN}/sitemap.xml"
```

## Not included

- **Request indexing.** The GSC UI button has no API. Google's Indexing API only covers `JobPosting`/`BroadcastEvent` pages and is enforced; this tool doesn't touch it.
- Core Web Vitals, crawl stats, links report, manual actions — not exposed by the API.

## License

[MIT](LICENSE)
