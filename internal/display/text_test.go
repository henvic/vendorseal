package display

import "testing"

func TestMarkers(t *testing.T) {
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
