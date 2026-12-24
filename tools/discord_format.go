package tools

import (
	"cmp"
	"regexp"
	"strings"
)

var tableDelimiterRe = regexp.MustCompile(`^\s*\|?\s*:?-+:?\s*(\|\s*:?-+:?\s*)*\|?\s*$`)

const codeFence = "```"

// Discord reads the word after an opening fence as the language only when a
// line break follows it.
var fenceLanguageRe = regexp.MustCompile(`^[\w+.#-]{1,30}\n`)

// openBlock returns the line that opens the code block s[:end] ends in, such as
// "```go\n", and where in s that block starts. The line is empty outside a code
// block. block is the same line for the start of s; a block that began before s
// starts at -1.
func openBlock(s string, end int, block string) (string, int) {
	start := -1
	for i := 0; ; {
		next := strings.Index(s[i:end], codeFence)
		if next < 0 {
			return block, start
		}
		start = i + next
		i = start + len(codeFence)
		if block != "" {
			block = ""
		} else {
			block = codeFence + cmp.Or(fenceLanguageRe.FindString(s[i:]), "\n")
		}
	}
}

// ConvertTables rewrites markdown tables, which Discord shows as raw pipes,
// into lists. A two-column row becomes "- **name**: value"; a wider row
// becomes a bold name line followed by one "- Header: value" item per column,
// with a blank line between rows.
// Tables inside code blocks are left alone.
func ConvertTables(s string) string {
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	block := ""
	for i := 0; i < len(lines); i++ {
		blockBefore := block
		block, _ = openBlock(lines[i], len(lines[i]), block)
		if blockBefore != "" || block != "" || !isTableStart(lines, i) {
			out = append(out, lines[i])
			continue
		}
		header := tableCells(lines[i])
		i += 2
		if i >= len(lines) || !isTableRow(lines[i]) {
			for _, c := range header {
				if c != "" {
					out = append(out, "- "+c)
				}
			}
		}
		for row := 0; i < len(lines) && isTableRow(lines[i]); i, row = i+1, row+1 {
			if row > 0 && len(header) > 2 {
				out = append(out, "")
			}
			out = append(out, tableRow(header, tableCells(lines[i]))...)
		}
		i--
	}
	return strings.Join(out, "\n")
}

func isTableStart(lines []string, i int) bool {
	return i+1 < len(lines) &&
		strings.Contains(lines[i], "|") &&
		strings.Contains(lines[i+1], "|") &&
		tableDelimiterRe.MatchString(lines[i+1])
}

func isTableRow(line string) bool {
	block, _ := openBlock(line, len(line), "")
	return block == "" && strings.Contains(line, "|")
}

func tableCells(line string) []string {
	const escapedPipe = "\x00"
	line = strings.ReplaceAll(strings.TrimSpace(line), `\|`, escapedPipe)
	line = strings.TrimPrefix(line, "|")
	line = strings.TrimSuffix(line, "|")
	cells := strings.Split(line, "|")
	for i, c := range cells {
		cells[i] = strings.TrimSpace(strings.ReplaceAll(c, escapedPipe, "|"))
	}
	return cells
}

func tableRow(header, cells []string) []string {
	name := cells[0]
	if name != "" && !strings.Contains(name, "**") {
		name = "**" + name + "**"
	}
	var values []string
	for i, c := range cells[1:] {
		if strings.Trim(c, "-—– ") == "" {
			continue
		}
		if len(header) > 2 && i+1 < len(header) && header[i+1] != "" {
			c = header[i+1] + ": " + c
		}
		values = append(values, c)
	}
	if len(header) <= 2 {
		if len(values) == 0 {
			return []string{"- " + name}
		}
		if name == "" {
			return []string{"- " + values[0]}
		}
		return []string{"- " + name + ": " + strings.Join(values, " ")}
	}
	var lines []string
	if name != "" {
		lines = append(lines, name)
	}
	for _, v := range values {
		lines = append(lines, "- "+v)
	}
	return lines
}
