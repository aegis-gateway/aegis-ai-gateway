// Copyright 2026 Atlantic Frontier Corporations LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package policy

import (
	"context"
	"strings"
	"testing"

	"github.com/aegis-gateway/aegis-ai-gateway/internal/filter"
	"github.com/aegis-gateway/aegis-ai-gateway/internal/types"
)

const strictBase = `
package aegis.policy

import rego.v1

default allow := true
default reason := ""

allow := false if {
	count(deny) > 0
}

reason := concat("; ", deny) if {
	count(deny) > 0
}
`

func strictEvaluator(t *testing.T, rule string) *Evaluator {
	t.Helper()
	e := NewEvaluator(testCfg())
	if err := e.LoadFromModules(map[string]string{"base.rego": strictBase, "rule.rego": rule}); err != nil {
		t.Fatalf("failed to load policy: %v", err)
	}
	return e
}

func requestWith(content string) *types.AegisRequest {
	return &types.AegisRequest{
		Model:    "aegis-fast",
		Messages: []types.Message{{Role: "user", Content: types.TextContent(content)}},
	}
}

// A deny rule that hits a builtin error must refuse the request. Without
// StrictBuiltinErrors OPA made the rule undefined, it did not fire, and under
// default allow := true the request went through: a broken rule failed open.
func TestStrictBuiltinErrors_BrokenDenyRuleFailsClosed(t *testing.T) {
	e := strictEvaluator(t, `
package aegis.policy

import rego.v1

deny contains "restricted_term" if {
	some m in input.messages
	regex.match("(unclosed", m.content)
}
`)

	res := e.ScanRequest(context.Background(), requestWith("hello"))
	if res.Action != filter.ActionBlock {
		t.Fatalf("broken deny rule allowed the request: action=%s message=%q", res.Action, res.Message)
	}
	if res.Message != "Policy evaluation failed: "+EvaluationErrorReason {
		t.Errorf("unexpected message %q", res.Message)
	}
}

// The sealed reason for an evaluation error is a fixed identifier. A builtin
// error can quote the value it failed on, here the caller's prompt, and the
// message is written to audit_events.reason and returned to the caller.
func TestEvaluationError_DoesNotQuoteRequestContent(t *testing.T) {
	e := strictEvaluator(t, `
package aegis.policy

import rego.v1

deny contains "too_large" if {
	some m in input.messages
	to_number(m.content) > 10
}
`)

	const prompt = "the quarterly numbers for project ironwood"
	res := e.ScanRequest(context.Background(), requestWith(prompt))
	if res.Action != filter.ActionBlock {
		t.Fatalf("expected block on evaluation error, got %s", res.Action)
	}
	if strings.Contains(res.Message, "ironwood") {
		t.Fatalf("evaluation error message quotes request content: %q", res.Message)
	}
}

// Strict mode must not change a healthy bundle: a clean request is still
// allowed, and an ordinary deny still carries its own reason.
func TestStrictBuiltinErrors_HealthyRulesUnchanged(t *testing.T) {
	e := strictEvaluator(t, `
package aegis.policy

import rego.v1

deny contains "restricted_term" if {
	some m in input.messages
	regex.match("ironwood", lower(m.content))
}
`)

	if res := e.ScanRequest(context.Background(), requestWith("hello")); res.Action != filter.ActionPass {
		t.Fatalf("clean request refused: %q", res.Message)
	}
	res := e.ScanRequest(context.Background(), requestWith("about Ironwood"))
	if res.Action != filter.ActionBlock || res.Message != "Request denied by policy: restricted_term" {
		t.Fatalf("deny did not fire as before: action=%s message=%q", res.Action, res.Message)
	}
}
