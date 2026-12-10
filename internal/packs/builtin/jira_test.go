// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The helmdeck contributors

package builtin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tosin2013/helmdeck/internal/packs"
	"github.com/tosin2013/helmdeck/internal/security"
	"github.com/tosin2013/helmdeck/internal/vault"
)

// jira_test.go pins the Jira Cloud REST API v3 call shape for
// jira.create_issue: endpoint, auth header, ADF description body, and
// each typed-error surface (invalid input, credential rejection,
// upstream 4xx/5xx, egress denial).
//
// Pattern per test follows github_handlers_test.go: override the
// jiraBaseURL seam to point at an httptest server, seed the vault,
// then invoke the pack handler directly so the wire shape is pinned
// without the engine in the way.

type stubJiraReq struct {
	Method string
	Path   string
	Auth   string
	Accept string
	CT     string
	UA     string
	Body   string
}

func stubJiraAPI(t *testing.T, status int, reply string) (*stubJiraReq, *int) {
	t.Helper()
	captured := &stubJiraReq{}
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		body, _ := io.ReadAll(r.Body)
		captured.Method = r.Method
		captured.Path = r.URL.Path
		captured.Auth = r.Header.Get("Authorization")
		captured.Accept = r.Header.Get("Accept")
		captured.CT = r.Header.Get("Content-Type")
		captured.UA = r.Header.Get("User-Agent")
		captured.Body = string(body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(reply))
	}))
	t.Cleanup(srv.Close)
	prev := jiraBaseURL
	jiraBaseURL = func(string) string { return srv.URL }
	t.Cleanup(func() { jiraBaseURL = prev })
	return captured, &hits
}

func runJiraPack(t *testing.T, pack *packs.Pack, input string) (json.RawMessage, error) {
	t.Helper()
	return pack.Handler(context.Background(), &packs.ExecutionContext{
		Pack:  pack,
		Input: json.RawMessage(input),
	})
}

func jiraVault(t *testing.T, name, token string) *vault.Store {
	t.Helper()
	return vaultWithCreds(t, vault.CreateInput{
		Name: name, Type: vault.TypeAPIKey, HostPattern: "*", Plaintext: []byte(token),
	})
}

func wantJiraPackErr(t *testing.T, err error, code packs.ErrorCode, substr string) {
	t.Helper()
	var perr *packs.PackError
	if !errors.As(err, &perr) {
		t.Fatalf("err = %v (%T); want *packs.PackError", err, err)
	}
	if perr.Code != code {
		t.Fatalf("code = %q; want %q (message: %s)", perr.Code, code, perr.Message)
	}
	if substr != "" && !strings.Contains(perr.Message, substr) {
		t.Fatalf("message %q does not contain %q", perr.Message, substr)
	}
}

