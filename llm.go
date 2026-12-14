package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"
)

type LLM struct{ app *App }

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
}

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
		if c.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+c.APIKey)
		}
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

// Chat streams one completion. on(kind, text) receives "delta" (answer text) and "thinking" pieces as they arrive.
func (l *LLM) Chat(ctx context.Context, u Use, msgs []Msg, tools []json.RawMessage, on func(kind, text string)) (*ChatResult, error) {
	if !u.OK {
		return nil, fmt.Errorf("no chat model is chosen. Pick one in Settings")
	}
	body := map[string]any{"model": u.Model, "messages": msgs, "stream": true, "stream_options": map[string]any{"include_usage": true}}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	if u.Effort != "" {
		body["reasoning_effort"] = u.Effort
	}
	b, _ := json.Marshal(body)
	c := u.Conn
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
		req, _ := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(c.BaseURL, "/")+"/chat/completions", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		if c.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+c.APIKey)
		}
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
			return nil, lastErr
		}
		resp = r
	}
	if resp == nil {
		return nil, lastErr
	}
	defer resp.Body.Close()

	res := &ChatResult{Msg: Msg{Role: "assistant"}}
	var content, reasoning strings.Builder
	slot := map[int]int{} // stream index -> position in res.Msg.ToolCalls
	gotChunk := false
	rd := bufio.NewReaderSize(resp.Body, 1<<16)
	for {
		line, err := rd.ReadString('\n')
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "data:") {
			data := strings.TrimSpace(line[5:])
			if data == "[DONE]" {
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
	return res, nil
}

// Embed returns unit-length vectors.
func (l *LLM) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	return l.EmbedWith(ctx, l.app.conn(), texts)
}

// EmbedWith embeds with explicit settings, so new settings can be tested before they are saved.
func (l *LLM) EmbedWith(ctx context.Context, c Conn, texts []string) ([][]float32, error) {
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

// ListModels asks the server which models it offers.
func (l *LLM) ListModels(ctx context.Context, c Conn) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(c.BaseURL, "/")+"/models", nil)
	if err != nil {
		return nil, err
	}
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	resp, err := httpc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("http %d: %s", resp.StatusCode, clip(string(rb), 200))
	}
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rb, &out); err != nil {
		return nil, fmt.Errorf("not an OpenAI-compatible /models answer")
	}
	ids := []string{}
	for _, d := range out.Data {
		ids = append(ids, d.ID)
	}
	return ids, nil
}
