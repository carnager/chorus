package main

import (
	"fmt"
	"html"
	"sort"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// Signal text formatting uses UTF-16 BodyRange spans:
//   bold, italic, strikethrough, monospace, spoiler, and @mentions (\uFFFC).
// In the composer, users can type Markdown-like syntax:
//   **bold**, *italic* / _italic_, ~~strike~~, `code`, ||spoiler||
// which is parsed into plain text + Signal UTF-16 BodyRange spans on send.

const mentionPlaceholder = "\uFFFC"

// utf16ByteOffsets builds a slice mapping each UTF-16 code unit index [0..lenUTF16]
// to its byte offset in s. For a surrogate pair (2 UTF-16 code units), index i
// points to the rune start and index i+1 also resolves safely to the rune start
// (or end for range endings) so malformed offsets never split a UTF-8 rune.
func utf16ByteOffsets(s string) (starts []int, ends []int) {
	// Preallocate conservatively
	starts = make([]int, 0, len(s)+1)
	ends = make([]int, 0, len(s)+1)
	for i, r := range s {
		n := len(utf16.Encode([]rune{r}))
		runeLen := utf8.RuneLen(r)
		for k := 0; k < n; k++ {
			starts = append(starts, i)
			ends = append(ends, i+runeLen)
		}
	}
	starts = append(starts, len(s))
	ends = append(ends, len(s))
	return starts, ends
}

// utf16Len returns the length of s in UTF-16 code units.
func utf16Len(s string) uint32 {
	var n uint32
	for _, r := range s {
		if r > 0xFFFF {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// utf16RangeToBytes converts a Signal (start, length) UTF-16 span into safe
// UTF-8 byte offsets [bStart, bEnd] within s.
func utf16RangeToBytes(s string, start, length uint32, starts, ends []int) (int, int, bool) {
	maxU16 := len(starts) - 1
	if length == 0 || int(start) >= maxU16 {
		return 0, 0, false
	}
	endU16 := int(start) + int(length)
	if endU16 > maxU16 {
		endU16 = maxU16
	}
	bStart := starts[start]
	bEnd := ends[endU16-1]
	if bEnd <= bStart {
		return 0, 0, false
	}
	return bStart, bEnd, true
}

// parseComposerMarkup parses user-typed markdown (**bold**, *italic*, _italic_,
// ~~strike~~, `monospace`, ||spoiler||) into plain text + Signal UTF-16 BodyRange spans.
func parseComposerMarkup(input string) (string, []BodyRangeMeta) {
	if input == "" {
		return "", nil
	}
	var out strings.Builder
	var ranges []BodyRangeMeta
	var u16Pos uint32

	type delim struct {
		token string
		style string
	}
	// Longer tokens checked first so ** matches before *
	delims := []delim{
		{"||", "spoiler"},
		{"**", "bold"},
		{"~~", "strikethrough"},
		{"`", "monospace"},
		{"*", "italic"},
		{"_", "italic"},
	}

	writeText := func(s string) {
		out.WriteString(s)
		u16Pos += utf16Len(s)
	}

	i := 0
	for i < len(input) {
		matched := false
		for _, d := range delims {
			if !strings.HasPrefix(input[i:], d.token) {
				continue
			}
			// Check word boundary before delimiter (except backtick/spoiler)
			if d.token == "_" || d.token == "*" {
				if i > 0 {
					prev, _ := utf8.DecodeLastRuneInString(input[:i])
					if isWordChar(prev) {
						continue
					}
				}
			}
			afterOpen := i + len(d.token)
			if afterOpen >= len(input) {
				continue
			}
			// Opening delimiter cannot be followed by whitespace (for non-code)
			if d.style != "monospace" && (input[afterOpen] == ' ' || input[afterOpen] == '\t' || input[afterOpen] == '\n') {
				continue
			}
			// Find closing delimiter on same paragraph/line (no newline inside inline spans)
			closeIdx := -1
			searchFrom := afterOpen
			for searchFrom < len(input) {
				rel := strings.Index(input[searchFrom:], d.token)
				if rel < 0 {
					break
				}
				cand := searchFrom + rel
				// Disallow newline inside inline spans
				if strings.ContainsRune(input[afterOpen:cand], '\n') {
					break
				}
				if cand == afterOpen {
					searchFrom = cand + len(d.token)
					continue
				}
				// Closing delimiter cannot be preceded by whitespace (for non-code)
				if d.style != "monospace" && (input[cand-1] == ' ' || input[cand-1] == '\t') {
					searchFrom = cand + 1
					continue
				}
				// If a doubled marker like "**" closes a run of 3+ chars (e.g. "**bold *ital***"),
				// align to the end of the run so the inner single marker stays inside.
				if len(d.token) == 2 && d.token[0] == d.token[1] {
					for cand+2 < len(input) && input[cand+2] == d.token[0] {
						cand++
					}
				}
				// For single * or _, ensure it's not part of ** / __ and not followed by word char
				if d.token == "*" || d.token == "_" {
					afterClose := cand + len(d.token)
					if afterClose < len(input) {
						next, _ := utf8.DecodeRuneInString(input[afterClose:])
						if isWordChar(next) || next == rune(d.token[0]) {
							searchFrom = cand + 1
							continue
						}
					}
				}
				closeIdx = cand
				break
			}
			if closeIdx < 0 {
				continue
			}

			inner := input[afterOpen:closeIdx]
			startU16 := u16Pos
			if d.style == "monospace" {
				// Nothing inside inline code is further parsed
				writeText(inner)
			} else {
				// Recursively parse nested formatting inside inner
				subPlain, subRanges := parseComposerMarkup(inner)
				writeText(subPlain)
				for _, sr := range subRanges {
					sr.Start += startU16
					ranges = append(ranges, sr)
				}
			}
			spanLen := u16Pos - startU16
			if spanLen > 0 {
				ranges = append(ranges, BodyRangeMeta{
					Start:  startU16,
					Length: spanLen,
					Style:  d.style,
				})
			}
			i = closeIdx + len(d.token)
			matched = true
			break
		}
		if !matched {
			r, size := utf8.DecodeRuneInString(input[i:])
			out.WriteRune(r)
			if r > 0xFFFF {
				u16Pos += 2
			} else {
				u16Pos++
			}
			i += size
		}
	}

	sort.SliceStable(ranges, func(a, b int) bool {
		if ranges[a].Start != ranges[b].Start {
			return ranges[a].Start < ranges[b].Start
		}
		return ranges[a].Length > ranges[b].Length
	})
	return out.String(), ranges
}

func isWordChar(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

// stripMarkup removes composer markdown markers and replaces mention placeholders
// for plain-text previews and search.
func stripSignalMarkup(s string) string {
	s = strings.ReplaceAll(s, mentionPlaceholder, "@")
	plain, _ := parseComposerMarkup(s)
	return plain
}

// renderSignalMarkup renders Signal text with UTF-16 BodyRange spans (bold,
// italic, strikethrough, monospace, spoiler, mentions) and URL linkification
// into Qt rich text.
func renderSignalMarkup(
	text string,
	ranges []BodyRangeMeta,
	st markupStyle,
	mentionName func(aci string) string,
	msgID string,
	revealed map[string]bool,
) string {
	if text == "" {
		return ""
	}
	mono := `font-family:'JetBrains Mono','Fira Code','DejaVu Sans Mono',monospace;`
	if st.spoilerBg == "" {
		st.spoilerBg = st.codeBg
	}

	starts, ends := utf16ByteOffsets(text)

	type byteRange struct {
		start, end int
		style      string
		mentionACI string
		spoilerKey string
	}

	var spans []byteRange
	spoilerIdx := 0
	for _, r := range ranges {
		bStart, bEnd, ok := utf16RangeToBytes(text, r.Start, r.Length, starts, ends)
		if !ok {
			continue
		}
		br := byteRange{start: bStart, end: bEnd, style: r.Style, mentionACI: r.MentionACI}
		if r.Style == "spoiler" {
			br.spoilerKey = fmt.Sprintf("%s:%d", msgID, spoilerIdx)
			spoilerIdx++
		}
		spans = append(spans, br)
	}

	// Collect all split boundaries: 0, len(text), plus every span start/end.
	cutSet := map[int]bool{0: true, len(text): true}
	for _, sp := range spans {
		cutSet[sp.start] = true
		cutSet[sp.end] = true
	}
	cuts := make([]int, 0, len(cutSet))
	for c := range cutSet {
		cuts = append(cuts, c)
	}
	sort.Ints(cuts)

	var out strings.Builder
	for i := 0; i < len(cuts)-1; i++ {
		segStart, segEnd := cuts[i], cuts[i+1]
		if segStart >= segEnd {
			continue
		}
		seg := text[segStart:segEnd]

		var bold, italic, strike, code bool
		var mentionACI, spoilerKey string
		for _, sp := range spans {
			if sp.start <= segStart && sp.end >= segEnd {
				if sp.mentionACI != "" {
					mentionACI = sp.mentionACI
				}
				switch sp.style {
				case "bold":
					bold = true
				case "italic":
					italic = true
				case "strikethrough":
					strike = true
				case "monospace":
					code = true
				case "spoiler":
					spoilerKey = sp.spoilerKey
				}
			}
		}

		// Mention replacement (Signal places \uFFFC in the text at mention ranges)
		if mentionACI != "" && (seg == mentionPlaceholder || strings.Contains(seg, mentionPlaceholder)) {
			name := ""
			if mentionName != nil {
				name = mentionName(mentionACI)
			}
			if name == "" {
				name = "user"
			}
			rendered := `<b style="color:` + st.mention + `">@` + html.EscapeString(name) + `</b>`
			seg = strings.ReplaceAll(seg, mentionPlaceholder, "\x01MENTION\x01")
			escaped := html.EscapeString(seg)
			escaped = strings.ReplaceAll(escaped, "\x01MENTION\x01", rendered)
			escaped = strings.ReplaceAll(escaped, "\n", "<br>")
			out.WriteString(wrapStyles(escaped, bold, italic, strike, code, spoilerKey, revealed, st, mono))
			continue
		}

		// Linkify URLs outside monospace and hidden spoilers
		var piece string
		isHiddenSpoiler := spoilerKey != "" && !revealed[spoilerKey]
		if code || isHiddenSpoiler {
			piece = strings.ReplaceAll(html.EscapeString(seg), "\n", "<br>")
		} else {
			piece = linkifyEscaped(seg)
		}
		out.WriteString(wrapStyles(piece, bold, italic, strike, code, spoilerKey, revealed, st, mono))
	}
	return out.String()
}

func linkifyEscaped(seg string) string {
	var slots []string
	slot := func(h string) string {
		slots = append(slots, h)
		return fmt.Sprintf("\x00%d\x00", len(slots)-1)
	}
	s := html.EscapeString(seg)
	s = urlRe.ReplaceAllStringFunc(s, func(u string) string {
		return slot(`<a href="` + u + `">` + u + `</a>`)
	})
	s = strings.ReplaceAll(s, "\n", "<br>")
	for i := 0; i < 2 && strings.Contains(s, "\x00"); i++ {
		s = placeRe.ReplaceAllStringFunc(s, func(m string) string {
			var n int
			fmt.Sscan(placeRe.FindStringSubmatch(m)[1], &n)
			return slots[n]
		})
	}
	return s
}

func wrapStyles(h string, bold, italic, strike, code bool, spoilerKey string, revealed map[string]bool, st markupStyle, mono string) string {
	if code {
		h = `<span style="` + mono + ` background-color:` + st.codeBg + `; font-size:13px">&nbsp;` + h + `&nbsp;</span>`
	}
	if bold {
		h = "<b>" + h + "</b>"
	}
	if italic {
		h = "<i>" + h + "</i>"
	}
	if strike {
		h = "<s>" + h + "</s>"
	}
	if spoilerKey != "" {
		if revealed != nil && revealed[spoilerKey] {
			h = `<a href="spoiler:` + html.EscapeString(spoilerKey) + `" style="background-color:` + st.codeBg + `; text-decoration:none; color:inherit">` + h + `</a>`
		} else {
			h = `<a href="spoiler:` + html.EscapeString(spoilerKey) + `" style="background-color:` + st.spoilerBg + `; color:` + st.spoilerBg + `; text-decoration:none">` + h + `</a>`
		}
	}
	return h
}
