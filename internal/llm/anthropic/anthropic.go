// Package anthropic implements a minimal Anthropic Messages API client with
// SSE streaming, replacing the @ai-sdk/anthropic dependency from the
// TypeScript implementation.
package anthropic

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/langazov/gocode-go/internal/llm"
)

const (
	DefaultBaseURL = "https://api.anthropic.com"
	apiVersion     = "2023-06-01"
	// betaHeader matches packages/opencode/src/provider/provider.ts which
	// enables interleaved thinking and fine-grained tool streaming.
	betaHeader = "interleaved-thinking-2025-05-14,fine-grained-tool-streaming-2025-05-14"
	// extendedTTLBeta opts into hour-long cache entries. The default
	// five-minute window needs no opt-in, and sending a `ttl` without this
	// is a 400, so it is appended only for a request that asks for one.
	extendedTTLBeta = "extended-cache-ttl-2025-04-11"
)

type Client struct {
	APIKey  string
	BaseURL string
	HTTP    *http.Client
	// Options carries provider-specific headers, body fields, model-id
	// remapping and request signing, supplied by the provider transform layer.
	// Bedrock and Vertex reach the Anthropic wire format through it.
	Options llm.Options
}

func New(apiKey string) *Client {
	return &Client{
		APIKey:  apiKey,
		BaseURL: DefaultBaseURL,
		HTTP:    llm.NewStreamHTTPClient(),
	}
}

// Source is the base64 payload of an image or document block.
type Source struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

// CacheControl is a prompt-cache breakpoint: the block carrying it ends a
// prefix the API should cache. TTL is empty for the default five-minute
// window, or "1h" for the extended one — which the request must also ask for
// in its anthropic-beta header (see newRequest).
type CacheControl struct {
	Type string `json:"type"`
	TTL  string `json:"ttl,omitempty"`
}

// Ephemeral5m and Ephemeral1h are the only two markers there are, so they are
// shared rather than allocated per block.
var (
	Ephemeral5m = &CacheControl{Type: "ephemeral"}
	Ephemeral1h = &CacheControl{Type: "ephemeral", TTL: "1h"}
)

type ContentBlock struct {
	Type      string  `json:"type"`
	Source    *Source `json:"source,omitempty"`
	Text      string  `json:"text,omitempty"`
	Thinking  string  `json:"thinking,omitempty"`
	Signature string  `json:"signature,omitempty"`
	// Data is the opaque payload of a redacted_thinking block.
	Data         string          `json:"data,omitempty"`
	ID           string          `json:"id,omitempty"`
	Name         string          `json:"name,omitempty"`
	Input        json.RawMessage `json:"input,omitempty"`
	ToolUseID    string          `json:"tool_use_id,omitempty"`
	Content      string          `json:"content,omitempty"`
	IsError      bool            `json:"is_error,omitempty"`
	CacheControl *CacheControl   `json:"cache_control,omitempty"`
}

// SystemBlock is one block of the system prompt. The API also accepts a bare
// string there, which is what this port sent until breakpoints arrived — but
// cache_control has to hang off something, so the system prompt is lowered as
// the block array instead. The two forms are otherwise equivalent.
type SystemBlock struct {
	Type         string        `json:"type"`
	Text         string        `json:"text"`
	CacheControl *CacheControl `json:"cache_control,omitempty"`
}

type Message struct {
	Role    string         `json:"role"`
	Content []ContentBlock `json:"content"`
}

type Tool struct {
	Name         string         `json:"name"`
	Description  string         `json:"description,omitempty"`
	InputSchema  map[string]any `json:"input_schema"`
	CacheControl *CacheControl  `json:"cache_control,omitempty"`
}

type ToolChoice struct {
	Type string `json:"type"`
	Name string `json:"name,omitempty"`
}

