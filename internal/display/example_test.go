package display_test

import (
	"fmt"

	"github.com/henvic/vendorseal/internal/display"
)

func ExampleText() {
	fmt.Println(display.Text("dep\tname\u202e"))
	// Output:
	// dep⟦U+0009⟧name⟦U+202E⟧
}

func ExampleSource() {
	fmt.Println(display.Source("\tline\x1b[31m"))
	// Output:
	// 	line⟦U+001B⟧[31m
}

func ExampleMultiline() {
	fmt.Println(display.Multiline("first\r\n\tsecond\x1b[0m"))
	// Output:
	// first
	// 	second⟦U+001B⟧[0m
}
