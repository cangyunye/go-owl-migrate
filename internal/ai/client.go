// Package ai implements the optional vendor-API layer behind serve's
// /api/v1/ai/* endpoints: an OpenAI-compatible chat-completions client
// (deepseek first; custom vendors via base_url) plus the embedded router
// system prompt shared verbatim with evals/ai-router.
//
// The API key never enters config files, logs, or session objects: callers
// pass it from an environment variable named by config ai.api_key_env.
package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// Message is one chat message. Role: system | user | assistant.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Options tunes a single Chat call.
type Options struct {
	JSONMode  bool          // response_format json_object (vendor must support it)
	Effort    string        // thinking intensity: low | high | max (reasoning models only)
	MaxTokens int           // thinking tokens count toward this budget on reasoning models
	Timeout   time.Duration // per-attempt HTTP timeout
}

// Usage echoes the vendor token accounting for the reply.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
}

// Reply is the assistant content plus usage.
type Reply struct {
	Content string
	Usage   Usage
}

// Client is a minimal OpenAI-compatible chat-completions client.
type Client struct {
	baseURL   string
	apiKey    string
	model     string
	hc        *http.Client
	maxRetry  int
	clientKey string // identifies the vendor in errors, e.g. "deepseek"
	v1Tried   bool   // 404 后已尝试过 /v1 路径回退
	effBase   string // 实际可用的前缀；回退后为 baseURL + /v1
}

// aiProxy decides per-request whether HTTP(S)_PROXY env applies. 外部供应商
// 尊重环境代理（很多用户靠它出网）；但本机/内网/无点主机名永远直连——
// 环境代理劫持 loopback 流量会得到代理的 504 HTML 错误页而不是 API 响应
// （典型症状：localhost 网关 curl 通、serve 内 504）。这里自行读环境变量
// 而非 http.ProxyFromEnvironment，绕开其 sync.Once 缓存以便测试注入。
func aiProxy(req *http.Request) (*url.URL, error) {
	host := req.URL.Hostname()
	if host == "localhost" || host == "::1" || !strings.Contains(host, ".") {
		return nil, nil
	}
	if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()) {
		return nil, nil
	}
	var raw string
	if req.URL.Scheme == "https" {
		raw = firstNonEmpty(os.Getenv("HTTPS_PROXY"), os.Getenv("https_proxy"),
			os.Getenv("ALL_PROXY"), os.Getenv("all_proxy"))
	} else {
		raw = firstNonEmpty(os.Getenv("HTTP_PROXY"), os.Getenv("http_proxy"),
			os.Getenv("ALL_PROXY"), os.Getenv("all_proxy"))
	}
	if raw == "" {
		return nil, nil
	}
	return url.Parse(raw)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// sharedTransport is the connection pool for all vendor calls. Every
// NewClient used to Clone the default Transport, so each HTTP request paid a
// fresh TLS handshake and dropped keep-alive connections across turns of the
// same conversation. One shared pool (Proxy hook included) lets idle
// connections to the vendor be reused across clients and requests.
var sharedTransport = func() http.RoundTripper {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = aiProxy
	return tr
}()

// NewClient builds a client. baseURL is the API root without /chat/completions.
func NewClient(baseURL, apiKey, model string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	return &Client{
		baseURL:   strings.TrimRight(baseURL, "/"),
		apiKey:    apiKey,
		model:     model,
		hc:        &http.Client{Timeout: timeout, Transport: sharedTransport},
		maxRetry:  3,
		clientKey: "vendor",
	}
}

type chatRequest struct {
	Model          string      `json:"model"`
	Messages       []Message   `json:"messages"`
	MaxTokens      int         `json:"max_tokens,omitempty"`
	Effort         string      `json:"effort,omitempty"`
	ResponseFormat *respFormat `json:"response_format,omitempty"`
}

type respFormat struct {
	Type string `json:"type"`
}

type chatEnvelope struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage Usage  `json:"usage"`
	Error *exErr `json:"error"`
}

type exErr struct {
	Message string `json:"message"`
	Type    string `json:"type"`
}

// Chat sends one chat-completions request. Transient failures (network,
// 429, 5xx) are retried with linear backoff; vendor error envelopes are
// surfaced verbatim in the returned error.
func (c *Client) Chat(ctx context.Context, system string, msgs []Message, opt Options) (Reply, error) {
	all := make([]Message, 0, len(msgs)+1)
	if system != "" {
		all = append(all, Message{Role: "system", Content: system})
	}
	all = append(all, msgs...)

	body := chatRequest{
		Model:     c.model,
		Messages:  all,
		MaxTokens: opt.MaxTokens,
		Effort:    opt.Effort,
	}
	if opt.JSONMode {
		body.ResponseFormat = &respFormat{Type: "json_object"}
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return Reply{}, err
	}

	var lastErr error
	for attempt := 0; attempt < c.maxRetry; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return Reply{}, ctx.Err()
			case <-time.After(time.Duration(attempt) * time.Second):
			}
		}
		reply, retryable, err := c.once(ctx, payload)
		if err == nil {
			return reply, nil
		}
		lastErr = err
		if !retryable {
			return Reply{}, err
		}
	}
	return Reply{}, fmt.Errorf("%s: %w（已重试 %d 次）", c.clientKey, lastErr, c.maxRetry)
}

