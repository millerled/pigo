package format

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestTableParsingAndRenderers(t *testing.T) {
	md := "状态汇总：\n\n| 模块 | 状态 | 内存 |\n|---|---|---|\n| PiGo | 在线 | 29 MB |\n| Feishu | 已连 | 0 MB |\n\n全部正常。"

	blocks := ParseBlocks(md)
	if len(blocks) != 3 || blocks[0].IsTable || !blocks[1].IsTable || blocks[2].IsTable {
		t.Fatalf("unexpected blocks: %+v", blocks)
	}
	if len(blocks[1].Headers) != 3 || len(blocks[1].Rows) != 2 {
		t.Fatalf("unexpected table dims: %+v", blocks[1])
	}

	wx := FormatForWeixin(md)
	if strings.Contains(wx, "|---|") || !strings.Contains(wx, "▸ PiGo") || !strings.Contains(wx, "· 内存: 29 MB") {
		t.Fatalf("unexpected WeChat table output:\n%s", wx)
	}

	cardStr := BuildFeishuCard2(md)
	var card map[string]any
	if err := json.Unmarshal([]byte(cardStr), &card); err != nil {
		t.Fatalf("invalid Feishu Card2 JSON: %v", err)
	}
	body := card["body"].(map[string]any)
	elems := body["elements"].([]any)
	if len(elems) != 3 {
		t.Fatalf("expected 3 elements, got %d", len(elems))
	}
	tbl := elems[1].(map[string]any)
	if tbl["tag"] != "table" {
		t.Fatalf("expected table element, got %v", tbl["tag"])
	}
}
