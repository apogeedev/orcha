package conversation

import (
	"strings"
	"testing"
)

func TestCollapseSpinnerNoise(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "spinner noise collapses to Working…",
			in:   "W • Wo • Wor • Work • Worki • Workin • Working •",
			want: "Working…",
		},
		{
			name: "working with spaces and bullets",
			in:   "W • Wo • Wor • Work • Worki • Workin • Working •",
			want: "Working…",
		},
		{
			name: "timer line absorption",
			in:   "Working•Working•Working•(27s • esc to interrupt)",
			want: "Working…",
		},
		{
			name: "ordinary prose unchanged",
			in:   "The worker is working on it",
			want: "The worker is working on it",
		},
		{
			name: "single working not collapsed",
			in:   "Working",
			want: "Working",
		},
		{
			name: "two working not collapsed",
			in:   "Working Working",
			want: "Working Working",
		},
		// Concatenated fragments (no • or space separator between tokens) — orcha-076d
		{
			name: "concatenated with bullets and no-sep joins",
			in:   "•Wor•WorkWorki•Workin•Working•Working•WorkingWork",
			want: "Working…",
		},
		{
			name: "pure concatenation no separators",
			in:   "WorkWorkingWorkiWorkin",
			want: "Working…",
		},
		// Prose safety: lowercase substring must not be consumed
		{
			name: "lowercase substring trap unchanged",
			in:   "rework the working group",
			want: "rework the working group",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := collapseSpinnerNoise(tt.in); got != tt.want {
				t.Fatalf("collapseSpinnerNoise(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestCollapseSpinnerNoiseRealSoup(t *testing.T) {
	t.Parallel()

	input := "WWo•Wor•Work•Worki•Workin•Working•Working•Working•Working•orking•rking•king•ing•ng•g\n" +
		"W • Wo • Wor • Work • Worki • Workin • Working • (45s • esc to interrupt)\n" +
		"Working•Working•Working•Working•Working•Working•\n" +
		"Wor•Work•Worki•Workin•Working•Working•Working•\n" +
		"orking•rking•king•ing•ng•g\n" +
		"Working•Working•Working•Working•Working•Working•\n" +
		"W • Wo • Wor • Work • Worki • Workin • Working •\n" +
		"Working•Working•Working•Working•Working•Working•\n" +
		"Wor•Work•Worki•Workin•Working•Working•Working•\n" +
		"orking•rking•king•ing•ng•g\n"

	output := collapseSpinnerNoise(input)

	if len(input) < 500 {
		t.Fatalf("test input must be >= 500 chars for real soup test, got %d", len(input))
	}

	if len(output) >= 200 {
		t.Fatalf("collapseSpinnerNoise(input) length = %d, want < 200", len(output))
	}

	if !strings.Contains(output, "Working…") {
		t.Fatalf("output must contain 'Working…', got %q", output)
	}
}

func TestStripANSI(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "plain text passthrough",
			in:   "plain text",
			want: "plain text",
		},
		{
			name: "color codes",
			in:   "\x1b[31mred\x1b[0m",
			want: "red",
		},
		{
			name: "cursor movement",
			in:   "before\x1b[2K\x1b[1;4Hafter",
			want: "beforeafter",
		},
		{
			name: "osc title terminated by bel",
			in:   "a\x1b]0;window title\x07b",
			want: "ab",
		},
		{
			name: "osc title terminated by st",
			in:   "a\x1b]2;window title\x1b\\b",
			want: "ab",
		},
		{
			name: "multi-line input preserves newline tab and carriage return",
			in:   "one\n\t\x1b[32mtwo\x1b[0m\rthree",
			want: "one\n\ttwo\rthree",
		},
		{
			name: "lone control chars are removed",
			in:   "a\x00b\x08c\x7fd",
			want: "abcd",
		},
		{
			name: "incomplete csi does not panic",
			in:   "keep\x1b[31",
			want: "keep",
		},
		{
			name: "incomplete osc does not panic",
			in:   "keep\x1b]0;title",
			want: "keep",
		},
		{
			name: "lone escape is removed",
			in:   "keep\x1bgoing",
			want: "keepgoing",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := StripANSI(tt.in); got != tt.want {
				t.Fatalf("StripANSI(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}