type Request struct {
	Model       string        `json:"model"`
	MaxTokens   int           `json:"max_tokens"`
	Messages    []Message     `json:"messages"`
	System      []SystemBlock `json:"system,omitempty"`
	Temperature *float64      `json:"temperature,omitempty"`
	TopP        *float64      `json:"top_p,omitempty"`
	Stream      bool          `json:"stream,omitempty"`
	StopSeqs    []string      `json:"stop_sequences,omitempty"`
	Thinking    *Thinking     `json:"thinking,omitempty"`
	Tools       []Tool        `json:"tools,omitempty"`
	ToolChoice  *ToolChoice   `json:"tool_choice,omitempty"`
}

type Thinking struct {
	Type         string `json:"type"`
	BudgetTokens int    `json:"budget_tokens,omitempty"`
	// BlockBinding is set only to recover a conversation whose stored
	// thinking no longer matches its prefix. See prefix.go.
	BlockBinding *BlockBinding `json:"block_binding,omitempty"`
}

// BlockBinding carries thinking.block_binding.
type BlockBinding struct {
	PrefixMismatchBehavior string `json:"prefix_mismatch_behavior,omitempty"`
}

type Usage struct {
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
	CacheReadTokens  int `json:"cache_read_input_tokens,omitempty"`
	CacheWriteTokens int `json:"cache_creation_input_tokens,omitempty"`
}

type Response struct {
	ID         string         `json:"id"`
	Type       string         `json:"type"`
	Role       string         `json:"role"`
	Model      string         `json:"model"`
	Content    []ContentBlock `json:"content"`
	StopReason string         `json:"stop_reason"`
	Usage      Usage          `json:"usage"`
}

type APIError struct {
	StatusCode int
	Type       string `json:"type"`
	Message    string `json:"message"`
}

func (e *APIError) Error() string {
	return fmt.Sprintf("anthropic: %d %s: %s", e.StatusCode, e.Type, e.Message)
}

// HTTPStatus implements llm.HTTPStatusError. An error delivered as an event
// inside a 200 stream has no status of its own, so the two types that mean
// "the service is struggling, try again" map to the statuses the same
// condition gets when it is caught before the stream opens.
func (e *APIError) HTTPStatus() int {
	if e.StatusCode != 0 {
		return e.StatusCode
	}
	switch e.Type {
	case "overloaded_error":
		return 529
	case "api_error":
		return http.StatusInternalServerError
	}
	return 0
}

// parseError lowers a failed HTTP exchange to an error, carrying the
// provider's own retry hint on the one status where waiting is the fix: a 429
// becomes llm.RateLimitError with the Retry-After the response stated, so the
// session runner can hold the turn and re-run it once the window reopens.
func parseError(res *http.Response, data []byte) error {
	status := res.StatusCode
	var envelope struct {
		Error APIError `json:"error"`
	}
	if err := json.Unmarshal(data, &envelope); err == nil && envelope.Error.Message != "" {
		envelope.Error.StatusCode = status
		if status == http.StatusTooManyRequests {
			return rateLimited("anthropic", res, envelope.Error.Message)
		}
		return &envelope.Error
	}
	if status == http.StatusTooManyRequests {
		return rateLimited("anthropic", res, strings.TrimSpace(string(data)))
	}
	return &APIError{StatusCode: status, Type: "unknown", Message: string(data)}
}

// rateLimited builds the error for a 429 from everything the response said
// about the wait: the standard header, then the prose some providers write
// into the message body. Shared detection order with every other client.
func rateLimited(provider string, res *http.Response, message string) error {
	delay, known := llm.RetryAfter(res.Header.Get("Retry-After"), message)
	return &llm.RateLimitError{
		Provider:        provider,
		Message:         message,
		RetryAfter:      delay,
		RetryAfterKnown: known,
	}
}

// StreamHandler receives callbacks as SSE events arrive.
type StreamHandler struct {
	OnText     func(text string)
	OnThinking func(thinking string)
	// OnThinkingEnd fires when a thinking block closes, with the signature
	// the API attached to it, or when a redacted_thinking block arrives, with
	// its opaque data. Either is what the block needs to be sent back.
	OnThinkingEnd func(signature, redacted string)
	OnToolUse     func(id, name string, input json.RawMessage)
	OnMessage     func(response *Response)
	OnError       func(err error)
}

