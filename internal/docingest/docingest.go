// Package docingest turns unstructured documents (PDF, DOCX, HTML, TXT/MD, URLs) into doc_chunk embeddings.
package docingest

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	htmltomarkdown "github.com/JohannesKaufmann/html-to-markdown/v2"
	"github.com/ledongthuc/pdf"

	"ingestion-adk/internal/store"
)

// MaxBytes caps an uploaded or fetched document.
const MaxBytes = 50 << 20

const (
	chunkSize    = 1500 // target chunk length in bytes, before the overlap
	chunkOverlap = 200  // tail of the previous chunk repeated at the start of the next
)

// FormatOf maps a Content-Type, else the file extension of name, to pdf, docx, html or text; "" = unsupported.
func FormatOf(name, contentType string) string {
	if mt, _, err := mime.ParseMediaType(contentType); err == nil {
		switch mt {
		case "application/pdf":
			return "pdf"
		case "application/vnd.openxmlformats-officedocument.wordprocessingml.document":
			return "docx"
		case "text/html", "application/xhtml+xml":
			return "html"
		case "text/plain", "text/markdown":
			return "text"
		}
	}
	switch strings.ToLower(path.Ext(name)) {
	case ".pdf":
		return "pdf"
	case ".docx":
		return "docx"
	case ".html", ".htm":
		return "html"
	case ".txt", ".md":
		return "text"
	}
	return ""
}

// Fetch downloads url and detects its format from the response Content-Type (else the URL path).
func Fetch(ctx context.Context, url string) (format string, data []byte, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", nil, err
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	data, err = io.ReadAll(io.LimitReader(resp.Body, MaxBytes+1))
	if err != nil {
		return "", nil, err
	}
	if len(data) > MaxBytes {
		return "", nil, fmt.Errorf("%s is larger than %d MB", url, MaxBytes>>20)
	}
	ct := resp.Header.Get("Content-Type")
	if format = FormatOf(resp.Request.URL.Path, ct); format == "" {
		return "", nil, fmt.Errorf("unsupported content type %q", ct)
	}
	return format, data, nil
}

// Text extracts plain text (markdown headings where the format has them) from a document.
func Text(format string, data []byte) (string, error) {
	switch format {
	case "pdf":
		return pdfText(data)
	case "docx":
		return docxText(data)
	case "html":
		return htmltomarkdown.ConvertString(string(data))
	case "text":
		return string(data), nil
	}
	return "", errors.New("unsupported format: use PDF, DOCX, HTML, TXT or MD")
}

func pdfText(data []byte) (text string, err error) {
	defer func() { // the pdf package panics on some malformed files
		if r := recover(); r != nil {
			err = fmt.Errorf("read pdf: %v", r)
		}
	}()
	r, err := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", fmt.Errorf("read pdf: %w", err)
	}
	pages := make([]string, 0, r.NumPage())
	for i := 1; i <= r.NumPage(); i++ {
		pages = append(pages, pageText(r.Page(i)))
	}
	text = strings.Join(pages, "\n\n")
	if strings.TrimSpace(text) == "" {
		return "", errors.New("pdf has no extractable text (scanned? OCR is not supported)")
	}
	return text, nil
}

// pageText rebuilds words, lines and paragraphs from the page's positioned glyphs, in content-stream
// order. GetPlainText drops the word spaces that many PDFs express only as glyph gaps.
// ponytail: fixed gap thresholds (relative to font size); multi-column layouts follow stream order.
func pageText(p pdf.Page) string {
	var b strings.Builder
	var prev pdf.Text
	for i, t := range p.Content().Text {
		if i > 0 {
			size := max(math.Abs(t.FontSize), math.Abs(prev.FontSize), 1)
			switch dy := math.Abs(t.Y - prev.Y); {
			case dy > 1.8*size:
				b.WriteString("\n\n")
			case dy > 0.5*size:
				b.WriteString("\n")
			case t.X-(prev.X+prev.W) > 0.15*size && t.S != " " && prev.S != " ":
				b.WriteString(" ")
			}
		}
		b.WriteString(t.S)
		prev = t
	}
	return b.String()
}

