package fasthttp

import (
	"bytes"
	"strconv"
	"testing"
)

func BenchmarkArgsParse(b *testing.B) {
	s := []byte("foo=bar&baz=qqq&aaaaa=bbbb")
	b.RunParallel(func(pb *testing.PB) {
		var a Args
		for pb.Next() {
			a.ParseBytes(s)
		}
	})
}

func BenchmarkArgsParseQuery(b *testing.B) {
	s := []byte("page=2&limit=50&sort=name&order=desc&filter=active&fields=id,name,email")
	b.RunParallel(func(pb *testing.PB) {
		var a Args
		for pb.Next() {
			a.ParseBytes(s)
		}
	})
}

func BenchmarkArgsParseEncoded(b *testing.B) {
	s := []byte("q=hello+world&redirect=https%3A%2F%2Fexample.com%2Fpath&lang=en-US")
	b.RunParallel(func(pb *testing.PB) {
		var a Args
		for pb.Next() {
			a.ParseBytes(s)
		}
	})
}

// Space-separated query terms exercise short literal runs between escapes.
func BenchmarkArgShortWords(b *testing.B) {
	for n := 1; n <= 16; n++ {
		word := "abcdefghijklmnop"[:n]
		src := bytes.Repeat([]byte(word+"%20"), 16)
		b.Run("AppendUnquotedArg/bytes="+strconv.Itoa(n), func(b *testing.B) {
			dst := make([]byte, 0, len(src))
			b.ReportAllocs()
			for b.Loop() {
				dst = AppendUnquotedArg(dst[:0], src)
			}
		})
		b.Run("ParseBytes/bytes="+strconv.Itoa(n), func(b *testing.B) {
			query := append([]byte("q="), src...)
			var a Args
			a.ParseBytes(query)
			b.ReportAllocs()
			for b.Loop() {
				a.ParseBytes(query)
			}
		})
	}
}

func BenchmarkArgsPeek(b *testing.B) {
	value := []byte("foobarbaz1234")
	key := "foobarbaz"
	b.RunParallel(func(pb *testing.PB) {
		var a Args
		a.SetBytesV(key, value)
		for pb.Next() {
			if !bytes.Equal(a.Peek(key), value) {
				b.Fatalf("unexpected arg value %q. Expecting %q", a.Peek(key), value)
			}
		}
	})
}

func BenchmarkArgsSort(b *testing.B) {
	for _, tc := range []struct {
		name  string
		query string
	}{
		{"short", "page=2&limit=50&filter=active"},
		{"filters", "page=2&limit=50&sort=name&order=desc&tag=go&tag=api&fields=id,name,email"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			var input, a Args
			input.Parse(tc.query)
			input.CopyTo(&a)
			b.ReportAllocs()
			for b.Loop() {
				input.CopyTo(&a)
				a.Sort(bytes.Compare)
			}
		})
	}
}
