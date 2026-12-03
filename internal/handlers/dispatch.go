// Package handlers implements the Bitbucket API dispatch layer for each CLI command.
package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"

	"github.com/go-resty/resty/v2"

	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/output"
)

// internalAPIMarker is the URL substring that identifies Bitbucket's
// undocumented internal API (https://bitbucket.org/!api/internal/...).
// Requests to these endpoints require csrftoken + cloud.session.token cookie
// auth and the X-CSRFToken header — HTTP Basic Auth is rejected.
const internalAPIMarker = "/!api/internal/"

// isInternalAPI reports whether the given URL targets a Bitbucket internal
// API endpoint that requires cookie-based authentication.
func isInternalAPI(url string) bool {
	return strings.Contains(url, internalAPIMarker)
}

// Request holds all parameters for a Dispatch call.
type Request struct {
	Method      string
	URLTemplate string
	PathParams  map[string]string
	QueryParams map[string]string
	// ExplicitQuery sends every QueryParams entry. Without it, entries that
	// are "", "0" or "false" are dropped (the Terraform provider relies on
	// this).
	ExplicitQuery bool
	Body          string
	// BodyEnvelope, when set, wraps the JSON body as {"<BodyEnvelope>": body}
	// before sending (e.g. Bitbucket's environment update expects
	// {"change": {...}}). A body that is already enveloped is sent unchanged.
	BodyEnvelope string
	// Multipart sends the request as multipart/form-data (x-bb-multipart-files):
	// the query parameters become form fields and each of Files becomes a file
	// field named after its repository path, as Bitbucket's /src endpoint expects.
	Multipart bool
	Files     []UploadFile
	// Paginated marks a list operation: Retrieve follows its "next" links
	// and applies the budget. Other page-shaped responses are returned as
	// their first page.
	Paginated bool
	// Headers are sent with every request (e.g. Range) and survive
	// redirects; Go's client drops only credentials on another host.
	// Authorization and Cookie are ignored: credentials come from the
	// client alone.
	Headers map[string]string
	// MaxBytes caps a response body; a larger one fails with
	// ErrResponseTooLarge. 0 means no limit.
	MaxBytes int
}

// ErrResponseTooLarge is wrapped by errors for a response body larger than
// Request.MaxBytes.
var ErrResponseTooLarge = errors.New("response body too large")

// pageResult holds extracted pagination data from a response.
type pageResult struct {
	url     string // the URL fetched, with its query
	values  []any
	nextURL string
	total   *int
}

// Dispatch performs a generic Bitbucket API request and renders the
// response.
//
// It substitutes {param} placeholders in the URL template with path params,
// sets query parameters, sends body for POST/PUT/PATCH, and follows every
// page of Bitbucket's cursor-based pagination.
func Dispatch(ctx context.Context, c *client.BBClient, r Request) error {
	result, err := DispatchRaw(ctx, c, r)
	if err != nil {
		return err
	}
	if result == nil {
		fmt.Println("OK")
		return nil
	}
	return output.Render(result)
}

// DispatchRaw performs a generic Bitbucket API request and returns the raw
// parsed response: a single object, the raw text of a non-JSON response, nil
// for an empty response, or the items of every page ([]any) of a paginated
// list. It is Retrieve with an Unlimited budget.
func DispatchRaw(ctx context.Context, c *client.BBClient, r Request) (any, error) {
	res, err := Retrieve(ctx, c, r, Unlimited, "")
	if err != nil {
		return nil, err
	}
	return res.Value, nil
}

func fetchResult(ctx context.Context, c *client.BBClient, r Request, fetchURL, baseURL string) (any, *pageResult, error) {
	resp, err := send(ctx, c, r, fetchURL, baseURL)
	if err != nil {
		return nil, nil, err
	}

	result, nonJSON, err := parseResponseRaw(resp)
	if err != nil {
		return nil, nil, err
	}
	if nonJSON || result == nil {
		// Return raw text (e.g. diff/patch) without pagination.
		return result, nil, nil
	}

	page := extractPage(result)
	if page != nil && resp.RawResponse != nil && resp.RawResponse.Request != nil {
		page.url = resp.RawResponse.Request.URL.String()
	}
	return result, page, nil
}

// send executes one request and turns a non-2xx response into an error.
func send(ctx context.Context, c *client.BBClient, r Request, fetchURL, baseURL string) (*resty.Response, error) {
	resp, err := executeRequest(ctx, c, r, fetchURL, baseURL)
	if errors.Is(err, resty.ErrResponseBodyTooLarge) {
		return nil, fmt.Errorf("%s %s: %w (limit %d bytes)", r.Method, fetchURL, ErrResponseTooLarge, r.MaxBytes)
	}
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", r.Method, fetchURL, err)
	}
	if resp.IsError() {
		return nil, client.ParseError(resp)
	}
	return resp, nil
}

