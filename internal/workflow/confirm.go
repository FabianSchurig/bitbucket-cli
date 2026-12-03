package workflow

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
)

// WorkflowKeyEnv names the environment variable supplying the HMAC key for
// write-workflow confirmation tokens. When unset, a random per-process key
// is used.
const WorkflowKeyEnv = "BB_MCP_WORKFLOW_KEY"

// DefaultConfirmTTL is how long a write-workflow confirmation token stays
// valid before a fresh plan and confirmation are required.
const DefaultConfirmTTL = 10 * time.Minute

var defaultConfirmKey = func() []byte {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	return key
}()

// PlannedAction is one resolved side effect of a write or destructive
// workflow step, computed before any side effect is performed.
type PlannedAction struct {
	Step     string   `json:"step"`
	Kind     string   `json:"kind"`
	Op       string   `json:"op,omitempty"`
	Method   string   `json:"method,omitempty"`
	Path     string   `json:"path,omitempty"`
	Body     string   `json:"body,omitempty"`
	Command  string   `json:"command,omitempty"`
	Remote   string   `json:"remote,omitempty"`
	FetchURL string   `json:"fetch_url,omitempty"`
	PushURLs []string `json:"push_urls,omitempty"`
	Branch   string   `json:"branch,omitempty"`
	Commit   string   `json:"commit,omitempty"`
}

// Plan describes the resolved write actions of a write or destructive
// workflow before execution, together with the signed confirmation token.
type Plan struct {
	Workflow  string          `json:"workflow"`
	Tier      catalog.Tier    `json:"tier"`
	Actions   []PlannedAction `json:"actions"`
	Hash      string          `json:"hash"`
	Token     string          `json:"token"`
	ExpiresAt time.Time       `json:"expires_at"`
	// Rejected explains why a supplied confirmation token was not accepted.
	// Empty on the first call without a token.
	Rejected string `json:"rejected,omitempty"`
}

// Format renders the plan as human-readable text. When includeToken is true,
// the confirmation token and expiry are appended as metadata lines.
func (p *Plan) Format(target Target, includeToken bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s (plan — tier: %s): %s\n", p.Workflow, p.Tier, target)
	b.WriteString("No changes have been made. Review the planned actions below before confirming.\n")
	if p.Rejected != "" {
		fmt.Fprintf(&b, "# rejected: %s — fresh plan generated below\n", p.Rejected)
	}
	b.WriteString("\n")
	for i, a := range p.Actions {
		switch {
		case a.Command != "":
			line := fmt.Sprintf("%d. [%s] %s", i+1, a.Step, a.Command)
			if a.Commit != "" {
				short := a.Commit
				if len(short) > 12 {
					short = short[:12]
				}
				line += fmt.Sprintf(" (commit %s)", short)
			}
			if len(a.PushURLs) > 0 {
				line += fmt.Sprintf(" -> %s", strings.Join(a.PushURLs, ", "))
			} else if a.FetchURL != "" {
				line += fmt.Sprintf(" <- %s", a.FetchURL)
			}
			b.WriteString(line + "\n")
		case a.Method != "":
			fmt.Fprintf(&b, "%d. [%s] %s %s", i+1, a.Step, a.Method, a.Path)
			if a.Op != "" {
				fmt.Fprintf(&b, " (%s)", a.Op)
			}
			b.WriteString("\n")
			if a.Body != "" {
				fmt.Fprintf(&b, "   body: %s\n", a.Body)
			}
		default:
			fmt.Fprintf(&b, "%d. [%s] %s\n", i+1, a.Step, a.Kind)
		}
	}
	if includeToken {
		fmt.Fprintf(&b, "\n# confirm: %s\n", p.Token)
		fmt.Fprintf(&b, "# expires: %s\n", p.ExpiresAt.UTC().Format(time.RFC3339))
	}
	return b.String()
}