func (c *Client) newRequest(ctx context.Context, req Request) (*http.Request, error) {
	req.Model = c.Options.Model(req.Model)
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	body, err = c.Options.MergeBody(body)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.messagesURL(req.Model), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("anthropic-version", apiVersion)
	httpReq.Header.Set("anthropic-beta", betaHeaderFor(req))
	if req.Thinking != nil && req.Thinking.BlockBinding != nil {
		httpReq.Header.Set("anthropic-beta", betaHeaderFor(req)+","+bindingControlsBeta)
	}
	signed, err := c.Options.Authenticate(httpReq, body)
	if err != nil {
		return nil, err
	}
	if !signed {
		httpReq.Header.Set("x-api-key", c.APIKey)
	}
	c.Options.ApplyHeaders(httpReq)
	return httpReq, nil
}

// betaHeaderFor returns the anthropic-beta value the request needs: the
// standing set, plus the extended-cache opt-in when any breakpoint asked for
// the hour-long window.
func betaHeaderFor(req Request) string {
	if !usesExtendedTTL(req) {
		return betaHeader
	}
	return betaHeader + "," + extendedTTLBeta
}

func usesExtendedTTL(req Request) bool {
	extended := func(cc *CacheControl) bool { return cc != nil && cc.TTL == "1h" }
	for _, block := range req.System {
		if extended(block.CacheControl) {
			return true
		}
	}
	for _, tool := range req.Tools {
		if extended(tool.CacheControl) {
			return true
		}
	}
	for _, message := range req.Messages {
		for _, block := range message.Content {
			if extended(block.CacheControl) {
				return true
			}
		}
	}
	return false
}

func (c *Client) baseURL() string {
	if c.BaseURL == "" {
		return DefaultBaseURL
	}
	return strings.TrimRight(c.BaseURL, "/")
}

// messagesURL builds the Messages endpoint. Base URLs come in two
// conventions: host-style ("https://api.anthropic.com") and version-style
// ("https://api.minimax.io/anthropic/v1", as shipped by the models.dev
// catalog). The version is appended only when absent.
func (c *Client) messagesURL(model string) string {
	base := c.baseURL()
	if !strings.HasSuffix(base, "/v1") {
		base += "/v1"
	}
	return c.Options.URL(c.baseURL(), model, base+"/messages")
}

// Complete performs a non-streaming request and returns the full response.
func (c *Client) Complete(ctx context.Context, req Request) (*Response, error) {
	req.Stream = false
	httpReq, err := c.newRequest(ctx, req)
	if err != nil {
		return nil, err
	}
	res, err := c.Options.HTTPClient(c.HTTP).Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, parseError(res, data)
	}
	var response Response
	if err := json.Unmarshal(data, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

// streamHandler performs a streaming request, invoking handler callbacks per
// event. Stream (the llm.StreamClient entry point) wraps this.
func (c *Client) streamHandler(ctx context.Context, req Request, handler StreamHandler) (*Response, error) {
	req.Stream = true
	httpReq, err := c.newRequest(ctx, req)
	if err != nil {
		return nil, err
	}
	res, err := c.Options.HTTPClient(c.HTTP).Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(res.Body, llm.MaxErrorBodyBytes))
		return nil, parseError(res, data)
	}
	stream := llm.NewIdleReader(res.Body, llm.StreamIdleTimeout)
	defer stream.Close()
	return readSSE(stream, handler)
}

