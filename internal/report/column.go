package report

import (
	"go/token"
	"os"
	"unicode/utf16"
	"unicode/utf8"
)

// sources は、読んだソースをファイルごとに覚えておきます。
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

// column は位置 p の列を、行の先頭から数えた UTF-16 の単位(1 から)で返します。
// p.Column はバイト単位なので、同じ行の手前に日本語などがあるとずれます。
// src が p と合わない(読む前にファイルが変わったなど)ときは、p.Column をそのまま返します。
func column(src []byte, p token.Position) int {
	start := p.Offset - (p.Column - 1)
	if p.Column < 1 || start < 0 || p.Offset > len(src) {
		return p.Column
	}
	n := 0
	for b := src[start:p.Offset]; len(b) > 0; {
		// 不正な UTF-8 は、1 バイトずつ U+FFFD(1 単位)として数える。
		r, size := utf8.DecodeRune(b)
		b = b[size:]
		n += utf16.RuneLen(r)
	}
	return n + 1
}
