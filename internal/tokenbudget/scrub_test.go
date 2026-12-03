package tokenbudget_test

import (
	"encoding/json"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/FabianSchurig/bitbucket-cli/internal/tokenbudget"
)

const (
	realUUID    = "4f6c1a2b-9d3e-4c5f-8a7b-1c2d3e4f5a6b"
	realAccount = "557058:9a8b7c6d-5e4f-4a3b-8c2d-1e0f9a8b7c6d"
	realHash    = "59a891da3e36c0ffee1234567890abcdef123456"
)

func rawFixtures() *tokenbudget.Fixtures {
	user := `{"type":"user","display_name":"Jane Roe","nickname":"jroe","account_id":"` + realAccount + `",` +
		`"uuid":"{` + realUUID + `}","links":{"avatar":{"href":"https://secure.gravatar.com/avatar/abc?d=JR.png"},` +
		`"html":{"href":"https://bitbucket.org/%7B` + realUUID + `%7D/"}}}`
	pr := `{"type":"pullrequest","id":7,"title":"Fix login for Contoso portal","author":` + user + `,` +
		`"description":"Mail jane.roe@contoso.com about DEV-12. 客户机密 Ärger",` +
		`"summary":{"type":"rendered","markup":"markdown","raw":"See DEV-12","html":"<p>See <a href=\"https://contoso.atlassian.net/browse/DEV-12\">DEV-12</a> &amp; more ` +
		`<a href=\"&#109;&#97;&#105;&#108;&#116;&#111;&#58;&#106;&#114;&#64;&#120;&#46;&#105;&#111;\">&#106;&#114;&#64;&#120;&#46;&#105;&#111;</a> &#60;b&#62;</p>"},` +
		`"source":{"branch":{"name":"feature/login-fix"},"commit":{"hash":"59a891da3e36"},` +
		`"repository":{"type":"repository","name":"portal","full_name":"contoso/portal",` +
		`"links":{"html":{"href":"https://bitbucket.org/contoso/portal/branch/feature%2Flogin-fix"}}}},` +
		`"destination":{"branch":{"name":"main"}}}`
	diffstat := `{"values":[{"type":"diffstat","new":{"type":"commit_file","path":"src/auth/login.py"},"old":null}]}`
	commits := `{"values":[{"hash":"` + realHash + `","message":"Fix login\n","author":{"type":"author","raw":"Jane Roe <jane.roe@contoso.com>","user":` + user + `}}]}`
	patch := "From " + realHash + " Mon Sep 17 00:00:00 2001\n" +
		"From: Jane Roe <jane.roe@contoso.com>\n" +
		"Subject: [PATCH] Fix login\n" +
		"---\n" +
		" src/auth/login.py | 2 +-\n" +
		" 1 file changed, 1 insertion(+), 1 deletion(-)\n" +
		"\n" +
		"diff --git a/src/auth/login.py b/src/auth/login.py\n" +
		"index 1a2b3c4..5d6e7f8 100644\n" +
		"--- a/src/auth/login.py\n" +
		"+++ b/src/auth/login.py\n" +
		"@@ -1,2 +1,2 @@ def login(user):\n" +
		"-    return check(user)\n" +
		"+    return check(user, portal=\"Contoso\")\n"
	base := "https://api.bitbucket.org/2.0/repositories/contoso/portal"
	return &tokenbudget.Fixtures{
		Params: map[string]string{"workspace": "contoso", "repo_slug": "portal", "pull_request_id": "7"},
		Interactions: []tokenbudget.Interaction{
			{Method: "GET", URL: base + "/pullrequests/7", Status: 200, ContentType: "application/json", Body: []byte(pr)},
			{Method: "GET", URL: base + "/pullrequests/7/diffstat", Status: 302,
				Location: base + "/diffstat/contoso/portal:59a891da3e36%0D865e82d715f7?from_pullrequest_id=7"},
			{Method: "GET", URL: base + "/diffstat/contoso/portal:59a891da3e36%0D865e82d715f7?from_pullrequest_id=7", Status: 200, ContentType: "application/json", Body: []byte(diffstat)},
			{Method: "GET", URL: base + "/pullrequests/7/commits", Status: 200, ContentType: "application/json", Body: []byte(commits)},
			{Method: "GET", URL: base + "/pullrequests/7/patch", Status: 200, ContentType: "text/plain", Body: []byte(patch)},
		},
	}
}

