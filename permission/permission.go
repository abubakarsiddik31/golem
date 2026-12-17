// Package permission decides, by rule, whether a model-requested tool
// call may run, must wait for a human, or is refused. A Policy turns
// into a guard.ToolGuard for golem.WithToolGuards: allowed calls run,
// denied calls reach the model as a refusal, and calls that need a
// decision pause the run for approval through the same deferred-tool
// path a tool uses when it defers itself.
//
// A policy is a checkpoint on what the model asks for, not isolation:
// an allowed tool still runs with the process's authority. See ADR 0059.
package permission

import (
	"context"
	"encoding/json"
	"fmt"
	"path"

	"github.com/abubakarsiddik31/golem/guard"
	"github.com/abubakarsiddik31/golem/model"
)

// Decision is what a policy decides for one tool call.
type Decision uint8

const (
	// Ask pauses the run for a human decision. It is the zero value, so
	// an unconfigured policy fails toward asking rather than allowing.
	Ask Decision = iota
	// Allow lets the call run.
	Allow
	// Deny refuses the call; the model reads the refusal.
	Deny
)

func (d Decision) String() string {
	switch d {
	case Ask:
		return "ask"
	case Allow:
		return "allow"
	case Deny:
		return "deny"
	default:
		return fmt.Sprintf("Decision(%d)", uint8(d))
	}
}

// Rule matches tool calls and assigns them a decision.
type Rule struct {
	// Tool is a path.Match pattern over the tool name, such as
	// "delete_*". Empty matches every tool.
	Tool string
	// When further narrows the match using the call's raw JSON
	// arguments. Nil matches any arguments. It receives model-produced
	// input, so parse defensively: an Allow rule should return false
	// when the arguments do not parse, and a Deny or Ask rule true.
	When func(args json.RawMessage) bool
	// Decision applies when the rule matches. The zero value is Ask, so
	// a rule that forgets it asks rather than allows.
	Decision Decision
	// Reason explains an Ask (the approval prompt) or a Deny (what the
	// model reads). Empty uses a generic message naming the tool.
	Reason string
}

// Policy evaluates tool calls against rules. Among the rules that match
// a call, Deny beats Ask and Ask beats Allow, whatever the rule order.
// A call no rule matches receives Default.
type Policy struct {
	Rules []Rule
	// Default applies when no rule matches. The zero value asks.
	Default Decision
}

// Evaluate returns the decision for call and the reason that explains
// it. The policy is not validated here; Guard rejects invalid ones.
func (p Policy) Evaluate(call model.ToolCall) (Decision, string) {
	decision, reason, matched := p.Default, "", false
	for _, rule := range p.Rules {
		if !rule.matches(call) {
			continue
		}
		if !matched || rule.Decision.stricterThan(decision) {
			decision, reason = rule.Decision, rule.Reason
		}
		matched = true
	}
	if reason == "" {
		reason = defaultReason(decision, call.Name)
	}
	return decision, reason
}

// Validate reports a malformed pattern or an unknown decision.
func (p Policy) Validate() error {
	if p.Default > Deny {
		return fmt.Errorf("permission: unknown default decision %d", p.Default)
	}
	for i, rule := range p.Rules {
		if rule.Decision > Deny {
			return fmt.Errorf("permission: rule %d: unknown decision %d", i, rule.Decision)
		}
		if rule.Tool != "" {
			if _, err := path.Match(rule.Tool, ""); err != nil {
				return fmt.Errorf("permission: rule %d: pattern %q: %w", i, rule.Tool, err)
			}
		}
	}
	return nil
}

// Guard validates the policy and returns the guard that enforces it.
// Register it with golem.WithToolGuards; calls decided Ask pause the run
// with a pending approval carrying the rule's reason.
func (p Policy) Guard() (guard.ToolGuard, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	rules := append([]Rule(nil), p.Rules...)
	policy := Policy{Rules: rules, Default: p.Default}
	return func(_ context.Context, call model.ToolCall) guard.Result {
		decision, reason := policy.Evaluate(call)
		switch decision {
		case Allow:
			return guard.Allow()
		case Deny:
			return guard.Block(reason)
		default:
			return guard.Ask(reason)
		}
	}, nil
}

func (r Rule) matches(call model.ToolCall) bool {
	if r.Tool != "" {
		ok, err := path.Match(r.Tool, call.Name)
		if err != nil || !ok {
			return false
		}
	}
	return r.When == nil || r.When(call.Args)
}

// stricterThan orders Allow < Ask < Deny.
func (d Decision) stricterThan(other Decision) bool { return d.rank() > other.rank() }

func (d Decision) rank() int {
	switch d {
	case Allow:
		return 0
	case Ask:
		return 1
	default:
		return 2
	}
}

func defaultReason(d Decision, tool string) string {
	switch d {
	case Allow:
		return ""
	case Deny:
		return fmt.Sprintf("the %s tool is not permitted", tool)
	default:
		return fmt.Sprintf("approval required to run the %s tool", tool)
	}
}
