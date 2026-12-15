package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---------- what a provider says about its models ----------

// ModelInfo is one model as the provider lists it. Most servers only give the name; some (OpenRouter and those
// that copy its format) also say what the model reads and what it costs. Known says which of the two it is, so
// the page can tell the user what still has to be filled in by hand.
type ModelInfo struct {
	ModelDef
	Known bool `json:"known"` // capabilities or prices came from the provider, not from the name
}

var (
	reEmbed = regexp.MustCompile(`(?i)embed|bge-|(^|[/-])e5-|minilm|rerank`)
	reSTT   = regexp.MustCompile(`(?i)whisper|transcri|speech-to-text|(^|[/-])stt|(^|[/-])asr|voxtral|scribe|chirp`)
	reTTS   = regexp.MustCompile(`(?i)(^|[/-])tts|text-to-speech|kokoro|piper|orpheus|playai|-speech|speech-|chatterbox|eleven|-voice|csm-|zonos`)
	reTTSid = regexp.MustCompile(`(?i)(^|[/-])tts($|[-/:])|text-to-speech`)
	reImage = regexp.MustCompile(`(?i)dall-e|gpt-image|flux|diffusion|sdxl|imagen|(^|[/-])image-|-image($|[-:])|seedream`)
	reSees  = regexp.MustCompile(`(?i)claude|gpt-4o|gpt-4\.1|gpt-5|gemini|llava|vision|-vl|pixtral|qwen3\.|grok-4|gemma3`)
)

var modelTypes = []string{"chat", "embedding", "image", "stt", "tts"}

// guessType reads the kind of a model from its name. It is only a first guess: the user can change it.
func guessType(id string) string {
	switch {
	case reEmbed.MatchString(id):
		return "embedding"
	case reTTSid.MatchString(id): // "voxtral-mini-tts" speaks, although other voxtral models listen
		return "tts"
	case reSTT.MatchString(id):
		return "stt"
	case reTTS.MatchString(id):
		return "tts"
	case reImage.MatchString(id):
		return "image"
	}
	return "chat"
}

// perMillion reads a price given per token (OpenRouter writes it as text, e.g. "0.000003").
func perMillion(v any) float64 {
	var f float64
	switch x := v.(type) {
	case string:
		f, _ = strconv.ParseFloat(x, 64)
	case float64:
		f = x
	}
	if f <= 0 {
		return 0
	}
	return float64(int64(f*1e6*1e4+0.5)) / 1e4
}

// strList reads a list of words. Some servers write each as text, others as {"type": "..."}.
func strList(v any) []string {
	var out []string
	if l, ok := v.([]any); ok {
		for _, x := range l {
			switch s := x.(type) {
			case string:
				out = append(out, strings.ToLower(s))
			case map[string]any:
				if t, _ := s["type"].(string); t != "" {
					out = append(out, strings.ToLower(t))
				}
			}
		}
	}
	return out
}

