# issuer

An issue and backlog tracker in the style of Linear, built for work done with Claude Code. People use the web UI;
Claude Code sessions use the MCP server or the `issuer` CLI with the same sign-in. One Go service on MesangeBleue.

- **Projects** have a key (`ISS`), their own issue numbers (`ISS-12`) and the git repositories they cover, so a
  session finds its project from `git remote get-url origin`.
- **Issues**: status (triage, backlog, todo, in progress, in review, done, canceled), priority, assignee, estimate,
  labels, sub-issues, blockers, backlog order, comments, linked commits and pull requests, full activity log.
- **Delegate to Claude Code**: a flag on an issue. `next_issue` (CLI `issuer next`) hands a session the first
  delegated, unclaimed, unblocked Todo issue and claims it, so two sessions never take the same one.
- **Triage**: where issues land that a session noticed in passing and nobody asked for.
- Everything a session does is marked "via <client>" on the issue.

## Layout

| Path | What |
| --- | --- |
| `main.go` | configuration and start-up |
| `internal/store` | Postgres: schema migrations (embedded, run at start under an advisory lock), issues, tokens |
| `internal/server` | web UI (`ui.go`, `templates/`, `static/`), REST API (`api.go`), MCP tools (`mcp.go`), OAuth server for MCP clients (`oauth.go`) |
| `internal/auth` | Auth0 sign-in, session cookie, local development sign-in |
| `cli/` | the `issuer` CLI (one Python file), its installer, and the Claude Code skill; served at `/cli/issuer`, `/install.sh`, `/skill/SKILL.md` |

No JavaScript build: templates, CSS and one script are embedded in the binary.

## Configuration

| Variable | Meaning |
| --- | --- |
| `POSTGRES_URL` | database (falls back to `DATABASE_URL`) |
| `BASE_URL` | public URL, e.g. `https://issuer.mb.mesangebleue.io` |
| `SESSION_KEY` | base64 of 32 random bytes |
| `AUTH0_DOMAIN`, `OIDC_CLIENT_ID`, `OIDC_CLIENT_SECRET` | Auth0 application; its allowed callback is `BASE_URL/callback` |
| `OIDC_CONNECTION` | Optional. `google-oauth2` sends sign-in straight to Google, skipping Auth0's chooser |
| `ALLOWED_DOMAINS` | email domains that may sign in (default `ideahelix.com`) |
| `ADMIN_EMAILS` | comma-separated |
| `DEV_LOGIN` | local development only: sign every browser in as this email. Refused unless `BASE_URL` is localhost |

## Run locally

```sh
createdb issuer
POSTGRES_URL=postgres:///issuer BASE_URL=http://localhost:8099 PORT=8099 \
  DEV_LOGIN=you@ideahelix.com SESSION_KEY=$(openssl rand -base64 32) go run .
```

Open http://localhost:8099. For the CLI against it: create a token on the Access page, then
`ISSUER_URL=http://localhost:8099 ISSUER_TOKEN=isp_… cli/issuer`.

## Deploy

MesangeBleue, workspace `mb`, runtime `go` (no start command). `git push mb main` builds and deploys.