// ApplyBodyEnvelope wraps a JSON body under the envelope key. Bodies that are
// empty, not valid JSON, or already a single-key object using the envelope key
// are returned unchanged, so callers may pass either shape.
func ApplyBodyEnvelope(body, envelope string) string {
	if envelope == "" || strings.TrimSpace(body) == "" {
		return body
	}
	var parsed any
	if err := UnmarshalUseNumber([]byte(body), &parsed); err != nil {
		return body
	}
	if m, ok := parsed.(map[string]any); ok && len(m) == 1 {
		if _, wrapped := m[envelope]; wrapped {
			return body
		}
	}
	wrapped, err := json.Marshal(map[string]any{envelope: parsed})
	if err != nil {
		return body
	}
	return string(wrapped)
}

// UnmarshalUseNumber is json.Unmarshal with numbers decoded as json.Number, so
// integers above 2^53 survive a decode/encode round trip unchanged.
func UnmarshalUseNumber(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("invalid character after top-level value")
	}
	return nil
}

// buildURL substitutes {param} placeholders in a URL template, escaping each
// path parameter value with url.PathEscape so characters like '#', '?' or '%'
// cannot alter the target URL path.
func buildURL(template string, pathParams map[string]string) string {
	resolved := template
	for k, v := range pathParams {
		resolved = strings.ReplaceAll(resolved, "{"+k+"}", url.PathEscape(v))
	}
	return resolved
}

// ResolveURL returns the exact path (with escaped path parameters and sorted
// query string, unless Multipart sends query params as form fields) that
// Dispatch and Retrieve send for r.
func ResolveURL(r Request) string {
	resolved := buildURL(r.URLTemplate, r.PathParams)
	if len(r.QueryParams) == 0 || r.Multipart {
		return resolved
	}
	q := url.Values{}
	for k, v := range r.QueryParams {
		if !r.ExplicitQuery && (v == "" || v == "0" || v == "false") {
			continue
		}
		q.Set(k, v)
	}
	if enc := q.Encode(); enc != "" {
		return resolved + "?" + enc
	}
	return resolved
}

// executeRequest builds and executes a single HTTP request.
// Query params are only set on the first request; pagination URLs already contain them.
//
// Authentication is selected per request based on the URL:
//   - /!api/internal/...  → cookie + X-CSRFToken auth (Basic Auth not sent)
//   - everything else     → HTTP Basic Auth using the client's Username/Token
//
// Auth is applied per-request rather than client-level so that internal-API
// requests do not inherit a stray Authorization header (the internal endpoint
// returns 401 when both cookies and Basic Auth are present).
func executeRequest(ctx context.Context, c *client.BBClient, r Request, fetchURL, baseURL string) (*resty.Response, error) {
	newRequest := func(withPublicAuth bool) (*resty.Request, error) {
		req := c.R().SetContext(ctx)
		for k, v := range r.Headers {
			if !strings.EqualFold(k, "Authorization") && !strings.EqualFold(k, "Cookie") {
				req.SetHeader(k, v)
			}
		}
		if r.MaxBytes > 0 {
			req.SetResponseBodyLimit(r.MaxBytes)
		}

		if isInternalAPI(fetchURL) {
			if c.CSRFToken == "" || c.CloudSessionToken == "" {
				return nil, fmt.Errorf(
					"%w: internal Bitbucket API endpoint %s requires cookie auth: "+
						"set BITBUCKET_CSRF_TOKEN and BITBUCKET_CLOUD_SESSION_TOKEN "+
						"(HTTP Basic Auth is not supported by /!api/internal/ endpoints)",
					client.ErrAuthRequired, fetchURL,
				)
			}
			applyInternalAPIAuth(req, c)
		} else if withPublicAuth {
			applyBasicAuth(req, c)
		}

		if r.Multipart {
			setMultipartForm(req, r)
			return req, nil
		}

		if fetchURL == baseURL {
			for k, v := range r.QueryParams {
				if r.sendsQueryValue(v) {
					req = req.SetQueryParam(k, v)
				}
			}
		}

		if r.Body != "" && (r.Method == "POST" || r.Method == "PUT" || r.Method == "PATCH") {
			req = req.SetHeader("Content-Type", "application/json").SetBody(r.Body)
		}

		return req, nil
	}

	req, err := newRequest(true)
	if err != nil {
		return nil, err
	}
	resp, err := req.Execute(r.Method, fetchURL)
	if err == nil && c.Token != "" && shouldRetryWithoutAuth(r.Method, fetchURL, resp) {
		req, err = newRequest(false)
		if err != nil {
			return nil, err
		}
		return req.Execute(r.Method, fetchURL)
	}

	return resp, err
}

// setMultipartForm moves the request's parameters into a multipart/form-data
// body. Parameters are filtered as they are for query strings.
func setMultipartForm(req *resty.Request, r Request) {
	form := map[string]string{}
	for k, v := range r.QueryParams {
		if r.sendsQueryValue(v) {
			form[k] = v
		}
	}
	req.SetMultipartFormData(form)
	for _, f := range r.Files {
		if f.LocalPath != "" {
			req.SetFile(f.RepoPath, f.LocalPath)
			continue
		}
		req.SetFileReader(f.RepoPath, path.Base(f.RepoPath), bytes.NewReader(f.Content))
	}
}