type confirmPayload struct {
	V    int    `json:"v"`
	Exp  int64  `json:"exp"`
	Hash string `json:"h"`
}

type canonicalRunArgs struct {
	Workspace     string         `json:"workspace,omitempty"`
	RepoSlug      string         `json:"repo_slug,omitempty"`
	PullRequestID int            `json:"pull_request_id,omitempty"`
	Branch        string         `json:"branch,omitempty"`
	Inputs        map[string]any `json:"inputs,omitempty"`
}

func canonicalizeArgs(target Target, inputs map[string]any) []byte {
	a := canonicalRunArgs{
		Workspace:     target.Workspace,
		RepoSlug:      target.RepoSlug,
		PullRequestID: target.PullRequestID,
		Branch:        target.Branch,
	}
	if len(inputs) > 0 {
		a.Inputs = inputs
	}
	// encoding/json marshals map keys in sorted order, so this is canonical.
	b, _ := json.Marshal(a)
	return b
}

func hashActions(actions []PlannedAction) string {
	b, _ := json.Marshal(actions)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (e *Engine) confirmKey() []byte {
	if len(e.deps.ConfirmKey) > 0 {
		return e.deps.ConfirmKey
	}
	if v := os.Getenv(WorkflowKeyEnv); v != "" {
		return []byte(v)
	}
	return defaultConfirmKey
}

func (e *Engine) confirmTTL() time.Duration {
	if e.deps.ConfirmTTL > 0 {
		return e.deps.ConfirmTTL
	}
	return DefaultConfirmTTL
}

func (e *Engine) now() time.Time {
	if e.deps.Now != nil {
		return e.deps.Now()
	}
	return time.Now()
}

func (e *Engine) signConfirm(workflowName string, canonicalArgs, payload []byte) []byte {
	m := hmac.New(sha256.New, e.confirmKey())
	m.Write([]byte("confirm-v1"))
	m.Write([]byte{0})
	m.Write([]byte(workflowName))
	m.Write([]byte{0})
	m.Write(canonicalArgs)
	m.Write([]byte{0})
	m.Write(payload)
	return m.Sum(nil)
}

func (e *Engine) issueConfirmToken(workflowName string, canonicalArgs []byte, planHash string) (string, time.Time) {
	exp := e.now().UTC().Add(e.confirmTTL()).Truncate(time.Second)
	payload, _ := json.Marshal(confirmPayload{V: 1, Exp: exp.Unix(), Hash: planHash})
	sig := e.signConfirm(workflowName, canonicalArgs, payload)
	tok := base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(sig)
	return tok, exp
}

// verifyConfirmToken checks token against workflowName, canonicalArgs and
// freshPlanHash. An empty return string means the token is valid; otherwise
// it returns the human-readable rejection reason.
func (e *Engine) verifyConfirmToken(token, workflowName string, canonicalArgs []byte, freshPlanHash string) string {
	data, sigStr, ok := strings.Cut(token, ".")
	if !ok || data == "" || sigStr == "" || strings.Contains(sigStr, ".") {
		return "invalid confirmation token"
	}
	payload, err1 := base64.RawURLEncoding.Strict().DecodeString(data)
	sig, err2 := base64.RawURLEncoding.Strict().DecodeString(sigStr)
	if err1 != nil || err2 != nil {
		return "invalid confirmation token"
	}
	var p confirmPayload
	if err := json.Unmarshal(payload, &p); err != nil || p.V != 1 || p.Hash == "" {
		return "invalid confirmation token"
	}
	expected := e.signConfirm(workflowName, canonicalArgs, payload)
	if !hmac.Equal(sig, expected) {
		return "confirmation token is invalid or does not match these arguments"
	}
	if e.now().UTC().After(time.Unix(p.Exp, 0)) {
		return "confirmation token expired"
	}
	if p.Hash != freshPlanHash {
		return "plan changed since confirmation token was issued"
	}
	return ""
}
