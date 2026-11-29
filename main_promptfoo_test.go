package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tower/evals"
)

func TestRunImportPromptfooJSONTestsArray(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "promptfoo.json")
	out := filepath.Join(dir, "out.jsonl")
	raw := `{
  "prompts": ["{{question}}"],
  "providers": ["openai:gpt-4o-mini"],
  "tests": [
    {
      "vars": {"question": "What is Tower?", "answer": "Tower is a local AI gateway.", "context": "docs/README"},
      "assert": [{"type": "contains", "value": "gateway"}]
    },
    {
      "vars": {"input": "How does routing work?", "expected": "By intent and policy.", "retrieved": ["01-router", "02-policy"]}
    }
  ]
}`
	if err := os.WriteFile(in, []byte(raw), 0644); err != nil {
		t.Fatal(err)
	}
	runImportPromptfoo(in, out)
	pairs := readPromptfooPairs(t, out)
	if len(pairs) != 2 {
		t.Fatalf("got %d pairs", len(pairs))
	}
	if pairs[0].Question != "What is Tower?" {
		t.Fatalf("q0 = %q", pairs[0].Question)
	}
	if pairs[0].Answer != "Tower is a local AI gateway." {
		t.Fatalf("a0 = %q", pairs[0].Answer)
	}
	if len(pairs[0].DocIDs) != 1 || pairs[0].DocIDs[0] != "docs/README" {
		t.Fatalf("doc_ids0 = %#v", pairs[0].DocIDs)
	}
	if pairs[1].Question != "How does routing work?" {
		t.Fatalf("q1 = %q", pairs[1].Question)
	}
	if pairs[1].Answer != "By intent and policy." {
		t.Fatalf("a1 = %q", pairs[1].Answer)
	}
	if len(pairs[1].DocIDs) != 2 || pairs[1].DocIDs[1] != "02-policy" {
		t.Fatalf("doc_ids1 = %#v", pairs[1].DocIDs)
	}
}

func TestRunImportPromptfooJSONVars(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "promptfoo.json")
	out := filepath.Join(dir, "out.jsonl")
	raw := `{
  "tests": [
    {
      "vars": {"question": "What is faithfulness?", "answer": "A groundedness measure.", "context": ["evals"]},
      "assert": [{"type": "contains", "value": "groundedness"}]
    },
    {
      "vars": {"query": "What is drift?", "output": "Change in score over time.", "retrieved": "drift-doc"}
    }
  ]
}`
	if err := os.WriteFile(in, []byte(raw), 0644); err != nil {
		t.Fatal(err)
	}
	runImportPromptfoo(in, out)
	pairs := readPromptfooPairs(t, out)
	if len(pairs) != 2 {
		t.Fatalf("got %d pairs", len(pairs))
	}
	if pairs[0].Question != "What is faithfulness?" || pairs[0].Answer != "A groundedness measure." {
		t.Fatalf("pair0 = %+v", pairs[0])
	}
	if len(pairs[0].DocIDs) != 1 || pairs[0].DocIDs[0] != "evals" {
		t.Fatalf("doc_ids0 = %#v", pairs[0].DocIDs)
	}
	if pairs[1].Question != "What is drift?" || pairs[1].Answer != "Change in score over time." {
		t.Fatalf("pair1 = %+v", pairs[1])
	}
	if len(pairs[1].DocIDs) != 1 || pairs[1].DocIDs[0] != "drift-doc" {
		t.Fatalf("doc_ids1 = %#v", pairs[1].DocIDs)
	}
}

func TestRunImportPromptfooSimpleArray(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "simple.json")
	out := filepath.Join(dir, "out.jsonl")
	raw := `[
  {"question": "Q1", "answer": "A1", "context": "doc1"},
  {"question": "Q2", "answer": "A2", "retrieved": ["d2", "d3"]}
]`
	if err := os.WriteFile(in, []byte(raw), 0644); err != nil {
		t.Fatal(err)
	}
	runImportPromptfoo(in, out)
	pairs := readPromptfooPairs(t, out)
	if len(pairs) != 2 {
		t.Fatalf("got %d pairs", len(pairs))
	}
	if pairs[0].Question != "Q1" || pairs[0].Answer != "A1" || pairs[0].DocIDs[0] != "doc1" {
		t.Fatalf("pair0 = %+v", pairs[0])
	}
	if pairs[1].Question != "Q2" || len(pairs[1].DocIDs) != 2 {
		t.Fatalf("pair1 = %+v", pairs[1])
	}
}

func TestRunImportPromptfooYAML(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "promptfoo.yaml")
	out := filepath.Join(dir, "out.jsonl")
	raw := `tests:
  - vars:
      question: "What is faithfulness?"
      answer: "A groundedness measure."
      context:
        - evals
    assert:
      - type: contains
        value: groundedness
  - vars:
      query: "What is drift?"
      output: "Change in score over time."
      retrieved: drift-doc
`
	if err := os.WriteFile(in, []byte(raw), 0644); err != nil {
		t.Fatal(err)
	}
	runImportPromptfoo(in, out)
	pairs := readPromptfooPairs(t, out)
	if len(pairs) != 2 {
		t.Fatalf("got %d pairs", len(pairs))
	}
	if pairs[0].Question != "What is faithfulness?" || pairs[0].Answer != "A groundedness measure." {
		t.Fatalf("pair0 = %+v", pairs[0])
	}
	if len(pairs[0].DocIDs) != 1 || pairs[0].DocIDs[0] != "evals" {
		t.Fatalf("doc_ids0 = %#v", pairs[0].DocIDs)
	}
	if pairs[1].Question != "What is drift?" || pairs[1].Answer != "Change in score over time." {
		t.Fatalf("pair1 = %+v", pairs[1])
	}
	if len(pairs[1].DocIDs) != 1 || pairs[1].DocIDs[0] != "drift-doc" {
		t.Fatalf("doc_ids1 = %#v", pairs[1].DocIDs)
	}
}

func TestRunImportPromptfooYAMLBlockScalar(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "promptfoo.yaml")
	out := filepath.Join(dir, "out.jsonl")
	raw := `tests:
  - vars:
      question: |
        What is Tower?
      answer: >
        A local AI
        gateway.
`
	if err := os.WriteFile(in, []byte(raw), 0644); err != nil {
		t.Fatal(err)
	}
	runImportPromptfoo(in, out)
	pairs := readPromptfooPairs(t, out)
	if len(pairs) != 1 {
		t.Fatalf("got %d pairs", len(pairs))
	}
	if !strings.Contains(pairs[0].Question, "What is Tower?") {
		t.Fatalf("question=%q", pairs[0].Question)
	}
	if !strings.Contains(pairs[0].Answer, "A local AI") || !strings.Contains(pairs[0].Answer, "gateway.") {
		t.Fatalf("answer=%q", pairs[0].Answer)
	}
}

func readPromptfooPairs(t *testing.T, path string) []evals.Pair {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var pairs []evals.Pair
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var p evals.Pair
		if err := json.Unmarshal([]byte(line), &p); err != nil {
			t.Fatalf("unmarshal %q: %v", line, err)
		}
		// Also verify extra fields exist in raw JSON
		var raw map[string]any
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			t.Fatal(err)
		}
		if raw["source"] != "promptfoo" {
			t.Fatalf("source = %#v", raw["source"])
		}
		if _, ok := raw["id"]; !ok {
			t.Fatalf("missing id in %v", raw)
		}
		pairs = append(pairs, p)
	}
	return pairs
}
