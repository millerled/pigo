package tools

import (
	"testing"
	"unicode/utf8"
)

func TestDecodeConsoleOutput(t *testing.T) {
	gbk := []byte{0xD6, 0xD0, 0xCE, 0xC4} // GBK/936 for 中文
	mixed := append([]byte("name="), gbk...)

	cases := []struct {
		name string
		in   []byte
		want string
	}{
		{"empty", nil, ""},
		{"plain-ascii", []byte("Exit code: 0"), "Exit code: 0"},
		{"valid-utf8", []byte("已生成文件"), "已生成文件"},
		{"gbk", gbk, "中文"},
		{"gbk-with-ascii", mixed, "name=中文"},
	}

	for _, c := range cases {
		got := decodeConsoleOutput(c.in)
		if got != c.want {
			t.Fatalf("%s: decodeConsoleOutput(%q) = %q, want %q", c.name, c.in, got, c.want)
		}
	}
}

func TestDecodeConsoleOutputNeverReturnsInvalidUTF8(t *testing.T) {
	// Garbage that is neither valid UTF-8 nor meaningful GBK must still come
	// back as valid UTF-8 so it can be embedded safely in tool results.
	raw := []byte{0xFF, 0xFE, 0x80, 0x81}
	got := decodeConsoleOutput(raw)
	if got == "" {
		t.Fatalf("expected non-empty output")
	}
	if !utf8.ValidString(got) {
		t.Fatalf("result is not valid UTF-8: %q", got)
	}
}
