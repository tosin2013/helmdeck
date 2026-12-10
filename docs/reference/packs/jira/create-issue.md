---
title: jira.create_issue
description: Create one Jira Cloud issue with the REST API v3, converting a plain-text description to Atlassian Document Format. Returns the issue key, id, and API URL.
keywords: [helmdeck, jira, issue, REST, MCP]
---

# `jira.create_issue`

The "file a Jira issue" pack. The caller supplies a Jira Cloud `site` (the `<site>` in `<site>.atlassian.net`), a `project` key, an `issue_type` name, a `summary`, and optionally a plain-text `description`. The pack converts the description to the Atlassian Document Format (ADF) document that REST API v3 requires, POSTs to `/rest/api/3/issue`, and returns the new issue's key, id, and API URL.

Stateless — no session needed. Hits Jira Cloud directly from the control plane; the API token (or Data Center PAT / OAuth 2.0 access token) is resolved from the vault at handler time and never appears in the input or output.

## Inputs

| Field | Type | Required | Default | Notes |
|---|---|---|---|---|
| `site` | `string` | yes | — | The `<site>` part of `<site>.atlassian.net`. Case-insensitive; lowercased before validation. Only lowercase letters, digits, and hyphens are accepted, so a value cannot change the request host. |
| `project` | `string` | yes | — | Jira project key (sent as `fields.project.key`). |
| `issue_type` | `string` | yes | — | Issue type name, e.g. `Task`, `Bug`, `Story` (sent as `fields.issuetype.name`). Must exist in the target project. |
| `summary` | `string` | yes | — | Issue summary line. |
| `description` | `string` | no | `""` | Plain text. Each non-empty line becomes one paragraph in the ADF document; blank lines are dropped. Omitted entirely when the input is empty or whitespace. |
| `auth` | `string` | no | `basic` | `basic` (account email + API token) or `bearer` (Data Center PAT or OAuth 2.0 access token). |
| `email` | `string` | conditional | — | Required when `auth` is `basic` (or omitted, since `basic` is the default). Ignored for `bearer`. |
| `credential` | `string` | no | `jira-api-token` | Vault credential name holding the secret. Override only if you store it under a different name. |

## Outputs

| Field | Type | Notes |
|---|---|---|
| `issue_key` | `string` | The issue key, e.g. `ENG-123`. Always present on success. |
| `issue_id` | `string` | Jira's numeric issue id, e.g. `10042`. |
| `url` | `string` | The API `self` URL Jira returns for the created issue. |

## Vault credentials needed

**`jira-api-token`** — type `api_key`, scoped to host pattern `*.atlassian.net`. For `auth: "basic"` (default), the value is a Jira Cloud API token created at <https://id.atlassian.com/manage-profile/security/api-tokens>; the pack combines it with `email` into an HTTP Basic header. For `auth: "bearer"`, the value is a Jira Data Center personal access token or an OAuth 2.0 access token, sent as-is.

Add it via the Management UI's *Vault* panel before invoking. If it is missing or empty, the pack fails with `invalid_input` and a message naming the vault entry to create; a 401/403 from Jira surfaces as `credential_invalid`.

## Use it from your agent (OpenClaw chat-UI worked example)

> *OpenClaw chat capture pending.*

## Developer reference (`curl`)

For engineers wiring agent-free automations or debugging pack contracts directly. Mint a JWT first:

```bash
ADMIN_PW=$(grep HELMDECK_ADMIN_PASSWORD /root/helmdeck/deploy/compose/.env.local | cut -d= -f2)
JWT=$(curl -fsS -X POST http://localhost:3000/api/v1/auth/login \
  -H 'Content-Type: application/json' \
  -d "{\"username\":\"admin\",\"password\":\"${ADMIN_PW}\"}" \
  | python3 -c 'import sys,json;print(json.load(sys.stdin)["token"])')
```

Happy path:

