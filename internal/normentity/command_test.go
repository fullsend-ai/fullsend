package normentity

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCommandToken(t *testing.T) {
	tests := []struct {
		name string
		text string
		want Field[string]
	}{
		{name: "command alone", text: "/fs-code", want: Known("/fs-code")},
		{name: "command with instruction", text: "/fs-code fix the parser\nmore", want: Known("/fs-code")},
		{name: "leading whitespace", text: " \t/fs-fix now", want: Known("/fs-fix")},
		{name: "unicode whitespace delimits", text: "/fs-fix" + string(rune(0x3000)) + "now", want: Known("/fs-fix")},
		{name: "no-break space delimits", text: "/fs-fix" + string(rune(0xA0)) + "now", want: Known("/fs-fix")},
		{name: "two code points", text: "/a", want: Known("/a")},
		{name: "multibyte token counts code points", text: "/" + strings.Repeat("é", 63), want: Known("/" + strings.Repeat("é", 63))},
		{name: "bare slash", text: "/ fix", want: Null[string]()},
		{name: "overlong token is not truncated", text: "/" + strings.Repeat("a", 64), want: Null[string]()},
		{name: "no slash", text: "please /fs-code", want: Null[string]()},
		{name: "command on a later line", text: "hello\n/fs-code", want: Null[string]()},
		{name: "empty text", text: "", want: Null[string]()},
		{name: "blank first line", text: "  \n/fs-code", want: Null[string]()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, CommandToken(tt.text))
		})
	}
}
