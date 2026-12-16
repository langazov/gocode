package builtins

import (
	"context"
	"html"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// stripHTMLReference is the implementation stripHTML replaced, kept verbatim
// as the oracle: the rewrite was for speed and must not change a single byte
// of what the model is shown.
func stripHTMLReference(input string) string {
	var out strings.Builder
	inTag := false
	skipUntil := ""
	i := 0
	for i < len(input) {
		if skipUntil != "" {
			idx := strings.Index(strings.ToLower(input[i:]), skipUntil)
			if idx == -1 {
				break
			}
			i += idx + len(skipUntil)
			skipUntil = ""
			continue
		}
		c := input[i]
		if c == '<' {
			lower := strings.ToLower(input[i:])
			if strings.HasPrefix(lower, "<script") {
				skipUntil = "</script>"
				inTag = false
				i++
				continue
			}
			if strings.HasPrefix(lower, "<style") {
				skipUntil = "</style>"
				inTag = false
				i++
				continue
			}
			inTag = true
			i++
			continue
		}
		if c == '>' && inTag {
			inTag = false
			i++
			continue
		}
		if !inTag {
			out.WriteByte(c)
		}
		i++
	}
	return collapseWhitespace(html.UnescapeString(out.String()))
}

func TestStripHTMLOutputIsUnchanged(t *testing.T) {
	cases := []struct{ name, input, want string }{
		{"plain text", "no tags at all", "no tags at all"},
		{"paragraphs", "<p>one</p>\n<p>two</p>", "one\ntwo"},
		{"entities", "<p>a &amp; b &lt;c&gt;</p>", "a & b <c>"},
		{"script body dropped", "before<script>var a = '<p>';</script>after", "beforeafter"},
		{"style body dropped", "a<style type=\"text/css\">p > b { }</style>b", "ab"},
		{"mixed case elements", "a<SCRIPT>x()</ScRiPt>b<STYLE>y</style>c", "abc"},
		{"script never closed", "kept<script>lost forever", "kept"},
		{"style never closed", "kept<style>lost <p>forever</p>", "kept"},
		{"closing tag of the other kind", "a<script>x</style>y</script>b", "ab"},
		{"script-like prefix", "a<scripture>b</scripture>c</script>d", "ad"},
		{"stray greater-than", "1 > 0 <b>and</b> 2 > 1", "1 > 0 and 2 > 1"},
		{"unterminated tag", "text <a href=\"x\" and nothing else", "text"},
		{"lone less-than at end", "trailing <", "trailing"},
		{"whitespace collapsed", "  <div>\n\n  x  \n</div>\n\n  y  ", "x\ny"},
		{"non-ASCII text", "<p>héllo wörld — ok</p><script>é</script>!", "héllo wörld — ok!"},
		{"empty", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := stripHTML(tc.input); got != tc.want {
				t.Errorf("stripHTML(%q) = %q, want %q", tc.input, got, tc.want)
			}
			if got, ref := stripHTML(tc.input), stripHTMLReference(tc.input); got != ref {
				t.Errorf("stripHTML(%q) = %q, the previous implementation gave %q", tc.input, got, ref)
			}
		})
	}
}

// A page of a couple of megabytes with tens of thousands of tags is ordinary
// (any long documentation page or rendered table). The previous version
// lowercased the remaining document at every '<', which on this input is
// roughly 100 GB of copying; the bound here is three orders of magnitude
// looser than the linear version needs, so only a return of the quadratic
// behaviour can trip it.
func TestStripHTMLIsLinearOnATagDenseDocument(t *testing.T) {
	var page strings.Builder
	row := "<tr><td class=\"c\">cell</td><TD>other &amp; more</TD></tr>\n" +
		"<script>var s = '<b>';</script><style>td > a { }</style>\n"
	for page.Len() < 2<<20 {
		page.WriteString(row)
	}
	input := page.String()

	start := time.Now()
	got := stripHTML(input)
	elapsed := time.Since(start)

	if elapsed > time.Second {
		t.Fatalf("stripHTML took %s on a %d byte document", elapsed, len(input))
	}
	rows := strings.Count(input, "<tr>")
	if count := strings.Count(got, "cellother & more"); count != rows {
		t.Fatalf("converted %d of %d rows", count, rows)
	}
	if strings.Contains(got, "var s") || strings.Contains(got, "td > a") {
		t.Fatal("script or style bodies leaked into the output")
	}
}

// A body cut at the cap has to say so: a page that silently stops mid-way
// reads to the model as the complete document.
func TestWebFetchReportsATruncatedBody(t *testing.T) {
	var size atomic.Int64
	size.Store(maxWebFetchBytes)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		chunk := []byte(strings.Repeat("x", 64<<10))
		total := int(size.Load())
		for sent := 0; sent < total; sent += len(chunk) {
			w.Write(chunk[:min(len(chunk), total-sent)])
		}
	}))
	defer srv.Close()
	fetch := NewWebFetchTool()

	out, err := fetch.Execute(context.Background(), map[string]any{"url": srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != maxWebFetchBytes {
		t.Fatalf("a body exactly at the cap was altered: %d bytes", len(out))
	}

	size.Store(maxWebFetchBytes + 1)
	for _, format := range []string{"markdown", "html"} {
		out, err = fetch.Execute(context.Background(), map[string]any{"url": srv.URL, "format": format})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(out, webFetchTruncationNote) {
			t.Errorf("format %s: a body past the cap carries no truncation note (tail %q)", format, out[len(out)-40:])
		}
		if len(out) != maxWebFetchBytes+len(webFetchTruncationNote) {
			t.Errorf("format %s: got %d bytes, want the cap plus the note", format, len(out))
		}
	}
}
