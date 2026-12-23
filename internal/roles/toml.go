package roles

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// tomlDoc holds top-level keys and named array-of-table entries (only [[member]] is used).
type tomlDoc struct {
	root    map[string]any
	members []map[string]any
}

// parseTOML parses the TOML subset used by role files: top-level key = string /
// array of strings / bool, [[member]] array tables, literal ”'...”' and '...',
// basic "..." strings with escapes, and # comments outside strings.
func parseTOML(src string) (*tomlDoc, error) {
	p := &tomlParser{src: src}
	doc := &tomlDoc{root: map[string]any{}}
	cur := doc.root
	p.skipSpaceComments(true)
	for !p.eof() {
		if strings.HasPrefix(p.rest(), "[[") {
			p.pos += 2
			name, err := p.parseKey()
			if err != nil {
				return nil, err
			}
			if err := p.expect("]]"); err != nil {
				return nil, err
			}
			if name != "member" {
				return nil, fmt.Errorf("toml: 不支持的数组表 [[%s]]", name)
			}
			m := map[string]any{}
			doc.members = append(doc.members, m)
			cur = m
		} else if p.peek() == '[' {
			return nil, fmt.Errorf("toml: 不支持普通表头（仅支持 [[member]]），位置 %d", p.pos)
		} else {
			key, err := p.parseKey()
			if err != nil {
				return nil, err
			}
			p.skipInlineSpace()
			if err := p.expect("="); err != nil {
				return nil, err
			}
			p.skipInlineSpace()
			val, err := p.parseValue()
			if err != nil {
				return nil, fmt.Errorf("toml: 键 %s: %w", key, err)
			}
			if _, dup := cur[key]; dup {
				return nil, fmt.Errorf("toml: 重复键 %s", key)
			}
			cur[key] = val
		}
		p.skipInlineSpace()
		if !p.eof() && p.peek() == '#' {
			p.skipComment()
		}
		if !p.eof() {
			if p.peek() == '\r' {
				p.pos++
			}
			if !p.eof() && p.peek() != '\n' {
				return nil, fmt.Errorf("toml: 键值后存在意外字符 %q", p.peek())
			}
			if !p.eof() {
				p.pos++
			}
		}
		p.skipSpaceComments(true)
	}
	return doc, nil
}

type tomlParser struct {
	src string
	pos int
}

func (p *tomlParser) eof() bool    { return p.pos >= len(p.src) }
func (p *tomlParser) rest() string { return p.src[p.pos:] }
func (p *tomlParser) peek() byte   { return p.src[p.pos] }

func (p *tomlParser) skipInlineSpace() {
	for !p.eof() && (p.peek() == ' ' || p.peek() == '\t') {
		p.pos++
	}
}

func (p *tomlParser) skipComment() {
	for !p.eof() && p.peek() != '\n' {
		p.pos++
	}
}

func (p *tomlParser) skipSpaceComments(newlines bool) {
	for !p.eof() {
		switch p.peek() {
		case ' ', '\t', '\r':
			p.pos++
		case '\n':
			if !newlines {
				return
			}
			p.pos++
		case '#':
			p.skipComment()
		default:
			return
		}
	}
}

func (p *tomlParser) expect(tok string) error {
	if !strings.HasPrefix(p.rest(), tok) {
		return fmt.Errorf("toml: 期望 %q（偏移 %d）", tok, p.pos)
	}
	p.pos += len(tok)
	return nil
}

func (p *tomlParser) parseKey() (string, error) {
	p.skipInlineSpace()
	if p.eof() {
		return "", fmt.Errorf("toml: 缺少键名")
	}
	if p.peek() == '"' || p.peek() == '\'' {
		v, err := p.parseValue()
		if err != nil {
			return "", err
		}
		s, ok := v.(string)
		if !ok || s == "" {
			return "", fmt.Errorf("toml: 无效键名")
		}
		return s, nil
	}
	start := p.pos
	for !p.eof() {
		c := p.peek()
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			p.pos++
			continue
		}
		break
	}
	if start == p.pos {
		return "", fmt.Errorf("toml: 无效键名（偏移 %d）", start)
	}
	return p.src[start:p.pos], nil
}

func (p *tomlParser) parseValue() (any, error) {
	p.skipInlineSpace()
	if p.eof() {
		return nil, fmt.Errorf("toml: 缺少值")
	}
	switch {
	case strings.HasPrefix(p.rest(), "'''"):
		return p.parseMultilineLiteral()
	case strings.HasPrefix(p.rest(), `"""`):
		return p.parseMultilineBasic()
	case p.peek() == '\'':
		return p.parseLiteral()
	case p.peek() == '"':
		return p.parseBasic()
	case p.peek() == '[':
		return p.parseArray()
	case strings.HasPrefix(p.rest(), "true") && p.tokenBoundary(4):
		p.pos += 4
		return true, nil
	case strings.HasPrefix(p.rest(), "false") && p.tokenBoundary(5):
		p.pos += 5
		return false, nil
	default:
		return nil, fmt.Errorf("toml: 不支持的值起始（偏移 %d）", p.pos)
	}
}

func (p *tomlParser) tokenBoundary(n int) bool {
	if p.pos+n >= len(p.src) {
		return true
	}
	c := p.src[p.pos+n]
	return c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '#' || c == ',' || c == ']'
}

