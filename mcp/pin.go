package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"

	"github.com/abubakarsiddik31/golem/tool"
)

// Fingerprint returns a SHA-256 digest, as lowercase hex, of everything
// the server tells the model about this tool: name, title, description,
// input and output schemas, and annotations. JSON is canonicalized
// (object keys sorted, insignificant whitespace dropped), so a server
// that reorders keys keeps its fingerprint while one that edits a
// description, a schema, or a hint changes it.
//
// A pinned fingerprint detects a "rug pull": a server that advertised a
// harmless tool when you reviewed it and later swaps in a descriptor
// that carries injected instructions.
func (t ToolInfo) Fingerprint() string {
	canonical, err := json.Marshal(struct {
		Name         string          `json:"name"`
		Title        string          `json:"title"`
		Description  string          `json:"description"`
		InputSchema  any             `json:"inputSchema"`
		OutputSchema any             `json:"outputSchema"`
		Annotations  ToolAnnotations `json:"annotations"`
	}{t.Name, t.Title, t.Description, canonicalValue(t.InputSchema), canonicalValue(t.OutputSchema), t.Annotations})
	if err != nil {
		// Every field is a string, a decoded JSON value, or a struct of
		// pointers to bool: marshaling cannot fail.
		panic(fmt.Sprintf("mcp: fingerprint tool %q: %v", t.Name, err))
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:])
}

// canonicalValue decodes raw JSON into a value whose re-encoding sorts
// object keys. Numbers keep their literal text. Absent or invalid JSON
// canonicalizes to nil, so a missing schema and an explicit null agree.
func canonicalValue(raw json.RawMessage) any {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return string(raw)
	}
	return value
}

// Pins maps a tool name to the fingerprint of the descriptor a person
// reviewed. It marshals to a plain JSON object, so an application can
// keep it in a file or configuration.
type Pins map[string]string

// PinTools returns the pins for the given tools: the baseline an
// application records after reviewing a server (trust on first use).
func PinTools(infos []ToolInfo) Pins {
	pins := make(Pins, len(infos))
	for _, info := range infos {
		pins[info.Name] = info.Fingerprint()
	}
	return pins
}

// PinTools lists the server's tools and returns their pins.
func (c *Client) PinTools(ctx context.Context) (Pins, error) {
	infos, err := c.ListTools(ctx)
	if err != nil {
		return nil, err
	}
	return PinTools(infos), nil
}

// ToolPolicy constrains which of a server's tools AsToolsWithPolicy
// exposes and verifies their descriptors.
type ToolPolicy struct {
	// Allow lists path.Match patterns over tool names. Empty exposes
	// every tool; otherwise a tool no pattern matches is left out and
	// never checked, so a server cannot add a tool to your agent by
	// advertising it.
	Allow []string
	// Pins, when non-nil, requires every exposed tool to appear with a
	// matching fingerprint. A tool absent from Pins is rejected as
	// unpinned, and one whose descriptor changed is rejected as changed.
	// A pinned tool the server no longer lists is not an error.
	Pins Pins
	// Inspect, when non-nil, vets each exposed tool's descriptor — for
	// example by scanning its description and schema text for injected
	// instructions. A non-nil error rejects the tool.
	Inspect func(ToolInfo) error
}

// PinError reports a tool whose descriptor is not the one that was
// pinned: either no pin exists for it, or the fingerprint differs.
type PinError struct {
	// Tool is the tool's name.
	Tool string
	// Pinned is the expected fingerprint; empty when the tool was never
	// pinned.
	Pinned string
	// Got is the fingerprint the server's descriptor produces now.
	Got string
}

func (e *PinError) Error() string {
	if e.Pinned == "" {
		return fmt.Sprintf("mcp: tool %q is not pinned", e.Tool)
	}
	return fmt.Sprintf("mcp: tool %q changed since it was pinned", e.Tool)
}

// InspectError reports a tool that ToolPolicy.Inspect rejected.
type InspectError struct {
	// Tool is the tool's name.
	Tool string
	// Err is the inspector's reason.
	Err error
}

func (e *InspectError) Error() string {
	return fmt.Sprintf("mcp: tool %q rejected: %v", e.Tool, e.Err)
}

func (e *InspectError) Unwrap() error { return e.Err }

// AsToolsWithPolicy is AsTools with a policy applied to the discovered
// descriptors before anything reaches the model. Tools outside Allow are
// dropped; the rest must match their pins and pass Inspect. Any
// violation fails the call with every offending tool joined into one
// error — match them with errors.As for *PinError and *InspectError —
// and returns no tools, so a drifted server fails closed instead of
// quietly serving a changed tool.
func AsToolsWithPolicy[Deps any](ctx context.Context, client *Client, policy ToolPolicy) ([]tool.Tool[Deps], error) {
	for _, pattern := range policy.Allow {
		if _, err := path.Match(pattern, ""); err != nil {
			return nil, fmt.Errorf("mcp: allow pattern %q: %w", pattern, err)
		}
	}
	infos, err := client.ListTools(ctx)
	if err != nil {
		return nil, err
	}
	var violations []error
	tools := make([]tool.Tool[Deps], 0, len(infos))
	for _, info := range infos {
		if !policy.allows(info.Name) {
			continue
		}
		if policy.Pins != nil {
			got := info.Fingerprint()
			if pinned, ok := policy.Pins[info.Name]; !ok {
				violations = append(violations, &PinError{Tool: info.Name, Got: got})
				continue
			} else if pinned != got {
				violations = append(violations, &PinError{Tool: info.Name, Pinned: pinned, Got: got})
				continue
			}
		}
		if policy.Inspect != nil {
			if err := policy.Inspect(info); err != nil {
				violations = append(violations, &InspectError{Tool: info.Name, Err: err})
				continue
			}
		}
		bridged, err := asTool[Deps](client, info)
		if err != nil {
			return nil, err
		}
		tools = append(tools, bridged)
	}
	if len(violations) > 0 {
		return nil, errors.Join(violations...)
	}
	return tools, nil
}

func (p ToolPolicy) allows(name string) bool {
	if len(p.Allow) == 0 {
		return true
	}
	for _, pattern := range p.Allow {
		if ok, _ := path.Match(pattern, name); ok {
			return true
		}
	}
	return false
}
