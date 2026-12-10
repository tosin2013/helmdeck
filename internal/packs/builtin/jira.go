// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The helmdeck contributors

package builtin

// jira.go (#80) - Jira Cloud issue creation.
//
// Pack name: `jira.create_issue`
//
// Creates one issue through the Jira Cloud REST API v3
// (POST /rest/api/3/issue). Two v3 conventions drive the code:
//
//   - `description` must be an Atlassian Document Format (ADF)
//     document, not the plain string v2 accepted. The pack converts
//     plain text (one non-empty line per paragraph) so callers keep
//     writing prose.
//   - Auth is HTTP Basic (account email + API token) or Bearer (a
//     Jira Data Center PAT or an OAuth 2.0 access token). The secret
//     is resolved from the vault by name and never round-trips
//     through the pack input or output.
//
// Input shape:
//
//	{
//	  "site":        "acme",          // required, {site}.atlassian.net
//	  "project":     "ENG",           // required, project key
//	  "issue_type":  "Task",          // required, issue type name
//	  "summary":     "...",           // required
//	  "description": "...",           // optional, plain text -> ADF
//	  "auth":        "basic",         // optional: basic (default) | bearer
//	  "email":       "me@example.com",// required when auth=basic
//	  "credential":  "jira-api-token" // optional vault name override
//	}
//
// Output shape:
//
//	{
//	  "issue_key": "ENG-123",
//	  "issue_id":  "10042",
//	  "url":       "https://acme.atlassian.net/rest/api/3/issue/10042"
//	}

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/tosin2013/helmdeck/internal/packs"
	"github.com/tosin2013/helmdeck/internal/security"
	"github.com/tosin2013/helmdeck/internal/vault"
)

const (
	defaultJiraCred      = "jira-api-token"
	jiraHTTPTimeout      = 30 * time.Second
	jiraMaxResponseBytes = 1 << 20 // 1 MiB
	jiraUserAgent        = "Helmdeck/0.6.0 (+https://github.com/tosin2013/helmdeck)"
)

// jiraBaseURL maps a Jira Cloud site name to its REST host. Var (not
// const) so tests can point it at an httptest server - the same seam
// githubAPIBase and PexelsBaseURL use.
var jiraBaseURL = func(site string) string {
	return "https://" + site + ".atlassian.net"
}

