package evals

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// RubricPromptVersionV2 names the multi-dimensional rubric variant. It scores on
// three dimensions (accuracy, completeness, clarity) and returns a composite.
const RubricPromptVersionV2 = "answer-quality-v2"

func rubricPromptV2(question, answer string) string {
	return fmt.Sprintf(`Score how well the ANSWER addresses the QUESTION on three dimensions, each 1 to 5.
Accuracy: does it state correct facts?
Completeness: does it cover the key points?
Clarity: is it clear and well-structured?

Judge only whether it answers the question; do not reward length or confidence.
For each dimension write one sentence of justification. Then on the last line write exactly: SCORE: <n>
where <n> is the average of the three dimension scores (rounded to nearest integer, 1-5).

QUESTION:
%s

ANSWER:
%s`, question, answer)
}

var rubricScoreREV2 = regexp.MustCompile(`(?i)SCORE:\s*([1-5])`)

// parseRubricV2 reads the composite SCORE: <n> line.
func parseRubricV2(raw string) RubricScore {
	out := RubricScore{Reason: strings.TrimSpace(raw)}
	idx := strings.LastIndex(strings.ToUpper(raw), "SCORE:")
	if idx < 0 {
		return out
	}
	out.Reason = strings.TrimSpace(raw[:idx])
	m := rubricScoreREV2.FindStringSubmatch(raw[idx:])
	if m == nil {
		return out
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n < 1 || n > 5 {
		return out
	}
	out.Value = n
	return out
}

// GradeAnswerV2 asks the model for a multi-dimensional rubric score.
func GradeAnswerV2(ctx context.Context, gen Completer, question, answer string) (RubricScore, error) {
	if strings.TrimSpace(answer) == "" {
		return RubricScore{}, fmt.Errorf("nothing to grade: the workflow produced no answer")
	}
	var raw string
	err := WithRetry(ctx, 3, time.Second, func() error {
		r, err := gen.Complete(rubricPromptV2(question, answer))
		if err != nil {
			return err
		}
		raw = r
		return nil
	})
	if err != nil {
		return RubricScore{}, err
	}
	return parseRubricV2(raw), nil
}