// readSSE parses the Anthropic event stream. Events are newline-separated
// "data: {json}" lines; the event type lives inside the JSON payload.
func readSSE(reader io.Reader, handler StreamHandler) (*Response, error) {
	var final *Response
	var assembled []ContentBlock
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var event struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(payload), &event); err != nil {
			continue
		}
		switch event.Type {
		case "message_start":
			var e struct {
				Message Response `json:"message"`
			}
			if json.Unmarshal([]byte(payload), &e) == nil {
				final = &e.Message
			}
		case "content_block_start":
			var e struct {
				Index        int          `json:"index"`
				ContentBlock ContentBlock `json:"content_block"`
			}
			if json.Unmarshal([]byte(payload), &e) == nil && validBlockIndex(e.Index) {
				assembled = grow(assembled, e.Index)
				assembled[e.Index] = e.ContentBlock
				// tool_use input arrives via input_json_delta; the full value is
				// emitted at content_block_stop.
				if e.ContentBlock.Type == "tool_use" {
					assembled[e.Index].Input = nil
				}
			}
		case "content_block_delta":
			var e struct {
				Index int `json:"index"`
				Delta struct {
					Type        string `json:"type"`
					Text        string `json:"text"`
					Thinking    string `json:"thinking"`
					Signature   string `json:"signature"`
					PartialJSON string `json:"partial_json"`
				} `json:"delta"`
			}
			if json.Unmarshal([]byte(payload), &e) != nil || !validBlockIndex(e.Index) {
				continue
			}
			assembled = grow(assembled, e.Index)
			switch e.Delta.Type {
			case "text_delta":
				assembled[e.Index].Text += e.Delta.Text
				if handler.OnText != nil {
					handler.OnText(e.Delta.Text)
				}
			case "thinking_delta":
				assembled[e.Index].Thinking += e.Delta.Thinking
				if handler.OnThinking != nil {
					handler.OnThinking(e.Delta.Thinking)
				}
			case "signature_delta":
				// One per thinking block, just before it closes. Dropping it
				// made every stored thinking block unsendable: the API
				// requires the block, signature and all, on the request that
				// returns its tool results.
				assembled[e.Index].Signature += e.Delta.Signature
			case "input_json_delta":
				assembled[e.Index].Input = append(assembled[e.Index].Input, e.Delta.PartialJSON...)
			}
		case "content_block_stop":
			var e struct {
				Index int `json:"index"`
			}
			if json.Unmarshal([]byte(payload), &e) == nil && e.Index >= 0 && e.Index < len(assembled) {
				block := assembled[e.Index]
				if block.Type == "tool_use" && handler.OnToolUse != nil {
					handler.OnToolUse(block.ID, block.Name, block.Input)
				}
				if handler.OnThinkingEnd != nil {
					switch block.Type {
					case "thinking":
						handler.OnThinkingEnd(block.Signature, "")
					case "redacted_thinking":
						// Arrives whole in content_block_start; it has no
						// text, and still has to go back like any other.
						handler.OnThinkingEnd("", block.Data)
					}
				}
			}
		case "message_delta":
			var e struct {
				Delta struct {
					StopReason string `json:"stop_reason"`
				} `json:"delta"`
				Usage Usage `json:"usage"`
			}
			if json.Unmarshal([]byte(payload), &e) == nil && final != nil {
				if e.Delta.StopReason != "" {
					final.StopReason = e.Delta.StopReason
				}
				if e.Usage.OutputTokens != 0 {
					final.Usage.OutputTokens = e.Usage.OutputTokens
				}
				if e.Usage.CacheReadTokens != 0 {
					final.Usage.CacheReadTokens = e.Usage.CacheReadTokens
				}
				if e.Usage.CacheWriteTokens != 0 {
					final.Usage.CacheWriteTokens = e.Usage.CacheWriteTokens
				}
			}
		case "error":
			var e struct {
				Error APIError `json:"error"`
			}
			if json.Unmarshal([]byte(payload), &e) == nil {
				if handler.OnError != nil {
					handler.OnError(&e.Error)
				}
				return final, &e.Error
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return final, err
	}
	if final != nil {
		final.Content = assembled
		if handler.OnMessage != nil {
			handler.OnMessage(final)
		}
	}
	return final, nil
}

// maxContentBlocks bounds the block index a stream frame may name. The index
// comes off the wire — from Anthropic, or from any gateway speaking its
// protocol — and sizes a slice, so a negative one would panic on the index
// below and a huge one would allocate until the process died. Real responses
// carry a handful of blocks.
const maxContentBlocks = 4096

func validBlockIndex(index int) bool {
	return index >= 0 && index < maxContentBlocks
}

func grow(blocks []ContentBlock, index int) []ContentBlock {
	for len(blocks) <= index {
		blocks = append(blocks, ContentBlock{})
	}
	return blocks
}