// jiraSitePattern keeps the input to a Jira Cloud site-name shape. The
// site becomes a hostname, so anything that could change the host
// (dots, slashes, colons, @) is rejected before the egress guard runs.
var jiraSitePattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$`)

// JiraCreateIssue constructs the pack.
func JiraCreateIssue(v *vault.Store, eg *security.EgressGuard) *packs.Pack {
	return &packs.Pack{
		Name:        "jira.create_issue",
		Version:     "v1",
		Description: "Create one Jira Cloud issue via REST API v3 (project, issue type, summary, description). Description is plain text converted to Atlassian Document Format. Authenticates with a vault credential as Basic (email + API token) or Bearer (PAT or OAuth 2.0 token).",
		Metadata: packs.PackMetadata{
			Accepts:        []string{"summary", "description", "project", "issue_type"},
			Produces:       []string{"jira_issue"},
			IntentKeywords: []string{"create Jira issue", "open Jira ticket", "file Jira bug", "log a Jira task"},
			TypicalUse:     "File a single Jira Cloud issue from a summary and description; pair with research or scrape packs that produce the bug report text.",
			Limitations:    []string{"creates ONE issue at a time - no bulk create", "Jira Cloud *.atlassian.net sites only (no custom domains)", "does not set priority, assignee, labels, or custom fields", "plain-text description only, with no rich-text markup conversion"},
		},
		InputSchema: packs.BasicSchema{
			Required: []string{"site", "project", "issue_type", "summary"},
			Properties: map[string]string{
				"site":        "string",
				"project":     "string",
				"issue_type":  "string",
				"summary":     "string",
				"description": "string",
				"auth":        "string", // "basic" (default) | "bearer"
				"email":       "string", // required when auth=basic
				"credential":  "string", // optional vault name override
			},
		},
		OutputSchema: packs.BasicSchema{
			Required: []string{"issue_key"},
			Properties: map[string]string{
				"issue_key": "string",
				"issue_id":  "string",
				"url":       "string",
			},
		},
		Handler: jiraCreateIssueHandler(v, eg),
	}
}

type jiraCreateIssueInput struct {
	Site        string `json:"site"`
	Project     string `json:"project"`
	IssueType   string `json:"issue_type"`
	Summary     string `json:"summary"`
	Description string `json:"description"`
	Auth        string `json:"auth"`
	Email       string `json:"email"`
	Credential  string `json:"credential"`
}

func jiraCreateIssueHandler(v *vault.Store, eg *security.EgressGuard) packs.HandlerFunc {
	return func(ctx context.Context, ec *packs.ExecutionContext) (json.RawMessage, error) {
		var in jiraCreateIssueInput
		if err := json.Unmarshal(ec.Input, &in); err != nil {
			return nil, &packs.PackError{Code: packs.CodeInvalidInput,
				Message: "input must be a JSON object: " + err.Error(), Cause: err}
		}
		in.Site = strings.ToLower(strings.TrimSpace(in.Site))
		in.Project = strings.TrimSpace(in.Project)
		in.IssueType = strings.TrimSpace(in.IssueType)
		in.Summary = strings.TrimSpace(in.Summary)
		in.Auth = strings.ToLower(strings.TrimSpace(in.Auth))
		in.Email = strings.TrimSpace(in.Email)

		// Required fields are checked before the vault lookup so the
		// typed-error contract test (empty input, nil vault) sees a
		// caller-fixable invalid_input.
		var missing []string
		if in.Site == "" {
			missing = append(missing, "site")
		}
		if in.Project == "" {
			missing = append(missing, "project")
		}
		if in.IssueType == "" {
			missing = append(missing, "issue_type")
		}
		if in.Summary == "" {
			missing = append(missing, "summary")
		}
		if len(missing) > 0 {
			return nil, &packs.PackError{Code: packs.CodeInvalidInput,
				Message: "missing required field(s): " + strings.Join(missing, ", ")}
		}
		if !jiraSitePattern.MatchString(in.Site) {
			return nil, &packs.PackError{Code: packs.CodeInvalidInput,
				Message: fmt.Sprintf("site %q is not a valid Jira Cloud site name; pass the <site> part of <site>.atlassian.net (lowercase letters, digits, hyphens)", in.Site)}
		}

		if in.Auth == "" {
			in.Auth = "basic"
		}
		switch in.Auth {
		case "basic":
			if in.Email == "" {
				return nil, &packs.PackError{Code: packs.CodeInvalidInput,
					Message: "email is required when auth is \"basic\" (Jira Cloud Basic auth is account email + API token)"}
			}
		case "bearer":
			// Nothing else to validate - the vault value is the token.
		default:
			return nil, &packs.PackError{Code: packs.CodeInvalidInput,
				Message: fmt.Sprintf("auth %q is not supported; use \"basic\" or \"bearer\"", in.Auth)}
		}

		token, err := resolveJiraToken(ctx, v, in.Credential)
		if err != nil {
			return nil, &packs.PackError{Code: packs.CodeInvalidInput, Message: err.Error(), Cause: err}
		}

		fields := map[string]any{
			"project":   map[string]any{"key": in.Project},
			"issuetype": map[string]any{"name": in.IssueType},
			"summary":   in.Summary,
		}
		if doc := jiraADFDescription(in.Description); doc != nil {
			fields["description"] = doc
		}
		payload, err := json.Marshal(map[string]any{"fields": fields})
		if err != nil {
			return nil, &packs.PackError{Code: packs.CodeHandlerFailed,
				Message: "encode jira request: " + err.Error(), Cause: err}
		}

		endpoint := strings.TrimRight(jiraBaseURL(in.Site), "/") + "/rest/api/3/issue"
		if eg != nil {
			if err := eg.CheckURL(ctx, endpoint); err != nil {
				return nil, &packs.PackError{Code: packs.CodeInvalidInput,
					Message: fmt.Sprintf("egress denied: %v", err), Cause: err}
			}
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return nil, &packs.PackError{Code: packs.CodeInvalidInput,
				Message: fmt.Sprintf("build request: %v", err), Cause: err}
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", jiraUserAgent)
		if in.Auth == "bearer" {
			req.Header.Set("Authorization", "Bearer "+token)
		} else {
			req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(in.Email+":"+token)))
		}

		client := &http.Client{Timeout: jiraHTTPTimeout}
		resp, err := client.Do(req)
		if err != nil {
			return nil, &packs.PackError{Code: packs.CodeHandlerFailed,
				Message: fmt.Sprintf("jira request: %v", err), Cause: err}
		}
		defer resp.Body.Close()

		body, err := io.ReadAll(io.LimitReader(resp.Body, jiraMaxResponseBytes))
		if err != nil {
			return nil, &packs.PackError{Code: packs.CodeHandlerFailed,
				Message: fmt.Sprintf("read jira response: %v", err), Cause: err}
		}

		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return nil, &packs.PackError{Code: packs.CodeCredentialInvalid,
				Message: fmt.Sprintf("jira rejected the credential or the account lacks permission (HTTP %d): %s", resp.StatusCode, jiraErrorDetail(body))}
		}
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			return nil, &packs.PackError{Code: packs.CodeHandlerFailed,
				Message: fmt.Sprintf("jira API POST /rest/api/3/issue: %d %s", resp.StatusCode, jiraErrorDetail(body))}
		}

		var parsed struct {
			ID   string `json:"id"`
			Key  string `json:"key"`
			Self string `json:"self"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, &packs.PackError{Code: packs.CodeHandlerFailed,
				Message: fmt.Sprintf("parse jira response: %v", err), Cause: err}
		}
		if parsed.Key == "" {
			return nil, &packs.PackError{Code: packs.CodeHandlerFailed,
				Message: "jira response did not include an issue key"}
		}
		return json.Marshal(map[string]string{
			"issue_key": parsed.Key,
			"issue_id":  parsed.ID,
			"url":       parsed.Self,
		})
	}
}