// docxText collects w:t text with a blank line per paragraph; HeadingN paragraphs become markdown headings.
func docxText(data []byte) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", fmt.Errorf("read docx: %w", err)
	}
	f, err := zr.Open("word/document.xml")
	if err != nil {
		return "", fmt.Errorf("read docx: %w", err)
	}
	defer f.Close()
	var out, para strings.Builder
	prefix, inText := "", false
	dec := xml.NewDecoder(f)
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return out.String(), nil
		}
		if err != nil {
			return "", fmt.Errorf("read docx: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "t":
				inText = true
			case "tab":
				para.WriteString("\t")
			case "br", "cr":
				para.WriteString("\n")
			case "pStyle":
				for _, a := range t.Attr {
					if n, err := strconv.Atoi(strings.TrimPrefix(a.Value, "Heading")); a.Name.Local == "val" &&
						strings.HasPrefix(a.Value, "Heading") && err == nil && n >= 1 && n <= 6 {
						prefix = strings.Repeat("#", n) + " "
					}
				}
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "t":
				inText = false
			case "p":
				if s := strings.TrimSpace(para.String()); s != "" {
					out.WriteString(prefix + s + "\n\n")
				}
				para.Reset()
				prefix = ""
			}
		case xml.CharData:
			if inText {
				para.Write(t)
			}
		}
	}
}

type Chunk struct {
	Heading string // nearest markdown heading above the chunk; "" before the first
	Text    string
}

var (
	headingLine = regexp.MustCompile(`^#{1,6}\s+(.+)`)
	blankLines  = regexp.MustCompile(`\n\s*\n`)
)

// Split splits text into sections at markdown headings, then packs each section's paragraphs into
// chunks of about chunkSize bytes, each starting with about chunkOverlap bytes of the previous one.
// ponytail: a "# " line inside a fenced code block counts as a heading.
func Split(text string) []Chunk {
	var out []Chunk
	heading, section := "", []string{}
	flush := func() {
		out = append(out, packSection(heading, strings.Join(section, "\n"))...)
		section = nil
	}
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if m := headingLine.FindStringSubmatch(line); m != nil {
			flush()
			heading = strings.TrimSpace(m[1])
			continue
		}
		section = append(section, line)
	}
	flush()
	return out
}

func packSection(heading, section string) []Chunk {
	var out []Chunk
	cur := ""
	for _, para := range blankLines.Split(section, -1) {
		for _, p := range splitLong(strings.TrimSpace(para)) {
			if p == "" {
				continue
			}
			if cur != "" && len(cur)+2+len(p) > chunkSize {
				out = append(out, Chunk{heading, cur})
				cur = tail(cur, chunkOverlap)
			}
			if cur != "" {
				cur += "\n\n"
			}
			cur += p
		}
	}
	if cur != "" {
		out = append(out, Chunk{heading, cur})
	}
	return out
}

// splitLong cuts p into pieces of at most chunkSize bytes, at whitespace where possible.
func splitLong(p string) []string {
	var out []string
	for len(p) > chunkSize {
		i := strings.LastIndexAny(p[:chunkSize], " \t\n")
		if i <= 0 {
			for i = chunkSize; !utf8.RuneStart(p[i]); i-- {
			}
		}
		out = append(out, strings.TrimSpace(p[:i]))
		p = strings.TrimSpace(p[i:])
	}
	return append(out, p)
}

// tail returns about the last n bytes of s, starting after a whitespace so no word is cut.
func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	t := s[len(s)-n:]
	if i := strings.IndexAny(t, " \t\n"); i >= 0 {
		return strings.TrimSpace(t[i:])
	}
	for len(t) > 0 && !utf8.RuneStart(t[0]) {
		t = t[1:]
	}
	return t
}

// Ingest extracts, chunks and embeds a document, replacing the doc_chunk records of source.
func Ingest(ctx context.Context, st *store.Store, source, format string, data []byte) (int, error) {
	text, err := Text(format, data)
	if err != nil {
		return 0, err
	}
	// Postgres text rejects NUL and invalid UTF-8.
	chunks := Split(strings.ToValidUTF8(strings.ReplaceAll(text, "\x00", ""), ""))
	if len(chunks) == 0 {
		return 0, errors.New("document has no text")
	}
	recs := make([]store.Record, len(chunks))
	for i, c := range chunks {
		recs[i] = store.Record{Kind: "doc_chunk", Content: c.Text, Metadata: map[string]any{"heading": c.Heading, "chunk": i}}
	}
	return len(recs), st.ReplaceSource(ctx, source, []string{"doc_chunk"}, recs)
}
