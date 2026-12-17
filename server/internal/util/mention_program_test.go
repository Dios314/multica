package util

import (
	"reflect"
	"testing"
)

func TestParseMentionsProgramForms(t *testing.T) {
	progA := "550e8400-e29b-41d4-a716-446655440000"
	progAUpper := "550E8400-E29B-41D4-A716-446655440000"
	progB := "660e8400-e29b-41d4-a716-446655440001"
	agentID := "770e8400-e29b-41d4-a716-446655440002"

	cases := []struct {
		name    string
		content string
		want    []Mention
	}{
		{
			name:    "canonical program mention",
			content: "Please run [@Bash](mention://program/" + progA + ") now.",
			want:    []Mention{{Type: "program", ID: progA}},
		},
		{
			name:    "duplicate program mention with mixed UUID case normalizes and deduplicates",
			content: "[@Bash](mention://program/" + progAUpper + ") and again [@Bash](mention://program/" + progA + ")",
			want:    []Mention{{Type: "program", ID: progA}},
		},
		{
			name:    "multiple distinct programs and agent preserve order",
			content: "[@Lint](mention://program/" + progA + ") [@Deploy](mention://program/" + progB + ") [@Bot](mention://agent/" + agentID + ")",
			want: []Mention{
				{Type: "program", ID: progA},
				{Type: "program", ID: progB},
				{Type: "agent", ID: agentID},
			},
		},
		{
			name:    "plain @Bash text is inert",
			content: "Run @Bash --flag now",
			want:    nil,
		},
		{
			name:    "inline code span is inert",
			content: "Use `[@Bash](mention://program/" + progA + ")` to invoke.",
			want:    nil,
		},
		{
			name:    "fenced code block is inert",
			content: "```markdown\n[@Bash](mention://program/" + progA + ")\n```",
			want:    nil,
		},
		{
			name:    "image link is inert",
			content: "![@Bash](mention://program/" + progA + ")",
			want:    nil,
		},
		{
			name:    "reference link is inert",
			content: "[@Bash][p]\n\n[p]: mention://program/" + progA,
			want:    nil,
		},
		{
			name:    "malformed non-UUID program target is inert",
			content: "[@Bash](mention://program/not-a-uuid) and [@Bash](mention://program/12345)",
			want:    nil,
		},
		{
			name:    "empty or invisible label is inert",
			content: "[](mention://program/" + progA + ") [@](mention://program/" + progA + ") [   ](mention://program/" + progA + ")",
			want:    nil,
		},
		{
			name:    "link with title or angle brackets is inert",
			content: "[@Bash](mention://program/" + progA + ` "title") and [@Bash](<mention://program/` + progA + ">)",
			want:    nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseMentions(tc.content)
			if len(got) == 0 && len(tc.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ParseMentions(%q) = %+v, want %+v", tc.content, got, tc.want)
			}
		})
	}
}
