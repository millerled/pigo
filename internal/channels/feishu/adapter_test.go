package feishu

import (
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestExtractPostImageKeysAndUTF8Chunking(t *testing.T) {
	raw := `{"title":"图集","content":[[{"tag":"text","text":"看看"},{"tag":"img","image_key":"img_1"}],[{"tag":"img","image_key":"img_2"}]]}`
	got := extractPostImageKeys(raw, 4)
	want := []string{"img_1", "img_2"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("extractPostImageKeys = %v, want %v", got, want)
	}

	sample := strings.Repeat("中文表格🔥测试行\n", 100)
	chunks := splitUTF8Chunks(sample, 200)
	if len(chunks) < 2 {
		t.Fatalf("expected multiple chunks, got %d", len(chunks))
	}
	var rebuilt strings.Builder
	for i, ch := range chunks {
		if !utf8.ValidString(ch) {
			t.Fatalf("chunk %d is invalid UTF-8", i)
		}
		if len(ch) > 200 {
			t.Fatalf("chunk %d exceeds maxBytes: %d", i, len(ch))
		}
		rebuilt.WriteString(ch)
	}
	if rebuilt.String() != sample {
		t.Fatalf("rebuilt text mismatch after chunking")
	}
}
