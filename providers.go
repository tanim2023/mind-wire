package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// A provider is one OpenAI-compatible server. Each lists the models it is used for and what those models can do.
type ModelDef struct {
	ID      string   `json:"id"`
	Type    string   `json:"type"`             // chat, embedding, image (image generation), stt (speech to text) or tts (text to speech)
	Inputs  []string `json:"inputs"`           // chat: what it reads besides text: image, audio, video, pdf
	Efforts []string `json:"efforts"`          // chat: the thinking levels it offers, e.g. low, medium, high
	Dims    int      `json:"dims"`             // embedding: vector size to ask for (0 = the model's own)
	Prefix  string   `json:"prefix"`           // embedding: text put in front of search queries
	Voice   string   `json:"voice"`            // tts: the voice to ask for (empty = the model's usual one)
	Voices  []string `json:"voices,omitempty"` // tts: voices the model is known to have, offered when choosing one
	// chat: price of one million tokens, in whatever currency the user thinks in (0 = free or unknown)
	PriceIn    float64 `json:"price_in"`
	PriceCache float64 `json:"price_cache"` // input tokens read from the provider's cache (0 = same as price_in)
	PriceOut   float64 `json:"price_out"`
}

type Provider struct {
	ID      string     `json:"id"`
	Name    string     `json:"name"`
	BaseURL string     `json:"base_url"`
	APIKey  string     `json:"api_key"`
	Models  []ModelDef `json:"models"`
}

// Choice names a model as "providerID/modelID", with the thinking level to ask for.
type Choice struct {
	Model  string `json:"model"`
	Effort string `json:"effort"`
}

// Setup is everything about models: the providers, and which model does which job.
type Setup struct {
	Providers []Provider `json:"providers"`
	Agent     Choice     `json:"agent"`
	Mindwire  Choice     `json:"mindwire"` // empty model = same as the agent
	Embedding string     `json:"embedding"`
	Image     string     `json:"image"` // image generation, optional
	STT       string     `json:"stt"`   // speech to text, optional: without it audio is transcribed on this machine
	TTS       string     `json:"tts"`   // text to speech, optional
}

// Use is a resolved choice: where to send the request and what the model can do.
type Use struct {
	Conn   Conn
	Model  string
	Effort string
	Def    ModelDef
	Name   string // provider name, for messages
	OK     bool
}

var inputKinds = []string{"image", "audio", "video", "pdf"}