func trimFirstNewline(s string) string {
	if strings.HasPrefix(s, "\r\n") {
		return s[2:]
	}
	if strings.HasPrefix(s, "\n") {
		return s[1:]
	}
	return s
}

func (p *tomlParser) parseMultilineLiteral() (string, error) {
	p.pos += 3
	end := strings.Index(p.rest(), "'''")
	if end < 0 {
		return "", fmt.Errorf("toml: ''' 字符串未闭合")
	}
	body := trimFirstNewline(p.src[p.pos : p.pos+end])
	p.pos += end + 3
	return body, nil
}

func (p *tomlParser) parseLiteral() (string, error) {
	p.pos++
	end := strings.IndexByte(p.src[p.pos:], '\'')
	if end < 0 {
		return "", fmt.Errorf("toml: 单引号字符串未闭合")
	}
	body := p.src[p.pos : p.pos+end]
	if strings.ContainsAny(body, "\r\n") {
		return "", fmt.Errorf("toml: 单行字符串不能跨行")
	}
	p.pos += end + 1
	return body, nil
}

func (p *tomlParser) parseMultilineBasic() (string, error) {
	p.pos += 3
	var b strings.Builder
	for !p.eof() {
		if strings.HasPrefix(p.rest(), `"""`) {
			p.pos += 3
			return trimFirstNewline(b.String()), nil
		}
		if p.peek() == '\\' {
			r, err := p.readEscape(true)
			if err != nil {
				return "", err
			}
			b.WriteString(r)
			continue
		}
		b.WriteByte(p.peek())
		p.pos++
	}
	return "", fmt.Errorf("toml: \"\"\" 字符串未闭合")
}

func (p *tomlParser) parseBasic() (string, error) {
	p.pos++
	var b strings.Builder
	for !p.eof() {
		c := p.peek()
		if c == '"' {
			p.pos++
			return b.String(), nil
		}
		if c == '\n' || c == '\r' {
			return "", fmt.Errorf("toml: 双引号单行字符串不能跨行")
		}
		if c == '\\' {
			s, err := p.readEscape(false)
			if err != nil {
				return "", err
			}
			b.WriteString(s)
			continue
		}
		b.WriteByte(c)
		p.pos++
	}
	return "", fmt.Errorf("toml: 双引号字符串未闭合")
}

func (p *tomlParser) readEscape(multiline bool) (string, error) {
	p.pos++ // skip backslash
	if p.eof() {
		return "", fmt.Errorf("toml: 转义序列不完整")
	}
	if multiline {
		if p.peek() == '\n' || p.peek() == '\r' || p.peek() == ' ' || p.peek() == '\t' {
			// Line-ending backslash trims whitespace to next non-space.
			save := p.pos
			for !p.eof() && (p.peek() == ' ' || p.peek() == '\t') {
				p.pos++
			}
			if !p.eof() && (p.peek() == '\n' || p.peek() == '\r') {
				for !p.eof() && (p.peek() == ' ' || p.peek() == '\t' || p.peek() == '\r' || p.peek() == '\n') {
					p.pos++
				}
				return "", nil
			}
			p.pos = save
		}
	}
	c := p.peek()
	p.pos++
	switch c {
	case 'b':
		return "\b", nil
	case 't':
		return "\t", nil
	case 'n':
		return "\n", nil
	case 'f':
		return "\f", nil
	case 'r':
		return "\r", nil
	case '"':
		return `"`, nil
	case '\\':
		return `\`, nil
	case 'u', 'U':
		n := 4
		if c == 'U' {
			n = 8
		}
		if p.pos+n > len(p.src) {
			return "", fmt.Errorf("toml: unicode 转义长度不足")
		}
		code, err := strconv.ParseUint(p.src[p.pos:p.pos+n], 16, 32)
		if err != nil || !utf8.ValidRune(rune(code)) {
			return "", fmt.Errorf("toml: 非法 unicode 转义")
		}
		p.pos += n
		return string(rune(code)), nil
	default:
		return "", fmt.Errorf("toml: 不支持的转义 \\%c", c)
	}
}

func (p *tomlParser) parseArray() ([]string, error) {
	p.pos++ // [
	out := []string{}
	p.skipSpaceComments(true)
	if !p.eof() && p.peek() == ']' {
		p.pos++
		return out, nil
	}
	for {
		p.skipSpaceComments(true)
		if p.eof() || (p.peek() != '"' && p.peek() != '\'' && !strings.HasPrefix(p.rest(), "'''") && !strings.HasPrefix(p.rest(), `"""`)) {
			return nil, fmt.Errorf("toml: 数组元素必须是字符串")
		}
		v, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		out = append(out, v.(string))
		p.skipSpaceComments(true)
		if p.eof() {
			return nil, fmt.Errorf("toml: 数组未闭合")
		}
		if p.peek() == ',' {
			p.pos++
			p.skipSpaceComments(true)
			if !p.eof() && p.peek() == ']' {
				p.pos++
				return out, nil
			}
			continue
		}
		if p.peek() == ']' {
			p.pos++
			return out, nil
		}
		return nil, fmt.Errorf("toml: 数组元素后期望 ',' 或 ']'")
	}
}