// listedVoices reads the voices a provider publishes for a speech model (OpenRouter's format).
func listedVoices(d map[string]any) []string {
	l, _ := d["output_modalities"].([]any)
	for _, x := range l {
		o, _ := x.(map[string]any)
		sp, _ := o["supported_parameters"].(map[string]any)
		v, _ := sp["voice"].(map[string]any)
		var out []string
		vals, _ := v["values"].([]any)
		for _, n := range vals {
			if s, ok := n.(string); ok && s != "" && len(out) < 60 {
				out = append(out, s)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return nil
}

// modelInfo turns one entry of a /models answer into what the page needs.
func modelInfo(d map[string]any) ModelInfo {
	id, _ := d["id"].(string)
	m := ModelInfo{ModelDef: ModelDef{ID: id, Type: guessType(id), Inputs: []string{}, Efforts: []string{}}}
	arch, _ := d["architecture"].(map[string]any)
	if arch == nil && d["output_modalities"] != nil { // the speech lists put these at the top
		arch = d
	}
	if arch != nil {
		in, out := strList(arch["input_modalities"]), strList(arch["output_modalities"])
		if len(in) > 0 {
			m.Known = true
			for _, k := range [][2]string{{"image", "image"}, {"audio", "audio"}, {"video", "video"}, {"file", "pdf"}} {
				if has(in, k[0]) {
					m.Inputs = append(m.Inputs, k[1])
				}
			}
		}
		switch {
		case has(out, "embeddings"):
			m.Type = "embedding"
		case has(out, "speech"):
			m.Type, m.Known = "tts", true
		case has(out, "transcription"):
			m.Type, m.Known = "stt", true
		case has(out, "text"):
			m.Type = "chat"
		case has(out, "image"):
			m.Type = "image"
		case has(out, "audio"):
			m.Type = "tts"
		}
	}
	if caps, ok := d["capabilities"].(map[string]any); ok { // Mistral's format
		if v, _ := caps["vision"].(bool); v {
			m.Known, m.Inputs = true, []string{"image"}
		}
	}
	if p, ok := d["pricing"].(map[string]any); ok {
		m.PriceIn, m.PriceOut, m.PriceCache = perMillion(p["prompt"]), perMillion(p["completion"]), perMillion(p["input_cache_read"])
		if in, ok := p["input"].(float64); ok && m.PriceIn == 0 { // some servers give the price per million directly
			m.PriceIn = in
			m.PriceOut, _ = p["output"].(float64)
		}
		m.Known = true
	}
	if sp := strList(d["supported_parameters"]); has(sp, "reasoning") || has(sp, "reasoning_effort") {
		m.Efforts = []string{"low", "medium", "high"}
	}
	if !m.Known && m.Type == "chat" && reSees.MatchString(id) {
		m.Inputs = []string{"image"}
	}
	if m.Type != "chat" {
		m.Inputs, m.Efforts = []string{}, []string{}
	}
	if m.Type == "tts" {
		if m.Voices = listedVoices(d); len(m.Voices) == 0 {
			m.Voices = knownVoices(id)
		}
	}
	return m
}

// ListModelInfo asks the server which models it offers, with whatever it says about them.
func (l *LLM) ListModelInfo(ctx context.Context, c Conn) ([]ModelInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	u := strings.TrimRight(c.BaseURL, "/") + "/models"
	if isAnthropic(c.BaseURL) {
		u += "?limit=1000" // its list comes in pages of 20 unless asked for more
	}
	rb, err := getJSON(ctx, u, c)
	if err != nil {
		return nil, err
	}
	var out struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rb, &out); err != nil {
		return nil, fmt.Errorf("not an OpenAI-compatible /models answer")
	}
	list := []ModelInfo{}
	seen := map[string]int{}
	for _, d := range out.Data {
		if m := modelInfo(d); m.ID != "" {
			seen[m.ID] = len(list)
			list = append(list, m)
		}
	}
	// OpenRouter keeps its speech models out of the ordinary list: ask for them by what they produce
	if hostOf(c.BaseURL) == "openrouter.ai" {
		for _, k := range [][2]string{{"speech", "tts"}, {"transcription", "stt"}} {
			rb, err := getJSON(ctx, strings.TrimRight(c.BaseURL, "/")+"/models?output_modalities="+k[0], c)
			if err != nil || json.Unmarshal(rb, &out) != nil {
				continue
			}
			for _, d := range out.Data {
				m := modelInfo(d)
				if m.ID == "" || m.Type != k[1] { // an answer that ignored the question lists every model: take only what says it is speech
					continue
				}
				if i, ok := seen[m.ID]; ok {
					list[i] = m
					continue
				}
				seen[m.ID] = len(list)
				list = append(list, m)
			}
		}
	}
	return list, nil
}

func getJSON(ctx context.Context, u string, c Conn) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, err
	}
	setAuth(req, c)
	resp, err := httpc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("http %d: %s", resp.StatusCode, clip(string(rb), 200))
	}
	return rb, nil
}

// ---------- credit ----------

// Credit is what is known about the money side of one provider. Kind is "balance" (the provider reports what is
// left), "spent" (it does not, so this is what the agent's own runs cost there in the last 30 days), "local"
// (a server on this machine or network, nothing to pay) or "error".
type Credit struct {
	Kind   string  `json:"kind"`
	Amount float64 `json:"amount"`
	Text   string  `json:"text"`
	Detail string  `json:"detail"`
}

func hostOf(base string) string {
	u, err := url.Parse(base)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

func isLocalHost(h string) bool {
	if h == "localhost" || strings.HasSuffix(h, ".local") || !strings.Contains(h, ".") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate())
}

func moneyText(v float64, cur string) string {
	sign := map[string]string{"USD": "$", "CNY": "¥", "EUR": "€"}[cur]
	if sign == "" {
		return fmt.Sprintf("%.2f %s", v, cur)
	}
	return fmt.Sprintf("%s%.2f", sign, v)
}

