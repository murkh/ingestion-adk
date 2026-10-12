package docingest

import (
	"archive/zip"
	"bytes"
	"fmt"
	"strings"
	"testing"
)

func TestSplit(t *testing.T) {
	var paras []string
	for i := range 40 {
		paras = append(paras, fmt.Sprintf("Paragraph %d %s", i, strings.Repeat("word ", 30+i)))
	}
	long := "Long" + strings.Repeat(" x", 1000) // one paragraph over chunkSize
	text := "Intro line.\n\n# First\n\n" + strings.Join(paras, "\n\n") + "\n\n## Second\n\n" + long
	chunks := Split(text)

	if chunks[0].Heading != "" || chunks[0].Text != "Intro line." {
		t.Fatalf("first chunk = %+v", chunks[0])
	}
	if last := chunks[len(chunks)-1]; last.Heading != "Second" {
		t.Errorf("last heading = %q", last.Heading)
	}
	all := ""
	for i, c := range chunks {
		all += c.Text + "\n"
		if len(c.Text) > chunkSize+chunkOverlap+2 {
			t.Errorf("chunk %d is %d bytes", i, len(c.Text))
		}
		if strings.HasPrefix(c.Text, "#") {
			t.Errorf("chunk %d contains a heading line", i)
		}
		if i > 0 && chunks[i-1].Heading == c.Heading && c.Heading != "" {
			if head := c.Text[:50]; !strings.Contains(chunks[i-1].Text, head) {
				t.Errorf("chunk %d does not start with the tail of chunk %d", i, i-1)
			}
		}
	}
	for i := range 40 {
		if !strings.Contains(all, fmt.Sprintf("Paragraph %d ", i)) {
			t.Errorf("paragraph %d lost", i)
		}
	}
	if n := strings.Count(all, " x"); n < 1000 {
		t.Errorf("long paragraph lost words: %d of 1000", n)
	}
}

func TestDocxText(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("word/document.xml")
	w.Write([]byte(`<?xml version="1.0"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>
<w:p><w:pPr><w:pStyle w:val="Heading2"/></w:pPr><w:r><w:t>Returns</w:t></w:r></w:p>
<w:p><w:r><w:t xml:space="preserve">Refunds take </w:t></w:r><w:r><w:t>5 days.</w:t><w:tab/><w:t>Note</w:t></w:r></w:p>
<w:p></w:p>
<w:p><w:r><w:t>Second</w:t><w:br/><w:t>line</w:t></w:r></w:p>
</w:body></w:document>`))
	zw.Close()
	got, err := Text("docx", buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if want := "## Returns\n\nRefunds take 5 days.\tNote\n\nSecond\nline\n\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
