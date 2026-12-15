package main

import (
	"html"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Telegram shows a small set of HTML tags. The agent writes ordinary markdown, so its answers are turned into
// that HTML here: bold, italic, strike-through, code, code blocks, links, headings, lists and tables.

var (
	tgBold   = regexp.MustCompile(`\*\*([^\n]+?)\*\*|__([^\n_]+?)__`)
	tgItalic = regexp.MustCompile(`(^|[\s(])[*_]([^*_\s][^*_\n]*?)[*_]($|[\s).,!?:;])`)
	tgStrike = regexp.MustCompile(`~~([^\n]+?)~~`)
	tgLink   = regexp.MustCompile(`\[([^\]\n]+)\]\((https?://[^\s)]+)\)`)
	tgHead   = regexp.MustCompile(`^\s*#{1,6}\s+(.*)$`)
	tgBullet = regexp.MustCompile(`^(\s*)[-*•]\s+(.*)$`)
	tgRule   = regexp.MustCompile(`^\s*(-{3,}|\*{3,}|_{3,})\s*$`)
	tgSepRow = regexp.MustCompile(`^[\s|:-]+$`)
	tgTag    = regexp.MustCompile(`<[^>]+>`)
)

// tgInline formats one line of text. Text inside `backticks` is code and is left exactly as written.
func tgInline(s string) string {
	parts := strings.Split(s, "`")
	for i, p := range parts {
		p = html.EscapeString(p)
		if i%2 == 1 && i < len(parts)-1 {
			parts[i] = "<code>" + p + "</code>"
			continue
		}
		if i%2 == 1 { // a lone backtick with no partner
			p = "`" + p
		}
		p = tgLink.ReplaceAllString(p, `<a href="$2">$1</a>`)
		p = tgBold.ReplaceAllString(p, "<b>$1$2</b>")
		p = tgItalic.ReplaceAllString(p, "$1<i>$2</i>$3")
		parts[i] = tgStrike.ReplaceAllString(p, "<s>$1</s>")
	}
	return strings.Join(parts, "")
}

// tgPre wraps text as one or more code blocks, none longer than limit.
func tgPre(text, lang string, limit int) []string {
	open, shut := "<pre>", "</pre>"
	if lang != "" {
		open, shut = `<pre><code class="language-`+html.EscapeString(lang)+`">`, "</code></pre>"
	}
	var out []string
	var cur strings.Builder
	n := 0 // characters in cur as Telegram counts them: the text itself, not its HTML escapes
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, open+strings.TrimRight(cur.String(), "\n")+shut)
			cur.Reset()
			n = 0
		}
	}
	for _, line := range strings.Split(text, "\n") {
		r := []rune(line)
		for len(r) > limit { // one enormous line
			flush()
			out = append(out, open+html.EscapeString(string(r[:limit]))+shut)
			r = r[limit:]
		}
		if n+len(r)+1 > limit {
			flush()
		}
		cur.WriteString(html.EscapeString(string(r)) + "\n")
		n += len(r) + 1
	}
	flush()
	return out
}

// tgTable turns a markdown table into short lines that read well on a phone, since Telegram has no tables and
// a fixed-width block wraps into noise on a narrow screen. Two columns become "name: value" lines; more columns
// become one small card for each row, with the column names as labels.
func tgTable(rows []string) []string {
	var cells [][]string
	for _, r := range rows {
		if tgSepRow.MatchString(r) {
			continue
		}
		cs := strings.Split(strings.Trim(strings.TrimSpace(r), "|"), "|")
		for i := range cs {
			cs[i] = strings.TrimSpace(cs[i])
		}
		cells = append(cells, cs)
	}
	if len(cells) < 2 { // only a header, or one loose row
		var out []string
		for _, cs := range cells {
			out = append(out, tgInline(strings.Join(cs, " · ")))
		}
		return out
	}
	head, bold := cells[0], func(c string) string { return "<b>" + tgInline(strings.ReplaceAll(c, "**", "")) + "</b>" }
	var out []string
	for _, cs := range cells[1:] {
		if len(head) <= 2 {
			line := "• " + bold(cs[0])
			if len(cs) > 1 && cs[1] != "" {
				line += ": " + tgInline(cs[1])
			}
			out = append(out, line)
			continue
		}
		card := bold(cs[0])
		for i := 1; i < len(cs); i++ {
			if cs[i] == "" {
				continue
			}
			label := ""
			if i < len(head) && head[i] != "" {
				label = tgInline(strings.ReplaceAll(head[i], "**", "")) + ": "
			}
			card += "\n   " + label + tgInline(cs[i])
		}
		out = append(out, card, "")
	}
	return out
}

// tgMessages turns a markdown answer into Telegram HTML, split into messages that fit Telegram's size limit.
// A message never ends inside a tag or a code block.
func tgMessages(md string) []string {
	const limit = 3800
	var blocks []string // each is complete HTML on its own
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trim := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trim, "```"):
			lang := strings.TrimSpace(strings.TrimPrefix(trim, "```"))
			var body []string
			for i++; i < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[i]), "```"); i++ {
				body = append(body, lines[i])
			}
			blocks = append(blocks, tgPre(strings.Join(body, "\n"), lang, 4000)...) // a code block stays whole in one message whenever Telegram's size allows
		case strings.HasPrefix(trim, "|") && strings.HasSuffix(trim, "|") && len(trim) > 1:
			var rows []string
			for ; i < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i]), "|"); i++ {
				rows = append(rows, lines[i])
			}
			i--
			blocks = append(blocks, tgTable(rows)...)
		case strings.HasPrefix(trim, ">"): // quoted lines become one Telegram quote
			var q []string
			for ; i < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i]), ">"); i++ {
				q = append(q, tgInline(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[i]), ">"))))
			}
			i--
			blocks = append(blocks, "<blockquote>"+strings.Join(q, "\n")+"</blockquote>")
		case tgRule.MatchString(line):
			blocks = append(blocks, "")
		case tgHead.MatchString(line):
			blocks = append(blocks, "<b>"+tgInline(tgHead.FindStringSubmatch(line)[1])+"</b>")
		case tgBullet.MatchString(line):
			m := tgBullet.FindStringSubmatch(line)
			if m[1] != "" { // a nested item: a small indent survives on a phone, a deep one does not
				blocks = append(blocks, "   ◦ "+tgInline(m[2]))
			} else {
				blocks = append(blocks, "• "+tgInline(m[2]))
			}
		default:
			for r := []rune(line); len(r) > limit; r = []rune(line) { // a very long paragraph
				blocks = append(blocks, tgInline(string(r[:limit])))
				line = string(r[limit:])
			}
			blocks = append(blocks, tgInline(line))
		}
	}
	var out []string
	var cur strings.Builder
	for _, b := range blocks {
		if cur.Len() > 0 && utf8.RuneCountInString(cur.String())+utf8.RuneCountInString(b) > limit {
			out = append(out, strings.TrimSpace(cur.String()))
			cur.Reset()
		}
		if b == "" && (cur.Len() == 0 || strings.HasSuffix(cur.String(), "\n\n")) {
			continue // never more than one empty line in a row, and none at the top of a message
		}
		cur.WriteString(b + "\n")
	}
	if s := strings.TrimSpace(cur.String()); s != "" {
		out = append(out, s)
	}
	return out
}

// tgPlain removes the formatting again, for the rare message Telegram refuses to parse.
func tgPlain(h string) string { return html.UnescapeString(tgTag.ReplaceAllString(h, "")) }