// resolveJiraToken reads the API token (or PAT / OAuth access token)
// out of the vault. The credential name may be overridden per call;
// the value never leaves this package except as an Authorization
// header.
func resolveJiraToken(ctx context.Context, v *vault.Store, explicit string) (string, error) {
	name := strings.TrimSpace(explicit)
	if name == "" {
		name = defaultJiraCred
	}
	if v == nil {
		return "", fmt.Errorf("vault is not configured; add the Jira API token under the %q credential", name)
	}
	res, err := v.ResolveByName(ctx, vault.Actor{Subject: "*"}, name)
	if err != nil {
		return "", fmt.Errorf("vault credential %q not found; add the Jira API token to the vault under that name", name)
	}
	token := strings.TrimSpace(string(res.Plaintext))
	if token == "" {
		return "", fmt.Errorf("vault credential %q is empty; store the Jira API token as its value", name)
	}
	return token, nil
}

// jiraADFDescription converts plain text into the Atlassian Document
// Format document the v3 API requires. One non-empty line becomes one
// paragraph. Returns nil for empty input so the caller omits the
// description field entirely (Jira rejects an empty document).
func jiraADFDescription(text string) map[string]any {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	var paragraphs []map[string]any
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		paragraphs = append(paragraphs, map[string]any{
			"type":    "paragraph",
			"content": []map[string]any{{"type": "text", "text": line}},
		})
	}
	if len(paragraphs) == 0 {
		return nil
	}
	return map[string]any{"type": "doc", "version": 1, "content": paragraphs}
}

// jiraErrorDetail flattens Jira's error envelope
// ({"errorMessages":[...],"errors":{"field":"reason"}}) into one
// human-readable line, so the agent sees why the call failed instead
// of a bare status code.
func jiraErrorDetail(body []byte) string {
	var parsed struct {
		ErrorMessages []string          `json:"errorMessages"`
		Errors        map[string]string `json:"errors"`
	}
	if err := json.Unmarshal(body, &parsed); err == nil {
		parts := append([]string{}, parsed.ErrorMessages...)
		for field, msg := range parsed.Errors {
			parts = append(parts, field+": "+msg)
		}
		if len(parts) > 0 {
			// Fixed order: map iteration is random, and the agent-facing
			// message should be stable across retries.
			sort.Strings(parts)
			return strings.Join(parts, "; ")
		}
	}
	return truncStr(string(body), 512)
}
