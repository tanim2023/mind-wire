package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type LLM struct {
	app      *App
	noEffort sync.Map // models whose server refused a thinking level, by address and model
}

// Conn is where and how to reach the model server. Values saved in the web UI override config.json.
type Conn struct {
	BaseURL, APIKey, EmbedModel, QueryPrefix string
	EmbedDims                                int
}

type ToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type Msg struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Parts      []any      `json:"-"` // when set (text + images), sent as the content instead of Content
	file       string     // tool results: workspace path of the full output
	short      bool       // already shortened by shrinkOld
	view       int        // files in Parts that the agent asked to see with mw view (view.go)
	sent       bool       // a model's server has taken this message, files included
}

func (m Msg) MarshalJSON() ([]byte, error) {
	type plain Msg
	if len(m.Parts) == 0 {
		return json.Marshal(plain(m))
	}
	return json.Marshal(struct {
		Role    string `json:"role"`
		Content []any  `json:"content"`
	}{m.Role, m.Parts})
}

type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	// input tokens the server read from its prompt cache; providers report this in one of two places
	Details struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CacheHit int `json:"prompt_cache_hit_tokens"`
}

// Cached is how many of the prompt tokens came from the provider's cache (they are usually billed at a lower price).
func (u Usage) Cached() int { return min(max(u.Details.CachedTokens, u.CacheHit), u.PromptTokens) }

type ChatResult struct {
	Msg       Msg
	Reasoning string
	Usage     Usage
	Duration  time.Duration
	Finish    string // the server's finish_reason: "stop", "tool_calls", "length" (output limit reached), ...
}

// errCutOff is returned, together with what had arrived, when the stream stopped without the server saying the
// answer was finished: the connection dropped in the middle.
var errCutOff = errors.New("the connection to the model dropped before the answer was complete")

var httpc = &http.Client{Timeout: 15 * time.Minute}

func (l *LLM) post(ctx context.Context, c Conn, path string, body any, out any) error {
	b, _ := json.Marshal(body)
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt*3) * time.Second):
			}
		}
		req, _ := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(c.BaseURL, "/")+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		setAuth(req, c)
		resp, err := httpc.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		rb, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode >= 500 || resp.StatusCode == 429 {
			lastErr = fmt.Errorf("llm http %d: %s", resp.StatusCode, clip(string(rb), 300))
			continue
		}
		if resp.StatusCode != 200 {
			return fmt.Errorf("llm http %d: %s", resp.StatusCode, clip(string(rb), 500))
		}
		return json.Unmarshal(rb, out)
	}
	return lastErr
}

// How long the model may stay silent before the request is given up: before its first sign of life (a local
// model may have to load, and reads a long prompt slowly) and between two pieces of its answer.
var (
	firstWait = 10 * time.Minute
	idleWait  = 5 * time.Minute
)

// Chat streams one completion. on(kind, text) receives "delta" (answer text) and "thinking" pieces as they arrive. A server that accepts the request and then sends nothing would otherwise keep
// the task, and the user, waiting for as long as the connection stays open.
func (l *LLM) Chat(parent context.Context, u Use, msgs []Msg, tools []json.RawMessage, on func(kind, text string)) (*ChatResult, error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	var stalled atomic.Bool
	wait := firstWait
	wd := time.AfterFunc(wait, func() { stalled.Store(true); cancel() })
	defer wd.Stop()
	alive := func(first bool) {
		if wait = idleWait; first {
			wait = firstWait
		}
		wd.Reset(wait)
	}
	res, err := l.chatStream(ctx, u, msgs, tools, on, alive)
	if stalled.Load() && parent.Err() == nil && err != nil && !errors.Is(err, errCutOff) {
		return nil, fmt.Errorf("the model %s sent nothing for %d minutes, so I stopped waiting. Its server may be overloaded or stuck", u.Model, int(wait.Minutes()))
	}
	return res, err
}

