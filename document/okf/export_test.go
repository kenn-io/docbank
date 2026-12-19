package okf

import (
	"bytes"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/bundle"
)

func TestRenderOKFGoldenAndLimits(t *testing.T) {
	body := []byte("# Quarterly statement\n\nRevenue was 120 units.\n")
	h := Header{Title: "Quarterly statement", Resource: "https://archive.example.invalid/api/v1/versions/22222222-2222-4222-8222-222222222222/content", SourceTitle: "Quarterly statement"}
	got, err := Render(h, body)
	if err != nil {
		t.Fatal(err)
	}
	want := "---\ntype: \"Reference\"\ntitle: \"Quarterly statement\"\ndescription: \"Revenue was 120 units.\"\nsources:\n  - id: \"original\"\n    resource: \"https://archive.example.invalid/api/v1/versions/22222222-2222-4222-8222-222222222222/content\"\n    title: \"Quarterly statement\"\n---\n" + string(body)
	if string(got) != want {
		t.Fatalf("got %q", got)
	}
	h.Tags = make([]string, 257)
	if _, err := Render(h, body); err == nil {
		t.Fatal("accepted too many tags")
	}
	h.Tags = []string{strings.Repeat("x", 16<<10)}
	if _, err := Render(h, nil); err != nil {
		t.Fatal(err)
	}
	h.Tags[0] += "x"
	if _, err := Render(h, nil); err == nil || !strings.Contains(err.Error(), "tag names") {
		t.Fatalf("error = %v", err)
	}
	h.Tags = nil
	h.Generated = &bundle.OKFGenerated{By: "producer/version", At: "2026-01-01T00:00:00Z"}
	empty, err := Render(h, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasSuffix(empty, []byte("---\n")) || !bytes.Contains(empty, []byte(`by: "producer/version"`)) {
		t.Fatalf("missing generated actor or nonempty body: %s", empty)
	}
}

func TestDescriptionScanBound(t *testing.T) {
	late := []byte(strings.Repeat("![image](https://example.invalid/i)\n\n", 2000) + "Late prose.\n")
	if len(late) <= descriptionScanBytes {
		t.Fatal("fixture must exceed scan bound")
	}
	if got := Description(late); got != "" {
		t.Fatalf("description beyond scan bound = %q", got)
	}
	partial := []byte("![image](https://example.invalid/i)\n\n" + strings.Repeat("x", descriptionScanBytes))
	if got := Description(partial); got != "" {
		t.Fatalf("partial paragraph included = %q", got)
	}
	straddled := []byte("First paragraph.\n\n" + strings.Repeat("x", descriptionScanBytes))
	if got := Description(straddled); got != "First paragraph." {
		t.Fatalf("description before block boundary = %q", got)
	}
	multi := []byte(strings.Repeat("界", descriptionScanBytes/3+2))
	if got := Description(multi); got != strings.Repeat("界", 280) {
		t.Fatalf("multibyte description = %q", got)
	}
	rendered, err := Render(Header{Title: "Synthetic", Resource: "https://example.invalid"}, late)
	if err != nil {
		t.Fatal(err)
	}
	end := bytes.Index(rendered[4:], []byte("\n---\n"))
	if end < 0 || !bytes.Equal(rendered[end+9:], late) {
		t.Fatal("render changed body beyond scan bound")
	}
}

func TestRenderYAMLScalarRoundTrip(t *testing.T) {
	value := "<tag>& punctuation\x00\x01\n\t\\\" 世界"
	body := []byte("# Synthetic\r\n\r\nExact body.\n")
	got, err := Render(Header{Title: value, Resource: "https://example.invalid/?a=1&b=2", SourceTitle: value, Tags: []string{value}}, body)
	if err != nil {
		t.Fatal(err)
	}
	end := bytes.Index(got[4:], []byte("\n---\n"))
	if end < 0 || !bytes.Equal(got[end+9:], body) {
		t.Fatal("body changed")
	}
	var parsed struct {
		Title   string   `yaml:"title"`
		Tags    []string `yaml:"tags"`
		Sources []struct {
			Title    string `yaml:"title"`
			Resource string `yaml:"resource"`
		} `yaml:"sources"`
	}
	if err := yaml.Unmarshal(got[4:end+4], &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Title != value || len(parsed.Tags) != 1 || parsed.Tags[0] != value || len(parsed.Sources) != 1 || parsed.Sources[0].Title != value || parsed.Sources[0].Resource != "https://example.invalid/?a=1&b=2" {
		t.Fatalf("YAML round trip = %+v", parsed)
	}
	if !strings.Contains(string(got), `<tag>& punctuation`) || !strings.Contains(string(got), `?a=1&b=2`) {
		t.Fatalf("markup escaped in header: %s", got[:end+9])
	}
}

func TestDescriptionNestedProse(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{"````\n```\nsecret code\n````\n\nActual **prose** with [link](https://example.invalid) &amp; escape\\.\n", "Actual prose with link & escape."},
		{"    indented code\n\nOrdinary text\n", "Ordinary text"},
		{"````\n```\ncode\n````\n", ""},
		{"<div>\nnot prose\n</div>\n\nReal   paragraph\ncontinues here.\n", "Real paragraph continues here."},
		{"\u200b\u200d\n\nVisible prose.\n", "Visible prose."},
		{"Family 👩‍👩‍👦 text.\n", "Family 👩‍👩‍👦 text."},
		{"![alt](https://example.invalid/image)\n\n`code`\n", ""},
		{"- Invoice subtotal: 12 units.\n- Tax: 2 units.\n", "Invoice subtotal: 12 units."},
		{"> Meaningful blockquote prose.\n", "Meaningful blockquote prose."},
		{"1. Ordered prose.\n2. More.\n", "Ordered prose."},
		{"> > Nested quote.\n", "Nested quote."},
		{"# Heading only\n", ""},
		{"```\ncode only\n```\n", ""},
		{strings.Repeat("a", 300) + " <b>html</b>\n\nNext prose.\n", "Next prose."},
		{"| Revenue | Tax |\n| --- | --- |\n| 12 | 2 |\n", ""},
		{"| Revenue | Tax |\n| --- | --- |\n| 12 | 2 |\n\nActual prose.\n", "Actual prose."},
		{"> - `code`\n> - Nested prose.\n", "Nested prose."},
		{"# Heading\n\n```\nignore code\n```\n\n<div>ignore html</div>\n\n- ![image](https://example.invalid/i)\n- Usable prose.\n", "Usable prose."},
	} {
		if got := Description([]byte(tc.body)); got != tc.want {
			t.Errorf("body %q got %q want %q", tc.body, got, tc.want)
		}
	}
}

func TestRenderDescriptionFromXHTML(t *testing.T) {
	for _, tc := range []struct{ name, content, markdown, want string }{
		{"inline negation", "<p>Payment is <code>not</code> approved.</p><p>Decision remains pending.</p>", "Payment is `not` approved", "Decision remains pending."},
		{"inline only", "<p>Payment is <code>not</code> approved.</p>", "Payment is `not` approved", ""},
		{"table first", "<table><tr><th>Status</th><th>Amount</th></tr><tr><td>Pending</td><td>20</td></tr></table><p>Decision remains pending.</p>", "| Status | Amount |", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := document.RenditionMarkdownFromXHTML([]byte(`<html xmlns="http://www.w3.org/1999/xhtml"><body>`+tc.content+`</body></html>`), 10000)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(body, tc.markdown) {
				t.Fatalf("producer body = %q, missing %q", body, tc.markdown)
			}
			rendered, err := Render(Header{Title: "Synthetic", Resource: "https://example.invalid"}, []byte(body))
			if err != nil {
				t.Fatal(err)
			}
			end := bytes.Index(rendered[4:], []byte("\n---\n"))
			if end < 0 {
				t.Fatal("missing closing delimiter")
			}
			end += 4
			if !bytes.Equal(rendered[end+5:], []byte(body)) {
				t.Fatal("retained body changed")
			}
			var header struct {
				Description string `yaml:"description"`
			}
			if err := yaml.Unmarshal(rendered[4:end], &header); err != nil {
				t.Fatal(err)
			}
			if header.Description != tc.want {
				t.Errorf("description = %q, want %q; body = %q", header.Description, tc.want, body)
			}
		})
	}
}