// TestJiraCreateIssue_RequestShape is the happy path: POST to
// /rest/api/3/issue with Basic auth, the v3 ADF description document,
// and the response mapped to issue_key/issue_id/url.
func TestJiraCreateIssue_RequestShape(t *testing.T) {
	captured, hits := stubJiraAPI(t, 201,
		`{"id":"10042","key":"ENG-123","self":"https://acme.atlassian.net/rest/api/3/issue/10042"}`)
	v := jiraVault(t, defaultJiraCred, "tok-123")

	out, err := runJiraPack(t, JiraCreateIssue(v, permissiveEgressGuard()),
		`{"site":"acme","project":"ENG","issue_type":"Task","summary":"Broken build","description":"Line one\nLine two","email":"dev@example.com"}`)
	if err != nil {
		t.Fatalf("handler: %v", err)
	}
	if *hits != 1 {
		t.Fatalf("server hits = %d; want 1", *hits)
	}

	if captured.Method != "POST" {
		t.Errorf("Method = %q; want POST", captured.Method)
	}
	if captured.Path != "/rest/api/3/issue" {
		t.Errorf("Path = %q; want /rest/api/3/issue", captured.Path)
	}
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("dev@example.com:tok-123"))
	if captured.Auth != wantAuth {
		t.Errorf("Authorization = %q; want %q", captured.Auth, wantAuth)
	}
	if captured.Accept != "application/json" {
		t.Errorf("Accept = %q; want application/json", captured.Accept)
	}
	if captured.CT != "application/json" {
		t.Errorf("Content-Type = %q; want application/json", captured.CT)
	}
	if !strings.HasPrefix(captured.UA, "Helmdeck/") {
		t.Errorf("User-Agent = %q; want Helmdeck/ prefix", captured.UA)
	}

	var sent struct {
		Fields map[string]any `json:"fields"`
	}
	if err := json.Unmarshal([]byte(captured.Body), &sent); err != nil {
		t.Fatalf("request body is not JSON: %v (%s)", err, captured.Body)
	}
	project, _ := sent.Fields["project"].(map[string]any)
	if project["key"] != "ENG" {
		t.Errorf("fields.project = %v; want {key: ENG}", sent.Fields["project"])
	}
	issuetype, _ := sent.Fields["issuetype"].(map[string]any)
	if issuetype["name"] != "Task" {
		t.Errorf("fields.issuetype = %v; want {name: Task}", sent.Fields["issuetype"])
	}
	if sent.Fields["summary"] != "Broken build" {
		t.Errorf("fields.summary = %v", sent.Fields["summary"])
	}

	doc, ok := sent.Fields["description"].(map[string]any)
	if !ok {
		t.Fatalf("fields.description missing or wrong type: %v", sent.Fields["description"])
	}
	if doc["type"] != "doc" || doc["version"] != float64(1) {
		t.Errorf("description doc header = %v; want type doc, version 1", doc)
	}
	paras, _ := doc["content"].([]any)
	if len(paras) != 2 {
		t.Fatalf("description paragraphs = %d; want 2 (%v)", len(paras), doc["content"])
	}
	first, _ := paras[0].(map[string]any)
	firstContent, _ := first["content"].([]any)
	firstText, _ := firstContent[0].(map[string]any)
	if first["type"] != "paragraph" || firstText["text"] != "Line one" {
		t.Errorf("first paragraph = %v; want paragraph with text %q", first, "Line one")
	}

	var got struct {
		IssueKey string `json:"issue_key"`
		IssueID  string `json:"issue_id"`
		URL      string `json:"url"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("output is not JSON: %v (%s)", err, out)
	}
	if got.IssueKey != "ENG-123" || got.IssueID != "10042" {
		t.Errorf("output = %+v; want ENG-123/10042", got)
	}
	if got.URL != "https://acme.atlassian.net/rest/api/3/issue/10042" {
		t.Errorf("url = %q", got.URL)
	}
}

// TestJiraCreateIssue_NoDescriptionOmitsField — Jira rejects an empty
// ADF document, so whitespace-only input must leave the field out
// entirely rather than send {"type":"doc","content":[]}.
func TestJiraCreateIssue_NoDescriptionOmitsField(t *testing.T) {
	captured, _ := stubJiraAPI(t, 201, `{"id":"1","key":"ENG-1","self":"https://acme.atlassian.net/rest/api/3/issue/1"}`)
	v := jiraVault(t, defaultJiraCred, "tok")

	if _, err := runJiraPack(t, JiraCreateIssue(v, permissiveEgressGuard()),
		`{"site":"acme","project":"ENG","issue_type":"Task","summary":"S","description":"  \r\n \r\n","email":"a@b.c"}`); err != nil {
		t.Fatalf("handler: %v", err)
	}
	var sent struct {
		Fields map[string]any `json:"fields"`
	}
	_ = json.Unmarshal([]byte(captured.Body), &sent)
	if _, present := sent.Fields["description"]; present {
		t.Errorf("fields.description present for empty input: %v", sent.Fields["description"])
	}
}

// TestJiraCreateIssue_DescriptionCRLFAndBlankLines — CRLF input and
// blank lines collapse to one paragraph per non-empty line.
func TestJiraCreateIssue_DescriptionCRLFAndBlankLines(t *testing.T) {
	captured, _ := stubJiraAPI(t, 201, `{"id":"1","key":"ENG-1","self":"https://acme.atlassian.net/rest/api/3/issue/1"}`)
	v := jiraVault(t, defaultJiraCred, "tok")

	desc := "one\r\n\r\n   \r\ntwo"
	input, _ := json.Marshal(map[string]string{
		"site": "acme", "project": "ENG", "issue_type": "Task",
		"summary": "S", "description": desc, "email": "a@b.c",
	})
	if _, err := runJiraPack(t, JiraCreateIssue(v, permissiveEgressGuard()), string(input)); err != nil {
		t.Fatalf("handler: %v", err)
	}
	var sent struct {
		Fields map[string]any `json:"fields"`
	}
	_ = json.Unmarshal([]byte(captured.Body), &sent)
	doc, _ := sent.Fields["description"].(map[string]any)
	paras, _ := doc["content"].([]any)
	if len(paras) != 2 {
		t.Fatalf("paragraphs = %d; want 2 (%v)", len(paras), doc["content"])
	}
}

// TestJiraCreateIssue_BearerAuth — auth=bearer sends the vault value
// as a Bearer token (Data Center PAT / OAuth 2.0 access token) and
// requires no email.
func TestJiraCreateIssue_BearerAuth(t *testing.T) {
	captured, _ := stubJiraAPI(t, 201, `{"id":"1","key":"ENG-1","self":"https://acme.atlassian.net/rest/api/3/issue/1"}`)
	v := jiraVault(t, defaultJiraCred, "pat-abc")

	if _, err := runJiraPack(t, JiraCreateIssue(v, permissiveEgressGuard()),
		`{"site":"acme","project":"ENG","issue_type":"Bug","summary":"S","auth":"bearer"}`); err != nil {
		t.Fatalf("handler: %v", err)
	}
	if captured.Auth != "Bearer pat-abc" {
		t.Errorf("Authorization = %q; want Bearer pat-abc", captured.Auth)
	}
}

// TestJiraCreateIssue_ExplicitCredential — the credential name can be
// overridden per call, which is how one deployment holds tickets for
// several Jira sites.
func TestJiraCreateIssue_ExplicitCredential(t *testing.T) {
	captured, _ := stubJiraAPI(t, 201, `{"id":"1","key":"ENG-1","self":"https://acme.atlassian.net/rest/api/3/issue/1"}`)
	v := jiraVault(t, "acme-jira", "other-tok")

	if _, err := runJiraPack(t, JiraCreateIssue(v, permissiveEgressGuard()),
		`{"site":"acme","project":"ENG","issue_type":"Task","summary":"S","email":"a@b.c","credential":"acme-jira"}`); err != nil {
		t.Fatalf("handler: %v", err)
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("a@b.c:other-tok"))
	if captured.Auth != want {
		t.Errorf("Authorization = %q; want %q", captured.Auth, want)
	}
}

// TestJiraCreateIssue_ValidationErrors covers every caller-fixable
// failure. Each case must fail before the network call: no server hit.
func TestJiraCreateIssue_ValidationErrors(t *testing.T) {
	cases := []struct {
		name   string
		pack   *packs.Pack
		input  string
		substr string
	}{
		{
			name:   "empty input",
			input:  `{}`,
			substr: "missing required field(s): site, project, issue_type, summary",
		},
		{
			name:   "site with dot",
			input:  `{"site":"evil.example.com","project":"ENG","issue_type":"Task","summary":"S"}`,
			substr: "not a valid Jira Cloud site name",
		},
		{
			name:   "site with slash",
			input:  `{"site":"acme/../x","project":"ENG","issue_type":"Task","summary":"S"}`,
			substr: "not a valid Jira Cloud site name",
		},
		{
			name:   "site with at sign",
			input:  `{"site":"acme@evil","project":"ENG","issue_type":"Task","summary":"S"}`,
			substr: "not a valid Jira Cloud site name",
		},
		{
			name:   "basic without email",
			input:  `{"site":"acme","project":"ENG","issue_type":"Task","summary":"S"}`,
			substr: "email is required when auth is \"basic\"",
		},
		{
			name:   "unsupported auth",
			input:  `{"site":"acme","project":"ENG","issue_type":"Task","summary":"S","auth":"oauth"}`,
			substr: "auth \"oauth\" is not supported",
		},
		{
			name:   "missing credential",
			input:  `{"site":"acme","project":"ENG","issue_type":"Task","summary":"S","email":"a@b.c"}`,
			substr: "vault credential \"jira-api-token\" not found",
		},
	}
	// One stub server serves every case; the assertion is that it is
	// never hit.
	_, hits := stubJiraAPI(t, 201, `{"id":"1","key":"ENG-1"}`)
	v := jiraVault(t, "some-other-token", "x")

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := *hits
			_, err := runJiraPack(t, JiraCreateIssue(v, permissiveEgressGuard()), tc.input)
			wantJiraPackErr(t, err, packs.CodeInvalidInput, tc.substr)
			if *hits != before {
				t.Errorf("server was called for an invalid input")
			}
		})
	}
}

// TestJiraCreateIssue_NilVault — a deployment without a vault gets an
// actionable setup message, not a panic.
func TestJiraCreateIssue_NilVault(t *testing.T) {
	_, err := runJiraPack(t, JiraCreateIssue(nil, nil),
		`{"site":"acme","project":"ENG","issue_type":"Task","summary":"S","email":"a@b.c"}`)
	wantJiraPackErr(t, err, packs.CodeInvalidInput, "vault is not configured")
}

// TestJiraCreateIssue_UpstreamErrors maps each HTTP failure onto the
// typed-error contract: 401/403 mean the stored credential is dead,
// everything else is a handler failure carrying Jira's error detail.
func TestJiraCreateIssue_UpstreamErrors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		reply  string
		code   packs.ErrorCode
		substr string
	}{
		{
			name:   "400 bad request includes field errors",
			status: 400,
			reply:  `{"errorMessages":["Field 'summary' cannot be set."],"errors":{"summary":"You cannot set the summary."}}`,
			code:   packs.CodeHandlerFailed,
			substr: "summary: You cannot set the summary.",
		},
		{
			name:   "401 dead credential",
			status: 401,
			reply:  `{"errorMessages":["You are not authenticated."]}`,
			code:   packs.CodeCredentialInvalid,
			substr: "HTTP 401",
		},
		{
			name:   "403 no permission",
			status: 403,
			reply:  `{"errorMessages":["You do not have permission to create issues in this project."]}`,
			code:   packs.CodeCredentialInvalid,
			substr: "lacks permission",
		},
		{
			name:   "404 unknown project",
			status: 404,
			reply:  `{"errorMessages":["The project does not exist."]}`,
			code:   packs.CodeHandlerFailed,
			substr: "404",
		},
		{
			name:   "500 not JSON",
			status: 500,
			reply:  `<html>oops</html>`,
			code:   packs.CodeHandlerFailed,
			substr: "500",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubJiraAPI(t, tc.status, tc.reply)
			v := jiraVault(t, defaultJiraCred, "tok")
			_, err := runJiraPack(t, JiraCreateIssue(v, permissiveEgressGuard()),
				`{"site":"acme","project":"ENG","issue_type":"Task","summary":"S","email":"a@b.c"}`)
			wantJiraPackErr(t, err, tc.code, tc.substr)
		})
	}
}

// TestJiraCreateIssue_ResponseWithoutKey — a 2xx without `key` is not
// a usable issue; surface it as handler_failed rather than returning
// an empty required output field.
func TestJiraCreateIssue_ResponseWithoutKey(t *testing.T) {
	stubJiraAPI(t, 201, `{"id":"10042"}`)
	v := jiraVault(t, defaultJiraCred, "tok")
	_, err := runJiraPack(t, JiraCreateIssue(v, permissiveEgressGuard()),
		`{"site":"acme","project":"ENG","issue_type":"Task","summary":"S","email":"a@b.c"}`)
	wantJiraPackErr(t, err, packs.CodeHandlerFailed, "did not include an issue key")
}

// TestJiraCreateIssue_EgressDenied — a site that resolves to a cloud
// metadata address is refused before the request is built.
func TestJiraCreateIssue_EgressDenied(t *testing.T) {
	_, hits := stubJiraAPI(t, 201, `{"id":"1","key":"ENG-1"}`)
	v := jiraVault(t, defaultJiraCred, "tok")
	guard := security.New(security.WithResolver(stubFixedResolver{ip: "169.254.169.254"}))

	_, err := runJiraPack(t, JiraCreateIssue(v, guard),
		`{"site":"acme","project":"ENG","issue_type":"Task","summary":"S","email":"a@b.c"}`)
	wantJiraPackErr(t, err, packs.CodeInvalidInput, "egress denied")
	if *hits != 0 {
		t.Errorf("server hits = %d; want 0", *hits)
	}
}

// TestJiraCreateIssue_Registration pins the pack's declared surface so
// a rename or schema drift breaks here first.
func TestJiraCreateIssue_Registration(t *testing.T) {
	p := JiraCreateIssue(nil, nil)
	if p.Name != "jira.create_issue" || p.Version != "v1" {
		t.Errorf("pack = %s/%s; want jira.create_issue/v1", p.Name, p.Version)
	}
	if p.NeedsSession {
		t.Error("NeedsSession = true; Jira is a pure HTTP pack")
	}
	in, ok := p.InputSchema.(packs.BasicSchema)
	if !ok {
		t.Fatalf("InputSchema = %T; want packs.BasicSchema", p.InputSchema)
	}
	for _, field := range []string{"site", "project", "issue_type", "summary"} {
		found := false
		for _, r := range in.Required {
			if r == field {
				found = true
			}
		}
		if !found {
			t.Errorf("input schema does not require %q", field)
		}
	}
	for _, field := range []string{"site", "project", "issue_type", "summary", "description", "auth", "email", "credential"} {
		if in.Properties[field] != "string" {
			t.Errorf("input property %q = %q; want string", field, in.Properties[field])
		}
	}
	out, ok := p.OutputSchema.(packs.BasicSchema)
	if !ok {
		t.Fatalf("OutputSchema = %T; want packs.BasicSchema", p.OutputSchema)
	}
	for _, field := range []string{"issue_key", "issue_id", "url"} {
		if out.Properties[field] != "string" {
			t.Errorf("output property %q = %q; want string", field, out.Properties[field])
		}
	}
}
