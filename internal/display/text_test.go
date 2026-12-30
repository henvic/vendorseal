package display

import "testing"

func TestDiagnostic(t *testing.T) {
	t.Parallel()
	const input = "go:\r\n\tline\n\x1b[31m\r\u202e"
	const want = "go:\n\tline\n⟦U+001B⟧[31m⟦U+000D⟧⟦U+202E⟧"
	if got := Diagnostic(input); got != want {
		t.Errorf("Diagnostic = %q, want %q", got, want)
	}
	if got := Multiline(input); got != want {
		t.Errorf("Multiline = %q, want %q", got, want)
	}
	if Source("\n") != "⟦U+000A⟧" || Text("\n") != "⟦U+000A⟧" {
		t.Error("single-line text should still escape line breaks")
	}
}

func TestMarkers(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ input, want string }{
		{"\u202e", "⟦U+202E⟧"},
		{`\u202e`, `\u202e`},
		{"⟦U+202E⟧", "⟦U+27E6⟧U+202E⟧"},
		{"\xff", "⟦0xFF⟧"},
		{"\t", "⟦U+0009⟧"},
		{"⇥", "⇥"},
		{"\u034f\ufe0f\U000e0100", "⟦U+034F⟧⟦U+FE0F⟧⟦U+E0100⟧"},
		{"\u115f\u1160\u3164\uffa0\u2800", "⟦U+115F⟧⟦U+1160⟧⟦U+3164⟧⟦U+FFA0⟧⟦U+2800⟧"},
		{"e\u0301한글", "e\u0301한글"},
	} {
		if got := Text(tc.input); got != tc.want {
			t.Errorf("Text(%q) = %q, want %q", tc.input, got, tc.want)
		}
		want := tc.want
		if tc.input == "\t" {
			want = "\t"
		}
		if got := Source(tc.input); got != want {
			t.Errorf("Source(%q) = %q, want %q", tc.input, got, want)
		}
	}
}
