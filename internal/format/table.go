package format

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// Block represents either a prose markdown block or a parsed GFM table.
type Block struct {
	IsTable bool
	Text    string
	Headers []string
	Rows    [][]string
}

var sepCellRe = regexp.MustCompile(`^:?-{2,}:?$`)

func isTableRowLine(line string) bool {
	s := strings.TrimSpace(line)
	return strings.Contains(s, "|")
}

func splitPipeCells(line string) []string {
	s := strings.TrimSpace(line)
	s = strings.TrimPrefix(s, "|")
	s = strings.TrimSuffix(s, "|")
	parts := strings.Split(s, "|")
	out := make([]string, len(parts))
	for i, p := range parts {
		out[i] = strings.TrimSpace(p)
	}
	return out
}

func isSeparatorRow(line string, expectedCols int) bool {
	if !isTableRowLine(line) {
		return false
	}
	cells := splitPipeCells(line)
	if len(cells) < 2 || (expectedCols > 0 && len(cells) != expectedCols) {
		return false
	}
	for _, c := range cells {
		if !sepCellRe.MatchString(c) {
			return false
		}
	}
	return true
}

// ParseBlocks splits Markdown into prose and GFM table blocks, ignoring fenced code blocks.
func ParseBlocks(md string) []Block {
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	var blocks []Block
	var prose []string
	inCode := false

	flushProse := func() {
		if len(prose) == 0 {
			return
		}
		txt := strings.TrimSpace(strings.Join(prose, "\n"))
		prose = prose[:0]
		if txt != "" {
			blocks = append(blocks, Block{Text: txt})
		}
	}

	for i := 0; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if strings.HasPrefix(trimmed, "```") {
			inCode = !inCode
			prose = append(prose, lines[i])
			continue
		}
		if !inCode && i+1 < len(lines) && isTableRowLine(lines[i]) {
			headers := splitPipeCells(lines[i])
			if len(headers) >= 2 && isSeparatorRow(lines[i+1], len(headers)) {
				flushProse()
				var rows [][]string
				j := i + 2
				for j < len(lines) {
					rowTrim := strings.TrimSpace(lines[j])
					if rowTrim == "" || !isTableRowLine(lines[j]) || strings.HasPrefix(rowTrim, "```") {
						break
					}
					cells := splitPipeCells(lines[j])
					for len(cells) < len(headers) {
						cells = append(cells, "")
					}
					if len(cells) > len(headers) {
						cells = cells[:len(headers)]
					}
					rows = append(rows, cells)
					j++
				}
				blocks = append(blocks, Block{
					IsTable: true,
					Headers: headers,
					Rows:    rows,
				})
				i = j - 1
				continue
			}
		}
		prose = append(prose, lines[i])
	}
	flushProse()
	return blocks
}

// FormatForWeixin converts Markdown tables into clean mobile-friendly key-value card blocks.
func FormatForWeixin(md string) string {
	blocks := ParseBlocks(md)
	if len(blocks) == 0 {
		return md
	}
	hasTable := false
	for _, b := range blocks {
		if b.IsTable {
			hasTable = true
			break
		}
	}
	if !hasTable {
		return md
	}

	var parts []string
	for _, b := range blocks {
		if !b.IsTable {
			parts = append(parts, b.Text)
			continue
		}
		var tb strings.Builder
		if len(b.Headers) == 2 {
			tb.WriteString(fmt.Sprintf("【%s · %s】\n", b.Headers[0], b.Headers[1]))
			for _, r := range b.Rows {
				tb.WriteString(fmt.Sprintf("· %s：%s\n", r[0], r[1]))
			}
		} else {
			for idx, r := range b.Rows {
				if idx > 0 {
					tb.WriteByte('\n')
				}
				tb.WriteString(fmt.Sprintf("▸ %s\n", r[0]))
				for c := 1; c < len(b.Headers); c++ {
					tb.WriteString(fmt.Sprintf("  · %s: %s\n", b.Headers[c], r[c]))
				}
			}
		}
		parts = append(parts, strings.TrimSpace(tb.String()))
	}
	return strings.Join(parts, "\n\n")
}

// BuildFeishuCard2 builds a Feishu Card JSON 2.0 payload with native "table" elements for Markdown tables.
func BuildFeishuCard2(md string) string {
	blocks := ParseBlocks(md)
	elements := make([]map[string]any, 0, len(blocks))

	for idx, b := range blocks {
		if !b.IsTable {
			elements = append(elements, map[string]any{
				"tag":     "markdown",
				"content": b.Text,
			})
			continue
		}
		cols := make([]map[string]any, len(b.Headers))
		for c, h := range b.Headers {
			cols[c] = map[string]any{
				"name":         fmt.Sprintf("c%d", c),
				"display_name": h,
				"width":        "auto",
				"data_type":    "lark_md",
			}
		}
		rows := make([]map[string]any, 0, len(b.Rows))
		for _, r := range b.Rows {
			rowObj := make(map[string]any, len(b.Headers))
			for c := range b.Headers {
				val := ""
				if c < len(r) {
					val = r[c]
				}
				rowObj[fmt.Sprintf("c%d", c)] = val
			}
			rows = append(rows, rowObj)
		}
		pageSize := len(rows)
		if pageSize < 1 {
			pageSize = 1
		}
		if pageSize > 10 {
			pageSize = 10
		}
		elements = append(elements, map[string]any{
			"tag":        "table",
			"element_id": fmt.Sprintf("tbl_%d", idx),
			"page_size":  pageSize,
			"row_height": "low",
			"header_style": map[string]any{
				"text_align":       "left",
				"text_size":        "normal",
				"background_style": "grey",
				"bold":             true,
				"lines":            1,
			},
			"columns": cols,
			"rows":    rows,
		})
	}

	if len(elements) == 0 {
		elements = append(elements, map[string]any{"tag": "markdown", "content": md})
	}

	card := map[string]any{
		"schema": "2.0",
		"body": map[string]any{
			"elements": elements,
		},
	}
	raw, _ := json.Marshal(card)
	return string(raw)
}
