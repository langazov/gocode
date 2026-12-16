package builtins

import (
	"context"
	"fmt"
	"html"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	maxWebFetchBytes    = 5 * 1024 * 1024
	defaultWebFetchSecs = 30
	maxWebFetchTimeout  = 120
	webFetchUserAgent   = "gocode-go/1.0"

	webFetchTruncationNote = "\n\n[Response truncated: the body exceeded 5 MB and only the first 5 MB was read.]"
)

type WebFetchTool struct {
	client *http.Client
}

func NewWebFetchTool() *WebFetchTool {
	return &WebFetchTool{client: &http.Client{Timeout: time.Duration(maxWebFetchTimeout) * time.Second}}
}

func (t *WebFetchTool) Name() string { return "webfetch" }

func (t *WebFetchTool) Description() string {
	return "Fetch content from an HTTP or HTTPS URL and return it as text, markdown, or HTML. Markdown is the default. This tool is read-only."
}

func (t *WebFetchTool) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"url": map[string]any{
				"type":        "string",
				"description": "The HTTP or HTTPS URL to fetch content from",
			},
			"format": map[string]any{
				"type":        "string",
				"enum":        []string{"text", "markdown", "html"},
				"description": "The format to return the content in. Defaults to markdown.",
			},
			"timeout": map[string]any{
				"type":        "integer",
				"description": fmt.Sprintf("Optional timeout in seconds (maximum: %d)", maxWebFetchTimeout),
			},
		},
		"required": []string{"url"},
	}
}

func (t *WebFetchTool) Execute(ctx context.Context, input map[string]any) (string, error) {
	url := stringField(input, "url")
	if url == "" {
		return "", fmt.Errorf("webfetch: url is required")
	}
	if !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
		return "", fmt.Errorf("webfetch: url must be http or https")
	}
	format := stringField(input, "format")
	if format == "" {
		format = "markdown"
	}
	timeoutSecs := intField(input, "timeout", defaultWebFetchSecs)
	if timeoutSecs <= 0 {
		timeoutSecs = defaultWebFetchSecs
	}
	if timeoutSecs > maxWebFetchTimeout {
		timeoutSecs = maxWebFetchTimeout
	}

	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSecs)*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("webfetch: invalid url")
	}
	req.Header.Set("User-Agent", webFetchUserAgent)
	req.Header.Set("Accept", acceptHeader(format))

	res, err := t.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("Unable to fetch %s", url)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return "", fmt.Errorf("Unable to fetch %s (status %d)", url, res.StatusCode)
	}

	// One byte past the cap is what tells a body that was cut apart from one
	// that happened to end exactly at the cap.
	limited := io.LimitReader(res.Body, maxWebFetchBytes+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		return "", fmt.Errorf("Unable to read response from %s", url)
	}
	truncated := len(body) > maxWebFetchBytes
	if truncated {
		body = body[:maxWebFetchBytes]
	}
	contentType := res.Header.Get("Content-Type")
	text := string(body)
	if format != "html" && looksLikeHTML(contentType, text) {
		text = stripHTML(text)
	}
	if truncated {
		// Without the note the model reads a page that stops mid-sentence as
		// the whole page and reasons from an incomplete document.
		text += webFetchTruncationNote
	}
	return text, nil
}

func acceptHeader(format string) string {
	switch format {
	case "markdown":
		return "text/markdown;q=1.0, text/x-markdown;q=0.9, text/plain;q=0.8, text/html;q=0.7, */*;q=0.1"
	case "text":
		return "text/plain;q=1.0, text/markdown;q=0.9, text/html;q=0.8, */*;q=0.1"
	case "html":
		return "text/html;q=1.0, application/xhtml+xml;q=0.9, text/plain;q=0.8, text/markdown;q=0.7, */*;q=0.1"
	}
	return "*/*"
}

func looksLikeHTML(contentType, body string) bool {
	if strings.Contains(strings.ToLower(contentType), "html") {
		return true
	}
	trimmed := strings.TrimSpace(body)
	return strings.HasPrefix(trimmed, "<!DOCTYPE") || strings.HasPrefix(trimmed, "<html") || strings.HasPrefix(trimmed, "<HTML")
}

// stripHTML removes tags and skips script/style bodies, decoding common HTML
// entities. It is a lightweight fallback for environments without a full
// HTML-to-markdown pipeline.
//
// Every comparison looks only at the bytes it needs. An earlier version
// lowercased the whole remaining document at each '<' to test a seven-byte
// prefix, which made a tag-dense page of a few megabytes cost gigabytes of
// copying inside a tool call that cannot be interrupted.
func stripHTML(input string) string {
	var out strings.Builder
	out.Grow(len(input))
	inTag := false
	i := 0
	for i < len(input) {
		c := input[i]
		if c == '<' {
			closing := ""
			switch {
			case hasPrefixFold(input[i:], "<script"):
				closing = "</script>"
			case hasPrefixFold(input[i:], "<style"):
				closing = "</style>"
			}
			if closing != "" {
				// The body of a script or style element is not text. An
				// element that never closes swallows the rest of the page.
				end := indexFold(input[i+1:], closing)
				if end == -1 {
					break
				}
				i += 1 + end + len(closing)
				inTag = false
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
	decoded := html.UnescapeString(out.String())
	return collapseWhitespace(decoded)
}

// hasPrefixFold reports whether s starts with prefix, ignoring ASCII case.
// prefix must already be lowercase.
func hasPrefixFold(s, prefix string) bool {
	if len(s) < len(prefix) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != prefix[i] {
			return false
		}
	}
	return true
}

// indexFold returns the index of the first ASCII-case-insensitive occurrence
// of needle in s, or -1. needle must be lowercase and start with a byte that
// has no case ('<' here), so the scan can jump between candidates with
// IndexByte instead of comparing at every offset.
func indexFold(s, needle string) int {
	offset := 0
	for {
		at := strings.IndexByte(s[offset:], needle[0])
		if at == -1 {
			return -1
		}
		offset += at
		if hasPrefixFold(s[offset:], needle) {
			return offset
		}
		offset++
	}
}

func collapseWhitespace(input string) string {
	lines := strings.Split(input, "\n")
	var out []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return strings.Join(out, "\n")
}

func intField(input map[string]any, key string, fallback int) int {
	switch value := input[key].(type) {
	case float64:
		return int(value)
	case int:
		return value
	case int64:
		return int(value)
	}
	return fallback
}
