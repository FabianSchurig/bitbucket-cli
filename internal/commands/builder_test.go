package commands

import (
	"reflect"
	"testing"

	"github.com/FabianSchurig/bitbucket-cli/internal/operation"
)

func TestFlagsFor(t *testing.T) {
	op := commandOperation{Def: operation.Def{
		Params: []operation.Param{{Name: "repo_slug"}, {Name: "key"}},
		BodyFields: []operation.BodyField{
			{Path: "key"}, {Path: "all"}, {Path: "body"}, {Path: "exit_status"}, {Path: "source.branch_name"},
		},
	}}
	wantBody := map[string]string{
		"key":                "body-key",
		"all":                "body-all",
		"body":               "body-body",
		"exit_status":        "exit-status",
		"source.branch_name": "source-branch-name",
	}

	got := flagsFor(op)
	if want := map[string]string{"repo_slug": "repo-slug", "key": "key"}; !reflect.DeepEqual(got.params, want) {
		t.Errorf("params = %v, want %v", got.params, want)
	}
	if !reflect.DeepEqual(got.body, wantBody) {
		t.Errorf("body = %v, want %v", got.body, wantBody)
	}

	op.ExitStatus = true
	if got := flagsFor(op).body["exit_status"]; got != "body-exit-status" {
		t.Errorf("with --exit-status, exit_status flag = %q, want body-exit-status", got)
	}
}
