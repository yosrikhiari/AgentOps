package evals

import (
	"context"
	"testing"
)

func TestParseRubricV2(t *testing.T) {
	cases := []struct {
		raw  string
		want int
	}{
		{"Accuracy: 5. Completeness: 4. Clarity: 5.\nSCORE: 5", 5},
		{"Accuracy: 3. Completeness: 3. Clarity: 3.\nSCORE: 3", 3},
		{"No score line", 0},
	}
	for _, c := range cases {
		if got := parseRubricV2(c.raw); got.Value != c.want {
			t.Fatalf("%q: score = %d, want %d", c.raw, got.Value, c.want)
		}
	}
}

func TestGradeAnswerV2(t *testing.T) {
	gen := &scriptCompleter{reply: "Accuracy: 4. Completeness: 4. Clarity: 4.\nSCORE: 4"}
	got, err := GradeAnswerV2(context.Background(), gen, "what?", "an answer")
	if err != nil {
		t.Fatal(err)
	}
	if got.Value != 4 {
		t.Fatalf("grade = %d, want 4", got.Value)
	}
}