// balance asks a provider what is left on the account. Only some providers offer this with an ordinary API key;
// ok is false for the others.
func balance(ctx context.Context, c Conn) (cr Credit, ok bool, err error) {
	host := hostOf(c.BaseURL)
	root := strings.TrimRight(c.BaseURL, "/")
	switch {
	case host == "openrouter.ai":
		var a struct {
			Data struct {
				Total float64 `json:"total_credits"`
				Used  float64 `json:"total_usage"`
			} `json:"data"`
		}
		if rb, e := getJSON(ctx, root+"/credits", c); e == nil && json.Unmarshal(rb, &a) == nil {
			left := a.Data.Total - a.Data.Used
			return Credit{Kind: "balance", Amount: left, Text: moneyText(left, "USD") + " left", Detail: fmt.Sprintf("%s bought, %s used", moneyText(a.Data.Total, "USD"), moneyText(a.Data.Used, "USD"))}, true, nil
		}
		var k struct {
			Data struct {
				Usage     float64  `json:"usage"`
				Remaining *float64 `json:"limit_remaining"`
			} `json:"data"`
		}
		rb, e := getJSON(ctx, root+"/key", c)
		if e != nil {
			return cr, true, e
		}
		if json.Unmarshal(rb, &k) != nil || k.Data.Remaining == nil {
			return Credit{Kind: "spent", Amount: k.Data.Usage, Text: moneyText(k.Data.Usage, "USD") + " used", Detail: "used with this key, as OpenRouter reports it; this key has no limit of its own"}, true, nil
		}
		return Credit{Kind: "balance", Amount: *k.Data.Remaining, Text: moneyText(*k.Data.Remaining, "USD") + " left", Detail: "left of this key's limit"}, true, nil
	case host == "api.deepseek.com":
		var a struct {
			Infos []struct {
				Currency string `json:"currency"`
				Total    string `json:"total_balance"`
			} `json:"balance_infos"`
		}
		rb, e := getJSON(ctx, "https://api.deepseek.com/user/balance", c)
		if e != nil {
			return cr, true, e
		}
		if json.Unmarshal(rb, &a) != nil || len(a.Infos) == 0 {
			return cr, true, fmt.Errorf("the balance answer could not be read")
		}
		var parts []string
		for _, i := range a.Infos {
			v, _ := strconv.ParseFloat(i.Total, 64)
			if len(parts) == 0 {
				cr.Amount = v
			}
			parts = append(parts, moneyText(v, i.Currency))
		}
		cr.Kind, cr.Text, cr.Detail = "balance", strings.Join(parts, " + ")+" left", "balance of the DeepSeek account"
		return cr, true, nil
	}
	return cr, false, nil
}

type creditEntry struct {
	c  Credit
	at time.Time
}

var (
	creditMu    sync.Mutex
	creditCache = map[string]creditEntry{}
)

// credits returns the credit of every provider, by provider id. Answers are kept for three minutes so that the
// page can ask often without the providers being asked often.
func (a *App) credits(ctx context.Context, fresh bool) map[string]Credit {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	out := map[string]Credit{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, p := range a.setup().Providers {
		key := p.ID + "|" + p.BaseURL + "|" + strconv.Itoa(len(p.APIKey))
		creditMu.Lock()
		e, hit := creditCache[key]
		creditMu.Unlock()
		if hit && !fresh && time.Since(e.at) < 3*time.Minute {
			out[p.ID] = e.c
			continue
		}
		wg.Add(1)
		go func(p Provider) {
			defer wg.Done()
			c := a.creditOf(ctx, p)
			creditMu.Lock()
			creditCache[key] = creditEntry{c, time.Now()}
			creditMu.Unlock()
			mu.Lock()
			out[p.ID] = c
			mu.Unlock()
		}(p)
	}
	wg.Wait()
	return out
}

func (a *App) creditOf(ctx context.Context, p Provider) Credit {
	if isLocalHost(hostOf(p.BaseURL)) {
		return Credit{Kind: "local", Text: "local", Detail: "a server on your own machine or network: nothing to pay"}
	}
	c, ok, err := balance(ctx, Conn{BaseURL: p.BaseURL, APIKey: p.APIKey})
	if ok && err == nil {
		return c
	}
	// no balance from the provider: show what the agent's own runs cost with this provider's models
	var ids []any
	q := ""
	for _, m := range p.Models {
		if m.Type == "chat" {
			ids = append(ids, m.ID)
			q += ",?"
		}
	}
	var spent float64
	if len(ids) > 0 {
		since := time.Now().UTC().AddDate(0, 0, -30).Format("2006-01-02T15:04:05Z")
		a.db.QueryRow(`SELECT COALESCE(SUM(cost),0) FROM runs WHERE started_at>=? AND model IN (`+q[1:]+`)`, append([]any{since}, ids...)...).Scan(&spent)
	}
	detail := "This provider does not report remaining credit to an API key. This is what the agent's runs cost with its models in the last 30 days, at the prices set here."
	if err != nil {
		detail = "The balance could not be read (" + clip(err.Error(), 120) + "). Shown instead: what the agent's runs cost here in the last 30 days."
	}
	return Credit{Kind: "spent", Amount: spent, Text: moneyText(spent, "USD") + " spent · 30 d", Detail: detail}
}