```bash
curl -fsS -X POST http://localhost:3000/api/v1/packs/jira.create_issue \
  -H "Authorization: Bearer $JWT" \
  -H 'Content-Type: application/json' \
  -d '{
    "site":        "acme",
    "project":     "ENG",
    "issue_type":  "Task",
    "summary":     "Nightly build failed on main",
    "description": "The 02:00 UTC build failed at the acceptance-test stage.\n\nSee the CI run for the failing test names.",
    "email":       "me@example.com",
    "credential":  "jira-api-token"
  }'
```

Response shape (the named output fields; the pack also adds the standard `pack`/`version`/`duration_ms` envelope):

```json
{
  "pack": "jira.create_issue",
  "version": "v1",
  "output": {
    "issue_key": "ENG-123",
    "issue_id":  "10042",
    "url":       "https://acme.atlassian.net/rest/api/3/issue/10042"
  },
  "duration_ms": 0
}
```

## Error codes

The closed-set codes are defined in [`internal/packs/errors.go`](https://github.com/tosin2013/helmdeck/blob/main/internal/packs/errors.go).

| Code | Triggers | Message shape |
|---|---|---|
| `invalid_input` | `site`, `project`, `issue_type`, or `summary` missing | `{"error":"invalid_input","message":"missing required field(s): site, project"}` |
| `invalid_input` | `site` is not a bare Jira Cloud site name (dots, slashes, `@`, or other characters outside `[a-z0-9-]`) | `{"error":"invalid_input","message":"site \"evil.example.com\" is not a valid Jira Cloud site name; …"}` |
| `invalid_input` | `auth: "basic"` (default) without `email` | `{"error":"invalid_input","message":"email is required when auth is \"basic\" (Jira Cloud Basic auth is account email + API token)"}` |
| `invalid_input` | `auth` is neither `basic` nor `bearer` | `{"error":"invalid_input","message":"auth \"oauth\" is not supported; use \"basic\" or \"bearer\""}` |
| `invalid_input` | Vault credential missing, empty, or no vault configured | `{"error":"invalid_input","message":"vault credential \"jira-api-token\" not found; add the Jira API token to the vault under that name"}` |
| `invalid_input` | Egress guard blocks the destination | `{"error":"invalid_input","message":"egress denied: …"}` |
| `credential_invalid` | Jira returns 401 or 403 | `{"error":"credential_invalid","message":"jira rejected the credential or the account lacks permission (HTTP 401): …"}` |
| `handler_failed` | Any other non-2xx from Jira | `{"error":"handler_failed","message":"jira API POST /rest/api/3/issue: 400 summary: You cannot set the summary."}` |
| `handler_failed` | Transport failure, response that is not JSON, or a 2xx without `key` | `{"error":"handler_failed","message":"jira request: …"}` |

Jira's own `errorMessages[]` and `errors{}` fields are flattened into the message, in sorted order, so the agent sees the field-level reason rather than a bare status code.

## Session chaining

**No session.** Stateless REST passthrough; no `_session_id` field. Chains with anything that produces a summary or description — typically `web.scrape` / `research.deep` upstream ("summarize this page and file an issue"), or a cron-style pipeline that files one issue per failing check.

## Async behavior

Synchronous. Round-trip is whatever Jira's API takes (typically well under a second).

## See also

- Catalog row: [`PACKS.md`](/PACKS).
- Source: [`internal/packs/builtin/jira.go`](https://github.com/tosin2013/helmdeck/blob/main/internal/packs/builtin/jira.go).
- Agent guidance: [`SKILLS.md`](/integrations/SKILLS).
- Jira Cloud REST API v3 — [Create issue](https://developer.atlassian.com/cloud/jira/platform/rest/v3/api-group-issues/#api-rest-api-3-issue-post) and [ADF document structure](https://developer.atlassian.com/cloud/jira/platform/apis/document/structure/).
- Companion packs: `github.create_issue` (same "file one issue" shape for GitHub), `github.get_issue`.