func (c *Client) once(ctx context.Context, payload []byte) (Reply, bool, error) {
	resp, data, err := c.doRequest(ctx, http.MethodPost, "chat/completions", payload)
	if err != nil {
		return Reply{}, true, err // transport errors are retryable
	}
	var env chatEnvelope
	_ = json.Unmarshal(data, &env) // 信封缺失时按原始状态码处理
	if env.Error != nil {
		// 429/5xx 的错误信封同样值得重试（网关抖动常带信封）。
		retryable := resp.StatusCode == 429 || resp.StatusCode >= 500
		return Reply{}, retryable, fmt.Errorf("http %d @ %s: %s", resp.StatusCode, c.callURL("chat/completions"), env.Error.Message)
	}
	if resp.StatusCode >= 400 {
		// Rate limits and server errors are worth another attempt.
		retryable := resp.StatusCode == 429 || resp.StatusCode >= 500
		hint := ""
		if resp.StatusCode == http.StatusNotFound && c.v1Tried {
			hint = "（已自动尝试 /v1 路径仍 404：请核对 Base URL）"
		}
		return Reply{}, retryable, fmt.Errorf("http %d @ %s: %.200s%s", resp.StatusCode, c.callURL("chat/completions"), data, hint)
	}
	if len(env.Choices) == 0 {
		return Reply{}, false, fmt.Errorf("http %d @ %s: 响应无 choices", resp.StatusCode, c.callURL("chat/completions"))
	}
	return Reply{Content: env.Choices[0].Message.Content, Usage: env.Usage}, false, nil
}

// doRequest issues one HTTP call at {base}/{suffix}. 多数"OpenAI 兼容模式"
// 端点挂在 /v1 路径下（如 …/compatible-mode/v1、硅基流动、vLLM）：当
// {base}/{suffix} 404 且 base 尚无 /v1 后缀时，自动改打 {base}/v1/{suffix}
// 并记忆为后续调用的前缀。只对 404 回退——401/403 是 Key 问题，换路径没用。
func (c *Client) doRequest(ctx context.Context, method, suffix string, payload []byte) (*http.Response, []byte, error) {
	base := strings.TrimRight(c.baseURL, "/")
	if c.effBase != "" {
		base = c.effBase
	}
	url := base + "/" + suffix
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, nil, err
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	resp.Body.Close()
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode == http.StatusNotFound && !c.v1Tried && !strings.HasSuffix(base, "/v1") {
		c.v1Tried = true
		c.effBase = base + "/v1"
		return c.doRequest(ctx, method, suffix, payload)
	}
	return resp, data, nil
}

// EffectiveBase reports the base actually in use (after /v1 adaptation), so
// callers can offer to persist the corrected URL.
func (c *Client) EffectiveBase() string {
	if c.effBase != "" {
		return c.effBase
	}
	return strings.TrimRight(c.baseURL, "/")
}

func (c *Client) callURL(suffix string) string {
	return c.EffectiveBase() + "/" + suffix
}

// ListModels probes the vendor's OpenAI-compatible /models listing. Used by
// the provider-config UI to offer a dropdown after base_url + key are filled;
// endpoints without the listing surface the error verbatim (the UI falls
// back to free-text model input).
func (c *Client) ListModels(ctx context.Context) ([]string, error) {
	resp, data, err := c.doRequest(ctx, http.MethodGet, "models", nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		hint := ""
		if resp.StatusCode == http.StatusNotFound && c.v1Tried {
			hint = "（已自动尝试 /v1 路径仍 404：该端点可能未提供模型列表，可手填模型）"
		}
		return nil, fmt.Errorf("http %d @ %s: %.200s%s", resp.StatusCode, c.callURL("models"), data, hint)
	}
	var env struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, fmt.Errorf("响应不是 OpenAI /models 结构: %.120s", data)
	}
	out := make([]string, 0, len(env.Data))
	seen := map[string]bool{}
	for _, m := range env.Data {
		if m.ID != "" && !seen[m.ID] {
			seen[m.ID] = true
			out = append(out, m.ID)
		}
	}
	return out, nil
}

// ExtractJSON pulls the first balanced JSON object out of a model reply,
// tolerating markdown fences and surrounding prose.
func ExtractJSON(text string) ([]byte, error) {
	start := strings.Index(text, "{")
	if start < 0 {
		return nil, fmt.Errorf("回复中没有 JSON 对象: %.200s", text)
	}
	depth := 0
	inStr := false
	escaped := false
	for i := start; i < len(text); i++ {
		ch := text[i]
		if inStr {
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inStr = false
			}
			continue
		}
		switch ch {
		case '"':
			inStr = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return []byte(text[start : i+1]), nil
			}
		}
	}
	return nil, fmt.Errorf("JSON 未闭合: %.200s", text[start:])
}