func (l *LLM) chatStream(ctx context.Context, u Use, msgs []Msg, tools []json.RawMessage, on func(kind, text string), alive func(first bool)) (*ChatResult, error) {
	if !u.OK {
		return nil, fmt.Errorf("no chat model is chosen. Pick one in Settings")
	}
	body := map[string]any{"model": u.Model, "messages": msgs, "stream": true, "stream_options": map[string]any{"include_usage": true}}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	c := u.Conn
	// The thinking level is sent unless this model's server has refused one before. A level can be chosen for
	// any model, so a server that does not know it must not make the task fail: the request is then sent once
	// more without it, and the level is left out for that model until the next start.
	noEffort, dropped := c.BaseURL+"|"+u.Model, false
	if _, refused := l.noEffort.Load(noEffort); u.Effort != "" && !refused {
		body["reasoning_effort"] = u.Effort
	}
	b, _ := json.Marshal(body)
	t0 := time.Now()
	var resp *http.Response
	var lastErr error
	for attempt := 0; attempt < 3 && resp == nil; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt*3) * time.Second):
			}
		}
		alive(true)
		req, _ := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(c.BaseURL, "/")+"/chat/completions", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		setAuth(req, c)
		r, err := httpc.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		if r.StatusCode != 200 {
			rb, _ := io.ReadAll(r.Body)
			r.Body.Close()
			lastErr = fmt.Errorf("llm http %d: %s", r.StatusCode, clip(string(rb), 400))
			if r.StatusCode >= 500 || r.StatusCode == 429 {
				continue
			}
			if _, sent := body["reasoning_effort"]; sent && (r.StatusCode == 400 || r.StatusCode == 422) {
				delete(body, "reasoning_effort")
				b, _ = json.Marshal(body)
				dropped = true
				attempt-- // this try does not count
				continue
			}
			return nil, lastErr
		}
		resp = r
	}
	if dropped && resp != nil {
		l.noEffort.Store(noEffort, true)
		log.Printf("%s refused the thinking level %q and answered without it: the level is left out for this model until the next start. Choose another level, or mark the levels the model supports in Settings, APIs", u.Model, u.Effort)
	}
	if resp == nil {
		return nil, lastErr
	}
	defer resp.Body.Close()

	res := &ChatResult{Msg: Msg{Role: "assistant"}}
	var content, reasoning strings.Builder
	slot := map[int]int{} // stream index -> position in res.Msg.ToolCalls
	gotChunk, sawDone := false, false
	rd := bufio.NewReaderSize(resp.Body, 1<<16)
	for {
		line, err := rd.ReadString('\n')
		if err == nil {
			alive(false)
		}
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "data:") {
			data := strings.TrimSpace(line[5:])
			if data == "[DONE]" {
				sawDone = true
				break
			}
			var ch struct {
				Choices []struct {
					Delta struct {
						Content          string `json:"content"`
						Reasoning        string `json:"reasoning"`
						ReasoningContent string `json:"reasoning_content"`
						ToolCalls        []struct {
							Index    int    `json:"index"`
							ID       string `json:"id"`
							Function struct {
								Name      string `json:"name"`
								Arguments string `json:"arguments"`
							} `json:"function"`
						} `json:"tool_calls"`
					} `json:"delta"`
					FinishReason string `json:"finish_reason"`
				} `json:"choices"`
				Usage *Usage `json:"usage"`
				Error any    `json:"error"`
			}
			if json.Unmarshal([]byte(data), &ch) == nil {
				gotChunk = true
				if ch.Error != nil {
					return nil, fmt.Errorf("llm stream error: %v", ch.Error)
				}
				if ch.Usage != nil {
					res.Usage = *ch.Usage
				}
				for _, c := range ch.Choices {
					d := c.Delta
					if c.FinishReason != "" {
						res.Finish = c.FinishReason
					}
					if th := d.Reasoning + d.ReasoningContent; th != "" {
						reasoning.WriteString(th)
						if on != nil {
							on("thinking", th)
						}
					}
					if d.Content != "" {
						content.WriteString(d.Content)
						if on != nil {
							on("delta", d.Content)
						}
					}
					for _, tc := range d.ToolCalls {
						pos, ok := slot[tc.Index]
						// some servers reuse index 0 for every call: a new id means a new call
						if ok && tc.ID != "" && res.Msg.ToolCalls[pos].ID != "" && tc.ID != res.Msg.ToolCalls[pos].ID {
							ok = false
						}
						if !ok {
							res.Msg.ToolCalls = append(res.Msg.ToolCalls, ToolCall{Type: "function"})
							pos = len(res.Msg.ToolCalls) - 1
							slot[tc.Index] = pos
						}
						c := &res.Msg.ToolCalls[pos]
						if tc.ID != "" {
							c.ID = tc.ID
						}
						c.Function.Name += tc.Function.Name
						c.Function.Arguments += tc.Function.Arguments
					}
				}
			}
		}
		if err != nil {
			if err != io.EOF || !gotChunk {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if !gotChunk {
					return nil, fmt.Errorf("llm stream ended without data: %v", err)
				}
			}
			break
		}
	}
	res.Msg.Content = content.String()
	res.Reasoning = reasoning.String()
	for i := range res.Msg.ToolCalls {
		if res.Msg.ToolCalls[i].ID == "" {
			res.Msg.ToolCalls[i].ID = fmt.Sprintf("call_%d_%d", t0.UnixNano(), i)
		}
	}
	if res.Usage.PromptTokens == 0 { // server sent no usage: estimate so statistics stay meaningful
		n := 0
		for _, m := range msgs {
			n += len(m.Content)
		}
		res.Usage.PromptTokens = n / 4
		res.Usage.CompletionTokens = (content.Len() + reasoning.Len()) / 4
	}
	res.Duration = time.Since(t0)
	if !sawDone && res.Finish == "" { // neither the end marker nor a finish reason: the stream broke off
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return res, errCutOff
	}
	return res, nil
}