func has(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func (s *Setup) find(ref, typ string) (Provider, ModelDef, bool) {
	pid, mid, _ := strings.Cut(ref, "/")
	for _, p := range s.Providers {
		if p.ID != pid {
			continue
		}
		for _, m := range p.Models {
			if m.ID == mid && m.Type == typ {
				return p, m, true
			}
		}
	}
	return Provider{}, ModelDef{}, false
}

// setup returns the current model setup. The first time, it is built from config.json.
func (a *App) setup() Setup {
	a.setupMu.Lock()
	defer a.setupMu.Unlock()
	if a.setupCache != nil {
		return *a.setupCache
	}
	var s Setup
	if json.Unmarshal([]byte(a.setting("setup", "")), &s) != nil || len(s.Providers) == 0 {
		s = a.firstSetup()
		b, _ := json.Marshal(s)
		a.setSetting("setup", string(b))
	}
	a.setupCache = &s
	return s
}

func (a *App) saveSetup(s Setup) {
	b, _ := json.Marshal(s)
	a.setSetting("setup", string(b))
	a.setupMu.Lock()
	a.setupCache = &s
	a.setupMu.Unlock()
}

// firstSetup makes one provider from the connection values this installation started with.
func (a *App) firstSetup() Setup {
	c := a.conf()
	get := func(key, def string) string { return a.setting(key, def) }
	dims, err := strconv.Atoi(get("embed_dims", ""))
	if err != nil {
		dims = c.EmbedDims
	}
	prefix := c.EmbedQueryPrefix
	a.db.QueryRow(`SELECT value FROM settings WHERE key='embed_query_prefix'`).Scan(&prefix)
	key := get("api_key", c.APIKey)
	if get("api_key_cleared", "") == "1" {
		key = ""
	}
	chat, mw, emb := get("chat_model", c.ChatModel), get("mindwire_model", c.MindwireModel), get("embed_model", c.EmbedModel)
	p := Provider{ID: "p1", Name: "Default", BaseURL: get("base_url", c.BaseURL), APIKey: key}
	p.Models = append(p.Models, ModelDef{ID: chat, Type: "chat", Inputs: []string{"image"}})
	s := Setup{Agent: Choice{Model: "p1/" + chat}, Embedding: "p1/" + emb}
	if mw != "" && mw != chat {
		p.Models = append(p.Models, ModelDef{ID: mw, Type: "chat"})
		s.Mindwire = Choice{Model: "p1/" + mw}
	}
	p.Models = append(p.Models, ModelDef{ID: emb, Type: "embedding", Dims: dims, Prefix: prefix})
	s.Providers = []Provider{p}
	a.db.Exec(`DELETE FROM settings WHERE key IN ('base_url','api_key','api_key_cleared','chat_model','mindwire_model','embed_model','embed_dims','embed_query_prefix')`)
	return s
}

// use resolves a job (agent, mindwire, embedding, image) to a provider and model.
func (a *App) use(role string) Use {
	s := a.setup()
	ch, typ := s.Agent, "chat"
	switch role {
	case "mindwire":
		if _, _, ok := s.find(s.Mindwire.Model, "chat"); ok {
			ch = s.Mindwire
		}
	case "embedding":
		ch, typ = Choice{Model: s.Embedding}, "embedding"
	case "image":
		ch, typ = Choice{Model: s.Image}, "image"
	case "stt":
		ch, typ = Choice{Model: s.STT}, "stt"
	case "tts":
		ch, typ = Choice{Model: s.TTS}, "tts"
	}
	return s.resolve(ch, typ)
}

// resolve turns a choice into where to send the request. OK is false when the model is not in the setup.
func (s *Setup) resolve(ch Choice, typ string) Use {
	p, m, ok := s.find(ch.Model, typ)
	if !ok {
		return Use{}
	}
	u := Use{Conn: Conn{BaseURL: p.BaseURL, APIKey: p.APIKey}, Model: m.ID, Def: m, Name: p.Name, OK: true}
	if has(effortsFor(m), ch.Effort) {
		u.Effort = ch.Effort
	}
	if typ == "embedding" {
		u.Conn.EmbedModel, u.Conn.EmbedDims, u.Conn.QueryPrefix = m.ID, m.Dims, m.Prefix
	}
	return u
}

// chatNames lists the chat models as "providerID/modelID", in the order of the Settings page, and gives each the
// name the agent knows it by: the model's own id, with the provider's name in front only where two providers
// have a model of the same id.
func (s *Setup) chatNames() ([]string, map[string]string) {
	var refs []string
	count := map[string]int{}
	for _, p := range s.Providers {
		for _, m := range p.Models {
			if m.Type == "chat" {
				refs = append(refs, p.ID+"/"+m.ID)
				count[m.ID]++
			}
		}
	}
	names := map[string]string{}
	for _, ref := range refs {
		p, m, _ := s.find(ref, "chat")
		if names[ref] = m.ID; count[m.ID] > 1 {
			names[ref] = p.Name + "/" + m.ID
		}
	}
	return refs, names
}

// chatRef finds the chat model a name stands for: "providerID/modelID" as it is stored, a name from chatNames,
// or a model's id alone (the first provider that has it).
func (s *Setup) chatRef(name string) (string, bool) {
	if _, _, ok := s.find(name, "chat"); ok {
		return name, true
	}
	refs, names := s.chatNames()
	for _, ref := range refs {
		if strings.EqualFold(names[ref], name) {
			return ref, true
		}
	}
	for _, ref := range refs {
		if _, id, _ := strings.Cut(ref, "/"); strings.EqualFold(id, name) {
			return ref, true
		}
	}
	return "", false
}

// pinModel checks the model chosen for a reminder and returns it as it is stored ("providerID/modelID"), with the
// thinking level if that model has it. Empty means the agent's own model at the time the reminder is due.
func (a *App) pinModel(name, effort string) (string, string, error) {
	name = strings.TrimSpace(name)
	if name == "" || strings.EqualFold(name, "default") {
		return "", "", nil
	}
	s := a.setup()
	ref, ok := s.chatRef(name)
	if !ok {
		refs, names := s.chatNames()
		var list []string
		for _, r := range refs {
			list = append(list, names[r])
		}
		return "", "", fmt.Errorf("there is no chat model named %q. The choices are: %s. Leave model out to use the agent's own model", name, strings.Join(list, ", "))
	}
	_, m, _ := s.find(ref, "chat")
	if !has(effortsFor(m), effort) {
		effort = ""
	}
	return ref, effort, nil
}

// defaultEfforts are the thinking levels offered for a chat model that has none marked in Settings, so a level
// can always be chosen. A server that does not accept the chosen one is asked again without it (chatStream).
var defaultEfforts = []string{"low", "medium", "high"}

// effortsFor gives the thinking levels that can be chosen for a model: the ones marked on it, or the usual three.
func effortsFor(m ModelDef) []string {
	if m.Type != "chat" {
		return []string{}
	}
	if len(m.Efforts) > 0 {
		return m.Efforts
	}
	return defaultEfforts
}

// conn is where embeddings are made.
func (a *App) conn() Conn { return a.use("embedding").Conn }

func (c Conn) embedSig() string { return c.EmbedModel + "|" + strconv.Itoa(c.EmbedDims) }

func (a *App) chatModel() string { return a.use("agent").Model }

// ---------- what a file is, and whether the agent's model can take it ----------

func fileKind(mime, name string) string {
	switch {
	case strings.HasPrefix(mime, "image/") && mime != "image/svg+xml":
		return "image"
	case strings.HasPrefix(mime, "audio/") || strings.HasPrefix(name, "voice"):
		return "audio"
	case strings.HasPrefix(mime, "video/"):
		return "video"
	case mime == "application/pdf":
		return "pdf"
	}
	return "file"
}

// accepts says whether a file can be given to the agent with its current model. Images and video need a model
// that reads them. Audio without such a model is transcribed on this machine. Any other document is saved in the
// workspace, where the agent works on it with the shell.
func (a *App) accepts(f *Attachment) error {
	u := a.use("agent")
	if k := fileKind(f.Mime, f.Name); (k == "image" || k == "video") && !has(u.Def.Inputs, k) {
		return fmt.Errorf("%s was not accepted: the agent's model (%s) cannot read %s files. Choose a model that does, or mark this one as reading %ss, in Settings", f.Name, u.Model, k, k)
	}
	return nil
}

// native reports whether the model is given this file directly (as opposed to a path in the workspace).
func native(u Use, f Attachment) bool {
	k := fileKind(f.Mime, f.Name)
	if !has(u.Def.Inputs, k) {
		return false
	}
	switch k {
	case "image":
		return f.Size <= 8<<20
	case "audio":
		return audioFormat(f) != "" && f.Size <= 20<<20
	case "video", "pdf":
		return f.Size <= 20<<20
	}
	return false
}

func audioFormat(f Attachment) string {
	switch {
	case f.Mime == "audio/mpeg" || strings.HasSuffix(strings.ToLower(f.Name), ".mp3"):
		return "mp3"
	case f.Mime == "audio/wav" || f.Mime == "audio/x-wav" || strings.HasSuffix(strings.ToLower(f.Name), ".wav"):
		return "wav"
	}
	return ""
}

// mediaParts builds the multi-part user message: the text, then each file in the form OpenAI-compatible servers expect.
func mediaParts(text string, files []Attachment) []any {
	parts := []any{map[string]any{"type": "text", "text": text}}
	for _, f := range files {
		b, err := os.ReadFile(f.Path)
		if err != nil {
			continue
		}
		data := base64.StdEncoding.EncodeToString(b)
		switch fileKind(f.Mime, f.Name) {
		case "image":
			parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:" + f.Mime + ";base64," + data}})
		case "audio":
			parts = append(parts, map[string]any{"type": "input_audio", "input_audio": map[string]any{"data": data, "format": audioFormat(f)}})
		case "video":
			parts = append(parts, map[string]any{"type": "video_url", "video_url": map[string]any{"url": "data:" + f.Mime + ";base64," + data}})
		case "pdf":
			parts = append(parts, map[string]any{"type": "file", "file": map[string]any{"filename": f.Name, "file_data": "data:application/pdf;base64," + data}})
		}
	}
	return parts
}

// ---------- image generation ----------

const imageSkillTitle = "Generate an image"
const imageSkillBody = "Ask the image model through the agent's own API: `curl -s -X POST \"$MW_URL/api/image\" -H 'Content-Type: application/json' -H \"Authorization: Bearer $MW_KEY\" -d '{\"prompt\":\"a red fox in the snow, watercolour\",\"name\":\"fox\"}'`. Optional: \"size\" such as \"1024x1024\". The picture is saved in outbox/ (so it is delivered with your answer) and the reply gives its path. Write the prompt in detail: subject, style, light, composition. If the reply says no image model is set, tell the user to choose one in Settings."

// generateImage asks the image model for one picture and saves it in the outbox, from where it is sent with the answer.
func (a *App) generateImage(ctx context.Context, prompt, size, name string) (string, error) {
	u := a.use("image")
	if !u.OK {
		return "", fmt.Errorf("no image generation model is set. Choose one in Settings")
	}
	if strings.TrimSpace(prompt) == "" {
		return "", fmt.Errorf("prompt is required")
	}
	body := map[string]any{"model": u.Model, "prompt": prompt, "n": 1}
	if size != "" {
		body["size"] = size
	}
	var out struct {
		Data []struct {
			B64 string `json:"b64_json"`
			URL string `json:"url"`
		} `json:"data"`
	}
	if err := a.llm.post(ctx, u.Conn, "/images/generations", body, &out); err != nil {
		return "", err
	}
	if len(out.Data) == 0 {
		return "", fmt.Errorf("the image model returned no picture")
	}
	var img []byte
	if d := out.Data[0]; d.B64 != "" {
		var err error
		if img, err = base64.StdEncoding.DecodeString(d.B64); err != nil {
			return "", fmt.Errorf("the image model returned unreadable data")
		}
	} else {
		req, err := http.NewRequestWithContext(ctx, "GET", d.URL, nil)
		if err != nil {
			return "", err
		}
		resp, err := (&http.Client{Timeout: 5 * time.Minute}).Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		if img, err = io.ReadAll(io.LimitReader(resp.Body, 50<<20)); err != nil || resp.StatusCode != 200 {
			return "", fmt.Errorf("could not download the generated picture (http %d)", resp.StatusCode)
		}
	}
	ext := ".png"
	if bytes.HasPrefix(img, []byte{0xff, 0xd8}) {
		ext = ".jpg"
	} else if len(img) > 12 && string(img[8:12]) == "WEBP" {
		ext = ".webp"
	}
	name = strings.Trim(unsafeName.ReplaceAllString(strings.TrimSuffix(filepath.Base(name), filepath.Ext(name)), "_"), "._")
	if name == "" {
		name = "image-" + time.Now().Format("150405")
	}
	dir := filepath.Join(a.conf().Workspace, "outbox")
	os.MkdirAll(dir, 0o755)
	if err := os.WriteFile(filepath.Join(dir, name+ext), img, 0o644); err != nil {
		return "", err
	}
	return "outbox/" + name + ext, nil
}

// imageSkill makes sure the agent knows how to generate images once an image model is chosen.
func (a *App) imageSkill() {
	var n int
	a.db.QueryRow(`SELECT COUNT(*) FROM nodes WHERE kind='skill' AND title=?`, imageSkillTitle).Scan(&n)
	if n == 0 && a.use("image").OK {
		a.mem.Add(context.Background(), "skill", imageSkillTitle, imageSkillBody, `{"source":"starter"}`, 0, "system")
	}
}

// ---------- reading and saving the setup from the web page ----------

// setupView is the setup as the page sees it: keys are never sent, only whether one is saved.
func (a *App) setupView() map[string]any {
	s := a.setup()
	provs := []map[string]any{}
	for _, p := range s.Providers {
		models := p.Models
		if models == nil {
			models = []ModelDef{}
		}
		for i := range models {
			if models[i].Inputs == nil {
				models[i].Inputs = []string{}
			}
			if models[i].Efforts == nil {
				models[i].Efforts = []string{}
			}
		}
		provs = append(provs, map[string]any{"id": p.ID, "name": p.Name, "base_url": p.BaseURL, "key_set": p.APIKey != "", "api_key": "", "api_key_clear": false, "models": models})
	}
	u := a.use("agent")
	inputs := u.Def.Inputs
	if inputs == nil {
		inputs = []string{}
	}
	return map[string]any{"providers": provs, "agent": s.Agent, "mindwire": s.Mindwire, "embedding": s.Embedding, "image": s.Image, "stt": s.STT, "tts": s.TTS,
		"agent_inputs": inputs, "agent_efforts": effortsFor(u.Def), "default_efforts": defaultEfforts, "reembed": a.reembedInfo()}
}

// applySetup checks a setup sent by the page and saves it. A changed embedding model is tried first, and every
// memory is embedded again afterwards.
func (a *App) applySetup(ctx context.Context, raw []byte) error {
	var in struct {
		Providers []struct {
			Provider
			KeyClear bool `json:"api_key_clear"`
		} `json:"providers"`
		Agent     Choice `json:"agent"`
		Mindwire  Choice `json:"mindwire"`
		Embedding string `json:"embedding"`
		Image     string `json:"image"`
		STT       string `json:"stt"`
		TTS       string `json:"tts"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return fmt.Errorf("the settings could not be read: %v", err)
	}
	old := a.setup()
	oldKey := map[string]string{}
	for _, p := range old.Providers {
		oldKey[p.ID] = p.APIKey
	}
	s := Setup{Agent: in.Agent, Mindwire: in.Mindwire, Embedding: in.Embedding, Image: in.Image, STT: in.STT, TTS: in.TTS}
	seen := map[string]bool{}
	for i, ip := range in.Providers {
		p := ip.Provider
		p.Name, p.BaseURL, p.APIKey = strings.TrimSpace(p.Name), strings.TrimRight(strings.TrimSpace(p.BaseURL), "/"), strings.TrimSpace(p.APIKey)
		if p.ID == "" || seen[p.ID] || strings.Contains(p.ID, "/") {
			p.ID = fmt.Sprintf("p%d", time.Now().UnixNano()%1e9+int64(i))
		}
		seen[p.ID] = true
		if p.Name == "" {
			p.Name = fmt.Sprintf("Provider %d", i+1)
		}
		if !strings.HasPrefix(p.BaseURL, "http://") && !strings.HasPrefix(p.BaseURL, "https://") {
			return fmt.Errorf("%s: the base URL must start with http:// or https://", p.Name)
		}
		if p.APIKey == "" && !ip.KeyClear {
			p.APIKey = oldKey[p.ID] // a blank key field keeps the saved key
		}
		var models []ModelDef
		ids := map[string]bool{}
		for _, m := range p.Models {
			m.ID = strings.TrimSpace(m.ID)
			if m.ID == "" {
				continue
			}
			if !has(modelTypes, m.Type) {
				m.Type = "chat"
			}
			if ids[m.Type+"/"+m.ID] {
				return fmt.Errorf("%s: the model %s is listed twice", p.Name, m.ID)
			}
			ids[m.Type+"/"+m.ID] = true
			var inputs, efforts []string
			if m.Type == "chat" {
				for _, k := range inputKinds {
					if has(m.Inputs, k) {
						inputs = append(inputs, k)
					}
				}
				for _, e := range m.Efforts {
					if e = strings.ToLower(strings.TrimSpace(e)); e != "" && !has(efforts, e) {
						efforts = append(efforts, e)
					}
				}
			}
			m.Inputs, m.Efforts, m.Dims = inputs, efforts, max(m.Dims, 0)
			m.PriceIn, m.PriceOut, m.PriceCache = max(m.PriceIn, 0), max(m.PriceOut, 0), max(m.PriceCache, 0)
			if m.Type != "chat" {
				m.PriceIn, m.PriceOut, m.PriceCache = 0, 0, 0
			}
			if m.Type != "embedding" {
				m.Dims, m.Prefix = 0, ""
			}
			if m.Voice = strings.TrimSpace(m.Voice); m.Type != "tts" {
				m.Voice, m.Voices = "", nil
			}
			models = append(models, m)
		}
		p.Models = models
		s.Providers = append(s.Providers, p)
	}
	if len(s.Providers) == 0 {
		return fmt.Errorf("add at least one provider")
	}
	if _, _, ok := s.find(s.Agent.Model, "chat"); !ok {
		return fmt.Errorf("choose a chat model for the agent")
	}
	if _, _, ok := s.find(s.Mindwire.Model, "chat"); !ok {
		s.Mindwire = Choice{}
	}
	ep, em, ok := s.find(s.Embedding, "embedding")
	if !ok {
		return fmt.Errorf("choose an embedding model: memory search needs one")
	}
	if _, _, ok := s.find(s.Image, "image"); !ok {
		s.Image = ""
	}
	if _, _, ok := s.find(s.STT, "stt"); !ok {
		s.STT = ""
	}
	if _, _, ok := s.find(s.TTS, "tts"); !ok {
		s.TTS = ""
	}
	nc := Conn{BaseURL: ep.BaseURL, APIKey: ep.APIKey, EmbedModel: em.ID, EmbedDims: em.Dims, QueryPrefix: em.Prefix}
	if oc := a.conn(); nc.BaseURL != oc.BaseURL || nc.APIKey != oc.APIKey || nc.embedSig() != oc.embedSig() {
		tctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		_, err := a.llm.EmbedWith(tctx, nc, []string{"connection test"})
		cancel()
		if err != nil {
			return fmt.Errorf("nothing was saved. The embedding model did not answer:\n%v", err)
		}
	}
	a.saveSetup(s)
	if nc.embedSig() != a.setting("embedded_with", "") {
		go a.reembedAll()
	}
	a.imageSkill()
	a.speechSkill()
	return nil
}

// setRole changes the model or thinking level of the agent or of mind-wire, from the chat bar.
func (a *App) setRole(role, model, effort string) error {
	s := a.setup()
	if _, _, ok := s.find(model, "chat"); !ok && !(role == "mindwire" && model == "") {
		return fmt.Errorf("unknown chat model")
	}
	if role == "mindwire" {
		s.Mindwire = Choice{Model: model, Effort: effort}
	} else {
		s.Agent = Choice{Model: model, Effort: effort}
	}
	a.saveSetup(s)
	return nil
}