func (r Request) sendsQueryValue(v string) bool {
	return r.ExplicitQuery || (v != "" && v != "0" && v != "false")
}

func shouldRetryWithoutAuth(method, url string, resp *resty.Response) bool {
	return (method == http.MethodGet || method == http.MethodHead) &&
		!isInternalAPI(url) &&
		resp.StatusCode() == http.StatusForbidden &&
		strings.Contains(resp.String(), "This resource does not support authentication using the provided token")
}

// applyBasicAuth sets auth on the request from the client's credentials:
//   - Username + Token → HTTP Basic Auth (API tokens, app passwords)
//   - Token alone      → Bearer auth (workspace/repository access tokens)
//
// Does nothing when no token is configured (the request will go out
// unauthenticated and the server will return 401 — that's fine, we don't
// want to silently invent credentials).
func applyBasicAuth(req *resty.Request, c *client.BBClient) {
	c.ApplyAuth(req)
}

// applyInternalAPIAuth configures req with the cookies and headers required
// by Bitbucket's internal API. No Authorization header is set, because the
// internal endpoint returns 401 when an Authorization header is present
// alongside the cookies.
func applyInternalAPIAuth(req *resty.Request, c *client.BBClient) {
	req.SetHeader("Accept", "application/json").
		SetHeader("X-CSRFToken", c.CSRFToken).
		SetHeader("X-Requested-With", "XMLHttpRequest").
		SetHeader("Referer", "https://bitbucket.org/").
		SetHeader("Sec-Fetch-Dest", "empty").
		SetHeader("Sec-Fetch-Mode", "cors").
		SetHeader("Sec-Fetch-Site", "same-origin").
		SetCookie(&http.Cookie{Name: "csrftoken", Value: c.CSRFToken}).
		SetCookie(&http.Cookie{Name: "cloud.session.token", Value: c.CloudSessionToken})
}

// parseResponseRaw handles empty and non-JSON responses.
// Returns the parsed result, or nonJSON=true if the response is not JSON.
func parseResponseRaw(resp *resty.Response) (result any, nonJSON bool, err error) {
	respBody := resp.Body()
	if len(respBody) == 0 {
		return nil, false, nil
	}

	ct := resp.Header().Get("Content-Type")
	if !strings.Contains(ct, "json") {
		return string(respBody), true, nil
	}

	var parsed any
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, false, fmt.Errorf("parsing response: %w", err)
	}
	return parsed, false, nil
}

// extractPage checks whether result is a paginated Bitbucket response
// with a {"values": [...], "next": "..."} shape.
func extractPage(result any) *pageResult {
	m, ok := result.(map[string]any)
	if !ok {
		return nil
	}
	values, ok := m["values"]
	if !ok {
		return nil
	}
	arr, ok := values.([]any)
	if !ok {
		return nil
	}
	page := &pageResult{values: arr}
	if next, ok := m["next"].(string); ok && next != "" {
		page.nextURL = next
	}
	if size, ok := m["size"].(float64); ok {
		total := int(size)
		page.total = &total
	}
	return page
}

// SetNested sets a value in a nested map using a dot-separated path.
// E.g., SetNested(m, "content.raw", "hello") produces {"content": {"raw": "hello"}}.
// If the value is a string that looks like a JSON array or object, it is parsed
// so that the resulting body contains the structured value rather than a raw string.
func SetNested(m map[string]any, path string, value any) {
	value = parseNestedValue(value)
	parts := strings.Split(path, ".")
	current := m
	for i, p := range parts {
		if i == len(parts)-1 {
			current[p] = value
			continue
		}
		current = ensureNestedMap(current, p)
	}
}

func parseNestedValue(value any) any {
	s, ok := value.(string)
	if !ok || len(s) == 0 || (s[0] != '[' && s[0] != '{') {
		return value
	}

	var parsed any
	if err := json.Unmarshal([]byte(s), &parsed); err != nil {
		return value
	}
	return parsed
}

// ensureNestedMap returns the map stored under key, creating it when absent.
// A non-map value already stored under key (e.g. a scalar flag "target" set
// alongside "target.hash") is replaced rather than causing a panic.
func ensureNestedMap(current map[string]any, key string) map[string]any {
	if sub, ok := current[key].(map[string]any); ok {
		return sub
	}

	sub := map[string]any{}
	current[key] = sub
	return sub
}

// GetNested retrieves a value from a nested map using a dot-separated path.
// Returns the value and true if found, or nil and false otherwise.
func GetNested(m map[string]any, path string) (any, bool) {
	parts := strings.Split(path, ".")
	current := any(m)
	for _, p := range parts {
		cm, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		current, ok = cm[p]
		if !ok {
			return nil, false
		}
	}
	return current, true
}