// Embed returns unit-length vectors.
func (l *LLM) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	return l.EmbedWith(ctx, l.app.conn(), texts)
}

// EmbedWith embeds with explicit settings, so new settings can be tested before they are saved.
func (l *LLM) EmbedWith(ctx context.Context, c Conn, texts []string) ([][]float32, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute) // an embedding takes seconds; a server that hangs must not hold a task
	defer cancel()
	body := map[string]any{"model": c.EmbedModel, "input": texts}
	if c.EmbedDims > 0 {
		body["dimensions"] = c.EmbedDims
	}
	var out struct {
		Data []struct {
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := l.post(ctx, c, "/embeddings", body, &out); err != nil {
		return nil, err
	}
	if len(out.Data) != len(texts) {
		return nil, fmt.Errorf("embedding count mismatch")
	}
	res := make([][]float32, len(texts))
	for i, d := range out.Data {
		v := d.Embedding
		if c.EmbedDims > 0 && len(v) > c.EmbedDims {
			v = v[:c.EmbedDims]
		}
		var n float64
		for _, x := range v {
			n += float64(x) * float64(x)
		}
		n = math.Sqrt(n)
		if n > 0 {
			for j := range v {
				v[j] = float32(float64(v[j]) / n)
			}
		}
		res[i] = v
	}
	return res, nil
}

func (l *LLM) EmbedOne(ctx context.Context, text string) ([]float32, error) {
	v, err := l.Embed(ctx, []string{clip(text, 6000)})
	if err != nil {
		return nil, err
	}
	return v[0], nil
}

func (l *LLM) EmbedQuery(ctx context.Context, text string) ([]float32, error) {
	return l.EmbedOne(ctx, l.app.conn().QueryPrefix+text)
}

// isAnthropic reports whether a base URL is Anthropic's own API (https://api.anthropic.com/v1).
func isAnthropic(baseURL string) bool {
	u, err := url.Parse(baseURL)
	return err == nil && strings.EqualFold(u.Hostname(), "api.anthropic.com")
}

// setAuth puts the API key on a request. Every OpenAI-compatible server reads "Authorization: Bearer". Anthropic's
// chat endpoint does too, but its model list is its native API, which wants the key in x-api-key and a version
// header, so those are sent as well when the server is Anthropic's.
func setAuth(req *http.Request, c Conn) {
	if c.APIKey == "" {
		return
	}
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	if isAnthropic(c.BaseURL) {
		req.Header.Set("x-api-key", c.APIKey)
		req.Header.Set("anthropic-version", "2023-06-01")
	}
}

// ListModels asks the server which models it offers, by name.
func (l *LLM) ListModels(ctx context.Context, c Conn) ([]string, error) {
	list, err := l.ListModelInfo(ctx, c)
	ids := []string{}
	for _, m := range list {
		ids = append(ids, m.ID)
	}
	return ids, err
}
