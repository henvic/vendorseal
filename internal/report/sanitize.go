package report

import (
	"io/fs"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	// bearerTokenRe matches HTTP Bearer tokens redacted from exported reports.
	bearerTokenRe = regexp.MustCompile(`\bBearer\s+[a-zA-Z0-9._~+/=-]{16,}`)
	// secretTokenRe matches GitHub, OpenAI-style, and Google API keys.
	secretTokenRe = regexp.MustCompile(`\b(?:gh[pousr]_|github_pat_|sk-)[a-zA-Z0-9_-]{16,}|\bAIza[0-9A-Za-z_-]{35,}`)
	// keyTokenRe matches key_-prefixed tokens checked for length or digits before redaction.
	keyTokenRe = regexp.MustCompile(`\bkey_[a-zA-Z0-9-]{16,}\b`)
	// publishedVersion matches semantic versions of published Go modules.
	publishedVersion = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?(\+incompatible)?$`)
	// moduleHostRe matches dotted lowercase hostnames in published Go module paths.
	moduleHostRe = regexp.MustCompile(`^[a-z0-9-]+(\.[a-z0-9-]+)+$`)
)

// SanitizeVersion hides local filesystem replacement paths in vendor/modules.txt
// version strings while keeping published module replacements intact.
func SanitizeVersion(spec string) string {
	version, target, ok := strings.Cut(spec, " => ")
	if !ok {
		return spec
	}
	fields := strings.Fields(target)
	if len(fields) == 2 && publishedVersion.MatchString(fields[1]) && isPublishedModulePath(fields[0]) {
		return spec
	}
	return version + " (local replacement)"
}

// isPublishedModulePath reports whether p looks like a valid published Go module
// path with a dotted host.
func isPublishedModulePath(p string) bool {
	if !fs.ValidPath(p) || strings.ContainsAny(p, `\ `) {
		return false
	}
	host, _, _ := strings.Cut(p, "/")
	return moduleHostRe.MatchString(host)
}

// Redact strips control characters and keeps launch links, home-directory paths,
// UNC shares, and common tokens out of exported reports without corrupting
// ordinary security prose (e.g. /etc/passwd, /v2/collect, token: nil, \\d+).
func Redact(value string) string {
	s := normalizeAndStrip(value)
	s = redactPrivateURLs(s)
	s = redactLocalPaths(s)
	s = bearerTokenRe.ReplaceAllString(s, "Bearer [redacted]")
	s = secretTokenRe.ReplaceAllString(s, "[redacted]")
	s = keyTokenRe.ReplaceAllStringFunc(s, func(match string) string {
		suffix := match[len("key_"):]
		if len(suffix) >= 24 || strings.ContainsAny(suffix, "0123456789") {
			return "[redacted]"
		}
		return match
	})
	return s
}

// normalizeAndStrip converts CR and CRLF line endings to LF and removes ASCII
// control characters (other than tab and newline) and Unicode format runes.
func normalizeAndStrip(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '\r' {
			b.WriteByte('\n')
			if i+1 < len(s) && s[i+1] == '\n' {
				i += 2
			} else {
				i++
			}
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		if (r <= 0x08) || (r >= 0x0b && r <= 0x1f) || r == 0x7f || unicode.Is(unicode.Cf, r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// isASCIIAlpha reports whether b is an ASCII letter.
func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// isASCIIDigit reports whether b is an ASCII decimal digit.
func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

// isASCIIAlnum reports whether b is an ASCII letter or decimal digit.
func isASCIIAlnum(b byte) bool {
	return isASCIIAlpha(b) || isASCIIDigit(b)
}

// isASCIIWord reports whether b is an ASCII identifier character (letter, digit, or underscore).
func isASCIIWord(b byte) bool {
	return isASCIIAlnum(b) || b == '_'
}

// isASCIIPunct reports whether b is an ASCII punctuation character escapable in Markdown.
func isASCIIPunct(b byte) bool {
	return (b >= '!' && b <= '/') || (b >= ':' && b <= '@') || (b >= '[' && b <= '`') || (b >= '{' && b <= '~')
}

// hasFoldPrefix reports whether s starts with prefix under Unicode case folding.
func hasFoldPrefix(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

// startsWithSpace reports whether s begins with a Unicode whitespace rune.
func startsWithSpace(s string) bool {
	if s == "" {
		return false
	}
	r, _ := utf8.DecodeRuneInString(s)
	return unicode.IsSpace(r)
}

// isHostBoundary reports whether s begins with a delimiter that can immediately follow a hostname.
func isHostBoundary(s string) bool {
	if s == "" {
		return true
	}
	switch s[0] {
	case ':', '/', '?', '#', '`', ')', ']', '}', ',', ';', '!', '"', '\'', '<', '>':
		return true
	case '.':
		return len(s) == 1 || (!isASCIIAlnum(s[1]) && s[1] != '-')
	}
	return startsWithSpace(s)
}

// matchPrivateHost returns the byte length of a leading loopback host
// (localhost, [::1], or 127.x.x.x), or 0.
func matchPrivateHost(s string) int {
	if hasFoldPrefix(s, "localhost") && isHostBoundary(s[len("localhost"):]) {
		return len("localhost")
	}
	if strings.HasPrefix(s, "[::1]") && isHostBoundary(s[len("[::1]"):]) {
		return len("[::1]")
	}
	if strings.HasPrefix(s, "127.") {
		i := len("127.")
		for octet := range 3 {
			start := i
			for i < len(s) && isASCIIDigit(s[i]) {
				i++
			}
			if i == start {
				return 0
			}
			if octet < 2 {
				if i >= len(s) || s[i] != '.' {
					return 0
				}
				i++
			}
		}
		if isHostBoundary(s[i:]) {
			return i
		}
	}
	return 0
}

// matchPrivateURLPrefix returns the matched prefix length if s starts with a
// file:// URL, an http(s):// loopback or credentialed URL, or a schemeless
// loopback host with a port or path.
func matchPrivateURLPrefix(s string) int {
	if hasFoldPrefix(s, "file://") {
		return len("file://")
	}
	scheme := 0
	if hasFoldPrefix(s, "http://") {
		scheme = len("http://")
	} else if hasFoldPrefix(s, "https://") {
		scheme = len("https://")
	}
	if scheme > 0 {
		rest := s[scheme:]
		if n := matchPrivateHost(rest); n > 0 {
			return scheme + n
		}
		// Credentials in URL: https://user:pass@host
		for j := 0; j < len(rest); {
			if rest[j] == '@' {
				if j > 0 {
					return scheme + j + 1
				}
				break
			}
			if rest[j] == '/' || rest[j] == '?' || rest[j] == '#' || rest[j] == '"' || rest[j] == ']' || rest[j] == '`' || rest[j] == '<' || rest[j] == '>' {
				break
			}
			r, size := utf8.DecodeRuneInString(rest[j:])
			if unicode.IsSpace(r) {
				break
			}
			j += size
		}
		return 0
	}
	// Without a scheme, require an explicit port or path so ordinary prose
	// mentioning "localhost", "127.0.0.1", or "[::1]" stays intact.
	if n := matchPrivateHost(s); n > 0 && n < len(s) &&
		(s[n] == '/' || (s[n] == ':' && n+1 < len(s) && isASCIIDigit(s[n+1]))) {
		return n
	}
	return 0
}

// trimURLTrailing returns the end offset of a URL in s after trimming trailing
// punctuation and unmatched closing brackets, without shrinking past minEnd.
func trimURLTrailing(s string, minEnd int) int {
	end := len(s)
	for end > minEnd {
		switch s[end-1] {
		case '.', ',', ';', '!', '?', ':', '\'':
			end--
		case ')':
			if strings.Count(s[:end], ")") > strings.Count(s[:end], "(") {
				end--
				continue
			}
			return end
		case ']':
			if strings.Count(s[:end], "]") > strings.Count(s[:end], "[") {
				end--
				continue
			}
			return end
		case '}':
			if strings.Count(s[:end], "}") > strings.Count(s[:end], "{") {
				end--
				continue
			}
			return end
		default:
			return end
		}
	}
	return end
}

// redactPrivateURLs replaces local, loopback, file://, and credentialed URLs
// in s with "[private URL]".
func redactPrivateURLs(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if i == 0 || !isASCIIWord(s[i-1]) {
			if n := matchPrivateURLPrefix(s[i:]); n > 0 {
				quoted := i > 0 && s[i-1] == '\''
				end := i + n
				for end < len(s) {
					if s[end] == '`' || s[end] == '"' || s[end] == '<' || s[end] == '>' ||
						(s[end] == '\'' && quoted && (end+1 == len(s) || !isASCIIWord(s[end+1]))) {
						break
					}
					r, size := utf8.DecodeRuneInString(s[end:])
					if unicode.IsSpace(r) {
						break
					}
					end += size
				}
				end = i + trimURLTrailing(s[i:end], n)
				b.WriteString("[private URL]")
				i = end
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		b.WriteRune(r)
		i += size
	}
	return b.String()
}

// isPathStartBoundary reports whether a local path match may start after prev.
func isPathStartBoundary(prev rune, hasPrev bool) bool {
	if !hasPrev || unicode.IsSpace(prev) {
		return true
	}
	switch prev {
	case '(', '"', '\'', '=', '<', '>', '[', '`':
		return true
	}
	return false
}

// isPathStop reports whether r terminates a local path during redaction.
func isPathStop(r rune) bool {
	if unicode.IsSpace(r) {
		return true
	}
	switch r {
	case '"', '\'', '<', '>', '`':
		return true
	}
	return false
}

// isSlash reports whether b is a forward slash or backslash path separator.
func isSlash(b byte) bool {
	return b == '/' || b == '\\'
}

// matchLocalPath returns the byte length of a leading home-directory path or
// Windows UNC share path in s, or 0 if s does not begin with one.
func matchLocalPath(s string) int {
	prefix := 0
	switch {
	case hasFoldPrefix(s, "/users/"):
		prefix = len("/users/")
	case hasFoldPrefix(s, "/home/"):
		prefix = len("/home/")
	case strings.HasPrefix(s, "~/"):
		prefix = len("~/")
	case len(s) >= 9 && isASCIIAlpha(s[0]) && s[1] == ':' && isSlash(s[2]) &&
		strings.EqualFold(s[3:8], "users") && isSlash(s[8]):
		prefix = 9
	case strings.HasPrefix(s, `\\`):
		// Windows UNC path: \\host\share... (rejects escapes like \\d+ or \\r\\n).
		j := 2
		for j < len(s) {
			if s[j] == '\\' || s[j] == '/' {
				break
			}
			r, size := utf8.DecodeRuneInString(s[j:])
			if isPathStop(r) {
				return 0
			}
			j += size
		}
		if j == 2 || j >= len(s) || s[j] != '\\' {
			return 0
		}
		j++ // consume separator '\'
		if j >= len(s) || s[j] == '\\' || s[j] == '/' {
			return 0
		}
		r, size := utf8.DecodeRuneInString(s[j:])
		if isPathStop(r) {
			return 0
		}
		prefix = j + size
	default:
		return 0
	}
	end := prefix
	for end < len(s) {
		r, size := utf8.DecodeRuneInString(s[end:])
		if isPathStop(r) {
			break
		}
		end += size
	}
	if !strings.HasPrefix(s, `\\`) && end == prefix {
		return 0
	}
	return end
}

// redactLocalPaths replaces home-directory and Windows UNC paths in s with "[local path]".
func redactLocalPaths(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	var prev rune
	hasPrev := false
	for i := 0; i < len(s); {
		if isPathStartBoundary(prev, hasPrev) {
			if n := matchLocalPath(s[i:]); n > 0 {
				b.WriteString("[local path]")
				i += n
				prev = ']'
				hasPrev = true
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		b.WriteRune(r)
		prev = r
		hasPrev = true
		i += size
	}
	return b.String()
}

// Text escapes Markdown outside balanced single-line inline code spans so raw
// HTML, @mentions, links/embeds, reference definitions, and block syntax cannot
// inject report markup while preserving ordinary code such as `a < b && c > d`.
func Text(text string) string {
	lines := strings.Split(text, "\n")
	for idx, line := range lines {
		lines[idx] = escapeLine(line)
	}
	return strings.Join(lines, "\n")
}

// escapeLine escapes Markdown on a single line outside balanced backtick code
// spans, treating lines starting with triple backticks as plain text.
func escapeLine(line string) string {
	if hasLeadingTripleBackticks(line) {
		return escapePlain(line, true)
	}
	var out strings.Builder
	out.Grow(len(line) + 8)
	for i := 0; i < len(line); {
		rel := strings.IndexByte(line[i:], '`')
		if rel < 0 {
			out.WriteString(escapePlain(line[i:], i == 0))
			break
		}
		start := i + rel
		end := start
		for end < len(line) && line[end] == '`' {
			end++
		}
		fenceLen := end - start
		closePos := -1
		for j := end; j < len(line); {
			kRel := strings.IndexByte(line[j:], '`')
			if kRel < 0 {
				break
			}
			k := j + kRel
			m := k
			for m < len(line) && line[m] == '`' {
				m++
			}
			if m-k == fenceLen {
				closePos = k
				break
			}
			j = m
		}
		if closePos < 0 {
			out.WriteString(escapePlain(line[i:end], i == 0))
			i = end
			continue
		}
		if start > i {
			out.WriteString(escapePlain(line[i:start], i == 0))
		}
		out.WriteString(line[start : closePos+fenceLen])
		i = closePos + fenceLen
	}
	return out.String()
}

// hasLeadingTripleBackticks reports whether line starts with optional indentation followed by "```".
func hasLeadingTripleBackticks(line string) bool {
	i := 0
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	return strings.HasPrefix(line[i:], "```")
}

// escapePlain escapes inline Markdown, HTML characters, and @mentions in a
// non-code segment, plus leading block syntax when atStart is true.
func escapePlain(s string, atStart bool) string {
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '\\':
			if i+1 == len(s) || isASCIIPunct(s[i+1]) {
				b.WriteString(`\\`)
			} else {
				b.WriteByte('\\')
			}
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '@':
			if (i == 0 || !isASCIIAlnum(s[i-1])) && i+1 < len(s) && isASCIIAlnum(s[i+1]) {
				b.WriteString("&#64;")
			} else {
				b.WriteByte('@')
			}
		case '!':
			if i+1 < len(s) && s[i+1] == '[' {
				b.WriteString(`\!`)
			} else {
				b.WriteByte('!')
			}
		case ']':
			if i+1 < len(s) && (s[i+1] == '(' || s[i+1] == '[') {
				b.WriteString(`]\`)
			} else {
				b.WriteByte(']')
			}
		case '`':
			b.WriteString("\\`")
		default:
			b.WriteByte(c)
		}
	}
	out := b.String()
	if atStart {
		out = escapeLineStart(out)
	}
	return out
}

// escapeLineStart backslashes leading Markdown block markers (headings, fences,
// lists, thematic breaks, setext underlines, and reference links) after indentation.
func escapeLineStart(s string) string {
	indent := 0
	for indent < len(s) && (s[indent] == ' ' || s[indent] == '\t') {
		indent++
	}
	rest := s[indent:]
	if rest == "" {
		return s
	}
	insert := func(at int) string {
		return s[:indent+at] + `\` + s[indent+at:]
	}
	if rest[0] == '#' {
		n := 0
		for n < len(rest) && rest[n] == '#' && n < 6 {
			n++
		}
		if n == len(rest) || startsWithSpace(rest[n:]) {
			return insert(0)
		}
		return s
	}
	if strings.HasPrefix(rest, "~~~") || rest[0] == '[' {
		return insert(0)
	}
	if (rest[0] == '-' || rest[0] == '*' || rest[0] == '+') && startsWithSpace(rest[1:]) {
		return insert(0)
	}
	if rest[0] == '-' || rest[0] == '*' || rest[0] == '_' {
		ch := rest[0]
		count := 0
		thematic := true
		for i := 0; i < len(rest); i++ {
			if rest[i] == ch {
				count++
			} else if rest[i] != ' ' && rest[i] != '\t' {
				thematic = false
				break
			}
		}
		if thematic && (count >= 3 || ch == '-') {
			return insert(0)
		}
	}
	if rest[0] == '=' {
		if (len(rest) >= 2 && rest[1] == '=') || strings.Trim(rest[1:], " \t") == "" {
			return insert(0)
		}
		return s
	}
	if isASCIIDigit(rest[0]) {
		n := 0
		for n < len(rest) && isASCIIDigit(rest[n]) {
			n++
		}
		if n < len(rest) && (rest[n] == '.' || rest[n] == ')') && (n+1 == len(rest) || startsWithSpace(rest[n+1:])) {
			return insert(n)
		}
	}
	return s
}

// escapeTablePipes ensures every '|' in a GFM table cell is preceded by an odd
// number of backslashes so parsers cannot split the cell even on literal '\|'.
func escapeTablePipes(s string) string {
	if !strings.ContainsRune(s, '|') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 4)
	bs := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			bs++
			b.WriteByte('\\')
		case '|':
			if bs%2 == 0 {
				b.WriteString(`\|`)
			} else {
				b.WriteString(`\\|`)
			}
			bs = 0
		default:
			bs = 0
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// Cell escapes prose for a GFM table cell, including pipes inside inline code.
func Cell(text string) string {
	return escapeTablePipes(Text(text))
}

// Code wraps value in a Markdown inline code span using a safe backtick fence.
func Code(value string) string {
	value = strings.ReplaceAll(strings.ReplaceAll(value, "\r\n", " "), "\r", " ")
	value = strings.ReplaceAll(value, "\n", " ")
	maxRun, run := 0, 0
	for i := 0; i < len(value); i++ {
		if value[i] == '`' {
			run++
			if run > maxRun {
				maxRun = run
			}
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", maxRun+1)
	pad := ""
	if strings.HasPrefix(value, "`") || strings.HasSuffix(value, "`") {
		pad = " "
	}
	return fence + pad + value + pad + fence
}

// TableCode wraps value in an inline code span with GFM table pipes escaped.
func TableCode(value string) string {
	return Code(escapeTablePipes(value))
}