func scrubbed(t *testing.T) *tokenbudget.Fixtures {
	t.Helper()
	out, err := tokenbudget.Scrub(rawFixtures(), map[string]string{"contoso": "acme", "portal": "sample-repo"})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func allText(f *tokenbudget.Fixtures) string {
	var sb strings.Builder
	for k, v := range f.Params {
		sb.WriteString(k + "=" + v + "\n")
	}
	for _, in := range f.Interactions {
		sb.WriteString(in.URL + "\n" + in.Location + "\n" + string(in.Body) + "\n")
	}
	return sb.String()
}

func TestScrub_RemovesPersonalAndCompanyData(t *testing.T) {
	text := allText(scrubbed(t))
	for _, leak := range []string{
		"contoso", "Contoso", "portal", "Jane", "Roe", "jroe", "jane.roe", "gravatar", "atlassian.net",
		realUUID, "9a8b7c6d", realHash, "59a891da3e36", "865e82d715f7", "1a2b3c4",
		"login", "feature", "DEV-12", "check(user", "客户机密", "Ärger", "&#106;", "jr@x.io", "mailto",
	} {
		if strings.Contains(text, leak) {
			t.Errorf("scrubbed fixtures still contain %q:\n%s", leak, text)
		}
	}
	for _, want := range []string{
		"User A", "user-a", "acme/sample-repo", tokenbudget.AvatarURL,
		"{00000000-0000-4000-8000-000000000001}", "000000:00000000-0000-4000-9000-000000000001",
		`"name":"main"`, "User A <noreply>", "From: User A <noreply>", "Subject: [PATCH] ",
		"@@ -1,2 +1,2 @@ ", "pull_request_id=7",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("scrubbed fixtures lack %q:\n%s", want, text)
		}
	}
}

func TestScrub_KeepsShapeAndConsistency(t *testing.T) {
	raw, out := rawFixtures(), scrubbed(t)
	if len(out.Interactions) != len(raw.Interactions) {
		t.Fatalf("interactions: %d, want %d", len(out.Interactions), len(raw.Interactions))
	}

	var before, after map[string]any
	if err := json.Unmarshal(raw.Interactions[0].Body, &before); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out.Interactions[0].Body, &after); err != nil {
		t.Fatalf("scrubbed JSON is invalid: %v", err)
	}
	if title := after["title"].(string); len(title) != len(before["title"].(string)) || title == before["title"] {
		t.Errorf("title %q not rewritten to the same length as %q", title, before["title"])
	}
	desc := after["description"].(string)
	if !strings.Contains(desc, " noreply ") {
		t.Errorf("e-mail address in description not replaced: %q", desc)
	}
	// Words in any script become ASCII filler words of the same length.
	if !regexp.MustCompile(`\. [a-z]{4} [A-Z][a-z]{4}$`).MatchString(desc) {
		t.Errorf("non-Latin words not rewritten to same-length filler: %q", desc)
	}
	html := after["summary"].(map[string]any)["html"].(string)
	if !strings.HasPrefix(html, "<p>") || !strings.Contains(html, `<a href="`) || !strings.Contains(html, "&amp;") || !strings.Contains(html, "&#60;") {
		t.Errorf("HTML structure not kept: %q", html)
	}

	// The 12-character PR hash is the prefix of the full commit hash, and the
	// redirect target is the next recorded URL.
	source := after["source"].(map[string]any)["commit"].(map[string]any)["hash"].(string)
	commits := string(out.Interactions[3].Body)
	if !strings.Contains(commits, `"hash":"`+source) {
		t.Errorf("short hash %s is not a prefix of the scrubbed commit hash:\n%s", source, commits)
	}
	if out.Interactions[1].Location != out.Interactions[2].URL {
		t.Errorf("redirect %q does not lead to %q", out.Interactions[1].Location, out.Interactions[2].URL)
	}

	// A file path maps to the same fake path in the diffstat and the patch.
	var stat struct {
		Values []struct {
			New struct{ Path string }
		}
	}
	if err := json.Unmarshal(out.Interactions[2].Body, &stat); err != nil {
		t.Fatal(err)
	}
	path := stat.Values[0].New.Path
	patch := string(out.Interactions[4].Body)
	if !strings.HasSuffix(path, ".py") || !strings.Contains(patch, "diff --git a/"+path+" b/"+path) || !strings.Contains(patch, " "+path+" | 2 +-") {
		t.Errorf("path %q not consistent in patch:\n%s", path, patch)
	}
	if strings.Count(patch, "\n") != strings.Count(string(raw.Interactions[4].Body), "\n") {
		t.Errorf("patch line count changed:\n%s", patch)
	}
	if out.Params["workspace"] != "acme" || out.Params["repo_slug"] != "sample-repo" || out.Params["pull_request_id"] != "7" {
		t.Errorf("params = %v", out.Params)
	}
}

func TestScrub_Deterministic(t *testing.T) {
	if a, b := scrubbed(t), scrubbed(t); !reflect.DeepEqual(a, b) {
		t.Errorf("two scrubs differ:\n%s\n---\n%s", allText(a), allText(b))
	}
}
