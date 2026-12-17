package permission_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/abubakarsiddik31/golem/guard"
	"github.com/abubakarsiddik31/golem/model"
	"github.com/abubakarsiddik31/golem/permission"
)

func call(name, args string) model.ToolCall {
	return model.ToolCall{ID: "c1", Name: name, Args: json.RawMessage(args)}
}

func TestZeroPolicyAsks(t *testing.T) {
	t.Parallel()
	decision, reason := (permission.Policy{}).Evaluate(call("anything", `{}`))
	if decision != permission.Ask || !strings.Contains(reason, "anything") {
		t.Fatalf("got %v %q, want ask naming the tool", decision, reason)
	}
}

func TestAllowRuleOverridesDenyDefault(t *testing.T) {
	t.Parallel()
	p := permission.Policy{
		Default: permission.Deny,
		Rules:   []permission.Rule{{Tool: "read_*", Decision: permission.Allow}},
	}
	if d, _ := p.Evaluate(call("read_file", `{}`)); d != permission.Allow {
		t.Fatalf("read_file = %v, want allow", d)
	}
	if d, _ := p.Evaluate(call("write_file", `{}`)); d != permission.Deny {
		t.Fatalf("write_file = %v, want the deny default", d)
	}
}

func TestStricterRuleWinsRegardlessOfOrder(t *testing.T) {
	t.Parallel()
	for _, rules := range [][]permission.Rule{
		{{Tool: "*", Decision: permission.Allow}, {Tool: "rm", Decision: permission.Deny, Reason: "no rm"}},
		{{Tool: "rm", Decision: permission.Deny, Reason: "no rm"}, {Tool: "*", Decision: permission.Allow}},
	} {
		d, reason := permission.Policy{Rules: rules}.Evaluate(call("rm", `{}`))
		if d != permission.Deny || reason != "no rm" {
			t.Fatalf("got %v %q, want deny with the rule's reason", d, reason)
		}
	}
	d, _ := permission.Policy{Rules: []permission.Rule{
		{Tool: "*", Decision: permission.Allow},
		{Tool: "send_*", Decision: permission.Ask},
	}}.Evaluate(call("send_email", `{}`))
	if d != permission.Ask {
		t.Fatalf("send_email = %v, want ask over allow", d)
	}
}

func TestWhenNarrowsOnArguments(t *testing.T) {
	t.Parallel()
	p := permission.Policy{
		Default: permission.Allow,
		Rules: []permission.Rule{{
			Tool:     "run_command",
			Decision: permission.Deny,
			When: func(args json.RawMessage) bool {
				var in struct {
					Command string `json:"command"`
				}
				if json.Unmarshal(args, &in) != nil {
					return true
				}
				return strings.HasPrefix(in.Command, "rm ")
			},
		}},
	}
	if d, _ := p.Evaluate(call("run_command", `{"command":"ls"}`)); d != permission.Allow {
		t.Fatalf("ls = %v, want allow", d)
	}
	if d, _ := p.Evaluate(call("run_command", `{"command":"rm -rf x"}`)); d != permission.Deny {
		t.Fatalf("rm = %v, want deny", d)
	}
	if d, _ := p.Evaluate(call("run_command", `not json`)); d != permission.Deny {
		t.Fatalf("malformed args = %v, want the fail-closed deny", d)
	}
}

func TestGuardMapsDecisionsToVerdicts(t *testing.T) {
	t.Parallel()
	g, err := permission.Policy{Rules: []permission.Rule{
		{Tool: "ok", Decision: permission.Allow},
		{Tool: "no", Decision: permission.Deny, Reason: "nope"},
		{Tool: "maybe", Decision: permission.Ask, Reason: "confirm?"},
	}}.Guard()
	if err != nil {
		t.Fatalf("Guard: %v", err)
	}
	cases := map[string]guard.Result{
		"ok":    guard.Allow(),
		"no":    guard.Block("nope"),
		"maybe": guard.Ask("confirm?"),
	}
	for name, want := range cases {
		if got := g(context.Background(), call(name, `{}`)); got != want {
			t.Fatalf("%s: got %#v, want %#v", name, got, want)
		}
	}
}

func TestValidateRejectsBadPolicies(t *testing.T) {
	t.Parallel()
	for name, p := range map[string]permission.Policy{
		"bad pattern":    {Rules: []permission.Rule{{Tool: "[", Decision: permission.Allow}}},
		"bad rule value": {Rules: []permission.Rule{{Decision: permission.Decision(9)}}},
		"bad default":    {Default: permission.Decision(9)},
	} {
		if _, err := p.Guard(); err == nil {
			t.Fatalf("%s: Guard accepted an invalid policy", name)
		}
	}
}

func TestDecisionString(t *testing.T) {
	t.Parallel()
	for d, want := range map[permission.Decision]string{
		permission.Ask: "ask", permission.Allow: "allow", permission.Deny: "deny", permission.Decision(7): "Decision(7)",
	} {
		if d.String() != want {
			t.Fatalf("%d.String() = %q, want %q", d, d.String(), want)
		}
	}
}
