package search

import (
	"slices"
	"strings"
	"unicode"
)

// Tokens splits s into lower-cased words: maximal runs of letters and
// digits. Engines without their own analyzer use it so they agree on what a
// word is.
func Tokens(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	})
}

// Highlight returns text with every word that equals one of terms
// (case-insensitively) wrapped in pre and post. It returns "" when no word
// matched. terms are lower-case words, as Tokens returns them.
func Highlight(text string, terms []string, pre, post string) string {
	if len(terms) == 0 {
		return ""
	}
	want := make(map[string]struct{}, len(terms))
	for _, t := range terms {
		want[t] = struct{}{}
	}
	var (
		b       strings.Builder
		word    []rune
		matched bool
	)
	flush := func() {
		if len(word) == 0 {
			return
		}
		w := string(word)
		if _, ok := want[strings.ToLower(w)]; ok {
			matched = true
			b.WriteString(pre + w + post)
		} else {
			b.WriteString(w)
		}
		word = word[:0]
	}
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			word = append(word, r)
			continue
		}
		flush()
		b.WriteRune(r)
	}
	flush()
	if !matched {
		return ""
	}
	return b.String()
}

// SearchableStrings returns the text an engine without field-level indexing
// should search for d: Text plus the string values of Fields, with slice
// elements included, in sorted field order.
func (d Document) SearchableStrings() []string {
	out := []string{d.Text}
	out = append(out, d.FieldStrings()...)
	return out
}

// FieldStrings returns the string values of d.Fields (and string elements of
// slice values), in sorted field order.
func (d Document) FieldStrings() []string {
	keys := make([]string, 0, len(d.Fields))
	for k := range d.Fields {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var out []string
	for _, k := range keys {
		switch v := d.Fields[k].(type) {
		case string:
			out = append(out, v)
		case []string:
			out = append(out, v...)
		case []any:
			for _, e := range v {
				if s, ok := e.(string); ok {
					out = append(out, s)
				}
			}
		}
	}
	return out
}
