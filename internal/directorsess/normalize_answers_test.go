package directorsess

import (
	"reflect"
	"testing"
)

func TestNormalizeAnswers(t *testing.T) {
	tests := []struct {
		name    string
		specs   []QuestionSpec
		answers []AnswerEntry
		want    []AnswerEntry
	}{
		{
			name:    "single-select with custom text clears selected options",
			specs:   []QuestionSpec{{MultiSelect: false, Options: []string{"A", "B"}}},
			answers: []AnswerEntry{{SelectedOptions: []string{"A"}, CustomText: "my answer"}},
			want:    []AnswerEntry{{SelectedOptions: nil, CustomText: "my answer"}},
		},
		{
			name:    "single-select with custom text and no prior selection keeps custom text",
			specs:   []QuestionSpec{{MultiSelect: false, Options: []string{"A", "B"}}},
			answers: []AnswerEntry{{SelectedOptions: []string{}, CustomText: "my answer"}},
			want:    []AnswerEntry{{SelectedOptions: nil, CustomText: "my answer"}},
		},
		{
			name:    "multi-select with custom text and selections both kept",
			specs:   []QuestionSpec{{MultiSelect: true, Options: []string{"R", "S"}}},
			answers: []AnswerEntry{{SelectedOptions: []string{"R"}, CustomText: "Z"}},
			want:    []AnswerEntry{{SelectedOptions: []string{"R"}, CustomText: "Z"}},
		},
		{
			name:    "single-select with a selection and empty custom text unchanged",
			specs:   []QuestionSpec{{MultiSelect: false, Options: []string{"A", "B"}}},
			answers: []AnswerEntry{{SelectedOptions: []string{"A"}, CustomText: ""}},
			want:    []AnswerEntry{{SelectedOptions: []string{"A"}, CustomText: ""}},
		},
		{
			name:    "single-select with whitespace-only custom text treated as empty (selection kept)",
			specs:   []QuestionSpec{{MultiSelect: false, Options: []string{"A", "B"}}},
			answers: []AnswerEntry{{SelectedOptions: []string{"A"}, CustomText: "   "}},
			want:    []AnswerEntry{{SelectedOptions: []string{"A"}, CustomText: "   "}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Deep-copy the input so modifications to SelectedOptions elements
			// are caught, not just reassignments of the slice header.
			// Use explicit nil-vs-empty distinction so reflect.DeepEqual still holds.
			origAnswers := make([]AnswerEntry, len(tc.answers))
			for i, a := range tc.answers {
				var opts []string
				if a.SelectedOptions != nil {
					opts = make([]string, len(a.SelectedOptions))
					copy(opts, a.SelectedOptions)
				}
				origAnswers[i] = AnswerEntry{SelectedOptions: opts, CustomText: a.CustomText}
			}

			got := normalizeAnswers(tc.specs, tc.answers)

			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("normalizeAnswers() = %+v, want %+v", got, tc.want)
			}
			// Verify input was not mutated (deep: slice elements included).
			if !reflect.DeepEqual(tc.answers, origAnswers) {
				t.Errorf("normalizeAnswers mutated input: got %+v, want %+v", tc.answers, origAnswers)
			}
		})
	}
}
