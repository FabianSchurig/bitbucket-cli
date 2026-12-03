// Package tokenbudget measures how many tokens bb-mcp responses cost an LLM
// and checks them against budgets. It replays recorded Bitbucket responses
// through the client's HTTP transport so sessions run offline in tests.
package tokenbudget

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// IndexFile is the name of the fixture index inside a fixture directory.
const IndexFile = "fixtures.json"

// Fixtures is a recorded set of Bitbucket HTTP exchanges plus the session
// parameters (workspace, repo_slug, pull_request_id, …) that reproduce them.
type Fixtures struct {
	Params       map[string]string `json:"params"`
	Interactions []Interaction     `json:"interactions"`
}

// Interaction is one recorded HTTP exchange. Body is stored in its own file
// (BodyFile) so fixtures stay readable in review.
type Interaction struct {
	Method      string `json:"method"`
	URL         string `json:"url"`
	Status      int    `json:"status"`
	ContentType string `json:"content_type,omitempty"`
	Location    string `json:"location,omitempty"`
	BodyFile    string `json:"body_file,omitempty"`
	Body        []byte `json:"-"`
}

// IsJSON reports whether the interaction body is JSON.
func (i Interaction) IsJSON() bool {
	return strings.Contains(i.ContentType, "json")
}

// LoadFixtures reads the fixtures in dir (IndexFile plus body files).
func LoadFixtures(dir string) (*Fixtures, error) {
	data, err := os.ReadFile(filepath.Join(dir, IndexFile))
	if err != nil {
		return nil, fmt.Errorf("reading fixtures: %w", err)
	}
	var f Fixtures
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", IndexFile, err)
	}
	for i := range f.Interactions {
		in := &f.Interactions[i]
		if in.BodyFile == "" {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, in.BodyFile))
		if err != nil {
			return nil, fmt.Errorf("reading body of %s %s: %w", in.Method, in.URL, err)
		}
		in.Body = body
	}
	return &f, nil
}

// SaveFixtures writes f to dir, replacing any previous fixtures there. JSON
// bodies are indented; other bodies are written verbatim.
func SaveFixtures(dir string, f *Fixtures) error {
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("clearing %s: %w", dir, err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating %s: %w", dir, err)
	}
	out := Fixtures{Params: f.Params, Interactions: make([]Interaction, len(f.Interactions))}
	for i, in := range f.Interactions {
		in.BodyFile = ""
		if len(in.Body) > 0 {
			body := in.Body
			ext := "txt"
			if in.IsJSON() {
				ext = "json"
				body = indentJSON(body)
			}
			in.BodyFile = fmt.Sprintf("%02d-%s.%s", i+1, bodyName(in.URL), ext)
			if err := os.WriteFile(filepath.Join(dir, in.BodyFile), body, 0o644); err != nil {
				return fmt.Errorf("writing %s: %w", in.BodyFile, err)
			}
		}
		out.Interactions[i] = in
	}
	index, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, IndexFile), append(index, '\n'), 0o644)
}

func indentJSON(body []byte) []byte {
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		return body
	}
	out, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return body
	}
	return append(out, '\n')
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

// bodyName derives a file name from the request path below the repository,
// e.g. ".../repositories/w/r/pullrequests/1/diffstat" → "pullrequests-1-diffstat".
func bodyName(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "body"
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i, p := range parts {
		if p == "repositories" && i+3 <= len(parts) {
			parts = parts[i+3:]
			break
		}
	}
	name := strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(strings.Join(parts, "-")), "-"), "-")
	if len(name) > 60 {
		name = name[:60]
	}
	if name == "" {
		return "repository"
	}
	return name
}

// RequestKey identifies a request independent of query parameter order.
func RequestKey(method, rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return method + " " + rawURL
	}
	u.RawQuery = u.Query().Encode()
	u.Fragment = ""
	return strings.ToUpper(method) + " " + u.String()
}
