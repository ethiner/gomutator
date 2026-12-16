package report

import (
	"go/token"
	"os"
	"unicode/utf16"
	"unicode/utf8"
)

// sources caches the source files that have been read.
type sources map[string][]byte

func (s sources) read(path string) ([]byte, error) {
	if b, ok := s[path]; ok {
		return b, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	s[path] = b
	return b, nil
}

// column returns the column of position p in UTF-16 units counted from the start of the line (from
// 1). p.Column counts bytes, so it is off when non-ASCII text such as Japanese comes earlier on the
// same line. If src does not match p (for example, because the file changed before it was read), it
// returns p.Column as is.
func column(src []byte, p token.Position) int {
	start := p.Offset - (p.Column - 1)
	if p.Column < 1 || start < 0 || p.Offset > len(src) {
		return p.Column
	}
	n := 0
	for b := src[start:p.Offset]; len(b) > 0; {
		// Count each byte of invalid UTF-8 as one U+FFFD (1 unit).
		r, size := utf8.DecodeRune(b)
		b = b[size:]
		n += utf16.RuneLen(r)
	}
	return n + 1
}
