package main

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Speech in both directions, with the model chosen for the job in Settings:
//
//   - any OpenAI-compatible server (OpenAI, OpenRouter, DeepInfra, a local Kokoro or Whisper server …) is asked at
//     /audio/speech and /audio/transcriptions;
//   - Google's Gemini has no such endpoints, so it is asked through its own API;
//   - DeepInfra's own routes are tried when its OpenAI-style one does not know the model.
//
// Providers differ in the audio formats they give, so a format that is refused is asked for again in another one.

const (
	deepinfraHost = "api.deepinfra.com"
	maxSpeechText = 4000 // characters read aloud from one answer; the rest stays on screen
)

var geminiHost = "generativelanguage.googleapis.com" // a variable so that a test can stand in for it

// Audio is speech as it came back from a model.
type Audio struct {
	Data []byte
	Ext  string // ".mp3", ".wav", ".ogg", ".flac"
	Mime string
}

// ---------- voices ----------

var voiceSets = []struct {
	re     *regexp.Regexp
	voices []string
}{
	{regexp.MustCompile(`(?i)gemini`), strings.Fields("Kore Puck Zephyr Charon Fenrir Leda Orus Aoede Callirrhoe Autonoe Enceladus Iapetus Umbriel Algieba Despina Erinome Algenib Rasalgethi Laomedeia Achernar Alnilam Schedar Gacrux Pulcherrima Achird Zubenelgenubi Vindemiatrix Sadachbia Sadaltager Sulafat")},
	{regexp.MustCompile(`(?i)kokoro`), strings.Fields("af_bella af_heart af_nicole af_sarah af_sky am_adam am_michael bf_emma bf_isabella bm_george bm_lewis")},
	{regexp.MustCompile(`(?i)orpheus`), strings.Fields("tara leah jess leo dan mia zac zoe")},
	{regexp.MustCompile(`(?i)voxtral`), strings.Fields("en_paul_neutral en_paul_happy")},
	{regexp.MustCompile(`(?i)(^|/)(tts-1|gpt-4o|gpt-)`), strings.Fields("alloy ash coral echo fable onyx nova sage shimmer")},
}

// knownVoices lists voices a model is known to have, going by its name. The first is used when none is chosen.
func knownVoices(model string) []string {
	for _, s := range voiceSets {
		if s.re.MatchString(model) {
			return s.voices
		}
	}
	return nil
}

func defaultVoice(model string) string {
	if v := knownVoices(model); len(v) > 0 {
		return v[0]
	}
	if regexp.MustCompile(`(?i)chatterbox|seed|heygen|fish|assembly|speechify|qwen`).MatchString(model) {
		return "" // these speak without being given a voice
	}
	return "alloy"
}

// ---------- text that can be read aloud ----------

var (
	spFence  = regexp.MustCompile("(?s)```.*?(```|$)")
	spTable  = regexp.MustCompile(`(?m)(^[ \t]*\|.*\|[ \t]*$\n?)+`)
	spSkips  = regexp.MustCompile(`(?:\s*` + spSkipMark + `)+\s*`)
	spImage  = regexp.MustCompile(`!\[[^\]]*\]\([^)]*\)`)
	spLink   = regexp.MustCompile(`\[([^\]]+)\]\([^)]*\)`)
	spURL    = regexp.MustCompile(`https?://\S+`)
	spHead   = regexp.MustCompile(`(?m)^\s{0,3}(#{1,6}|>+|[-*+•]|\d+[.)])\s+`)
	spRule   = regexp.MustCompile(`(?m)^\s*([-*_]\s*){3,}$`)
	spMark   = regexp.MustCompile("[*_`~]+")
	spSpaces = regexp.MustCompile(`[ \t]+`)
	spLines  = regexp.MustCompile(`\s*\n\s*`)
)

// spokenSkip is said in place of a code block or a table: the listener is told there is something to look at.
const (
	spokenSkip = "Please check the text for this part."
	spSkipMark = "\x00" // stands for it until the markup is gone, so the sentence itself is not touched
)

// speakable turns a chat answer into text worth listening to: no links or markup, a short sentence in place of
// each code block and table, and not longer than a few minutes of speech.
func speakable(text string) string {
	text = spFence.ReplaceAllString(text, "\n"+spSkipMark+"\n")
	text = spTable.ReplaceAllString(text, spSkipMark+"\n")
	text = spImage.ReplaceAllString(text, "")
	text = spLink.ReplaceAllString(text, "$1")
	text = spURL.ReplaceAllString(text, "")
	text = spRule.ReplaceAllString(text, "")
	text = spHead.ReplaceAllString(text, "")
	text = spMark.ReplaceAllString(text, "")
	text = spSkips.ReplaceAllString(text, "\n"+spokenSkip+"\n") // blocks that follow each other are announced once
	text = spSpaces.ReplaceAllString(text, " ")
	text = strings.TrimSpace(spLines.ReplaceAllString(text, "\n"))
	if r := []rune(text); len(r) > maxSpeechText {
		cut := string(r[:maxSpeechText])
		if i := strings.LastIndexAny(cut, ".!?\n。؟।"); i > maxSpeechText/2 { // stop at the end of a sentence
			cut = cut[:i+1]
		}
		text = strings.TrimSpace(cut)
	}
	return text
}

// ---------- audio bytes ----------

// wavFrom puts a WAV header in front of raw 16-bit mono samples, which is how some models answer.
func wavFrom(pcm []byte, rate int) []byte {
	if rate <= 0 {
		rate = 24000
	}
	var b bytes.Buffer
	b.WriteString("RIFF")
	binary.Write(&b, binary.LittleEndian, uint32(36+len(pcm)))
	b.WriteString("WAVEfmt ")
	binary.Write(&b, binary.LittleEndian, uint32(16))
	binary.Write(&b, binary.LittleEndian, uint16(1)) // PCM
	binary.Write(&b, binary.LittleEndian, uint16(1)) // mono
	binary.Write(&b, binary.LittleEndian, uint32(rate))
	binary.Write(&b, binary.LittleEndian, uint32(rate*2))
	binary.Write(&b, binary.LittleEndian, uint16(2))
	binary.Write(&b, binary.LittleEndian, uint16(16))
	b.WriteString("data")
	binary.Write(&b, binary.LittleEndian, uint32(len(pcm)))
	b.Write(pcm)
	return b.Bytes()
}

var rateIn = regexp.MustCompile(`rate=(\d+)`)

// audioOf names the format of audio bytes by how they begin. Bytes with no known beginning are raw samples when
// the server said so (or when that is what was asked for), and are then given a WAV header.
func audioOf(b []byte, mime string, askedPCM bool) (Audio, error) {
	if len(b) < 16 {
		return Audio{}, fmt.Errorf("the text-to-speech model returned no audio")
	}
	mime = strings.ToLower(mime)
	switch {
	case bytes.HasPrefix(b, []byte("RIFF")):
		return Audio{b, ".wav", "audio/wav"}, nil
	case bytes.HasPrefix(b, []byte("OggS")):
		return Audio{b, ".ogg", "audio/ogg"}, nil
	case bytes.HasPrefix(b, []byte("fLaC")):
		return Audio{b, ".flac", "audio/flac"}, nil
	case bytes.HasPrefix(b, []byte("ID3")), b[0] == 0xFF && b[1]&0xE0 == 0xE0 && !askedPCM && !strings.Contains(mime, "pcm") && !strings.Contains(mime, "l16"):
		return Audio{b, ".mp3", "audio/mpeg"}, nil
	case askedPCM || strings.Contains(mime, "pcm") || strings.Contains(mime, "l16"):
		rate := 24000
		if m := rateIn.FindStringSubmatch(mime); m != nil {
			rate, _ = strconv.Atoi(m[1])
		}
		return Audio{wavFrom(b, rate), ".wav", "audio/wav"}, nil
	}
	return Audio{b, ".mp3", "audio/mpeg"}, nil
}

// findAudio looks through a JSON answer for the audio in it. The providers nest it differently (Gemini:
// inlineData{mimeType,data} or {type:"audio",data}; others: {"audio": "..."}), so this goes by the shape.
func findAudio(v any) (data, mime string) {
	switch x := v.(type) {
	case map[string]any:
		d, _ := x["data"].(string)
		t, _ := x["type"].(string)
		mt, _ := x["mimeType"].(string)
		if mt == "" {
			mt, _ = x["mime_type"].(string)
		}
		if mt == "" {
			mt, _ = x["media_type"].(string)
		}
		if len(d) > 64 && (t == "audio" || strings.HasPrefix(strings.ToLower(mt), "audio/")) {
			return d, mt
		}
		if s, _ := x["audio"].(string); len(s) > 64 {
			return s, mt
		}
		for _, c := range x {
			if d, m := findAudio(c); d != "" {
				return d, m
			}
		}
	case []any:
		for _, c := range x {
			if d, m := findAudio(c); d != "" {
				return d, m
			}
		}
	}
	return "", ""
}

// audioFromJSON reads audio that came wrapped in JSON as base64 or as a data: URL.
func audioFromJSON(rb []byte, askedPCM bool) (Audio, error) {
	var v any
	if json.Unmarshal(rb, &v) != nil {
		return Audio{}, fmt.Errorf("the answer could not be read: %s", clip(string(rb), 200))
	}
	d, mime := findAudio(v)
	if d == "" {
		return Audio{}, fmt.Errorf("the answer has no audio in it: %s", clip(string(rb), 200))
	}
	if strings.HasPrefix(d, "data:") {
		if i := strings.Index(d, ","); i > 0 {
			if mime == "" {
				mime = strings.TrimSuffix(strings.TrimPrefix(d[:i], "data:"), ";base64")
			}
			d = d[i+1:]
		}
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(d))
	if err != nil {
		if raw, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(strings.TrimSpace(d), "=")); err != nil {
			return Audio{}, fmt.Errorf("the audio in the answer could not be decoded")
		}
	}
	return audioOf(raw, mime, askedPCM)
}

// ---------- requests ----------

// speechPost sends JSON and returns the status, the content type and the body. Gemini's own API wants the key in
// its own header.
func speechPost(ctx context.Context, u string, c Conn, body any) (int, string, []byte, error) {
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, "POST", u, bytes.NewReader(b))
	if err != nil {
		return 0, "", nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if hostOf(u) == geminiHost {
		if c.APIKey != "" {
			req.Header.Set("x-goog-api-key", c.APIKey)
		}
	} else {
		setAuth(req, c)
	}
	resp, err := httpc.Do(req)
	if err != nil {
		return 0, "", nil, err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 100<<20))
	return resp.StatusCode, resp.Header.Get("Content-Type"), rb, nil
}

func geminiRoot(base string) string {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return "https://" + geminiHost + "/v1beta"
	}
	return u.Scheme + "://" + u.Host + "/v1beta"
}

func geminiModel(id string) string {
	return strings.TrimPrefix(strings.TrimPrefix(id, "models/"), "google/")
}

// ---------- text to speech ----------

// synth asks the text-to-speech model to read a text. want is the format hoped for: "mp3" for the web page,
// "opus" for a Telegram voice message. What comes back may be another format: see Audio.Ext.
func synth(ctx context.Context, u Use, text, voice, want string) (Audio, error) {
	if voice == "" {
		voice = u.Def.Voice
	}
	if voice == "" {
		voice = defaultVoice(u.Model)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	host := hostOf(u.Conn.BaseURL)
	if host == geminiHost {
		return geminiSpeak(ctx, u, text, voice)
	}
	base := strings.TrimRight(u.Conn.BaseURL, "/")
	urls := []string{base + "/audio/speech"}
	if host == deepinfraHost && base != "https://"+deepinfraHost+"/v1" {
		urls = append(urls, "https://"+deepinfraHost+"/v1/audio/speech")
	}
	var formats []string
	for _, f := range []string{want, "mp3", "wav", "pcm"} {
		if f != "" && !has(formats, f) {
			formats = append(formats, f)
		}
	}
	var last error
	for _, target := range urls {
		for _, f := range formats {
			body := map[string]any{"model": u.Model, "input": text, "response_format": f}
			if voice != "" {
				body["voice"] = voice
			}
			st, ct, rb, err := speechPost(ctx, target, u.Conn, body)
			if err != nil {
				return Audio{}, err
			}
			if st == 200 {
				if strings.Contains(ct, "json") {
					return audioFromJSON(rb, f == "pcm")
				}
				return audioOf(rb, ct, f == "pcm")
			}
			last = fmt.Errorf("the text-to-speech model %s answered http %d: %s", u.Model, st, clip(string(rb), 300))
			if st == 404 || st == 405 {
				break // this address does not exist here: try the next one
			}
			// a format this model does not give (Gemini through OpenRouter has no mp3, for one): ask for the next
			if (st == 400 || st == 422) && strings.Contains(strings.ToLower(string(rb)), "format") {
				continue
			}
			return Audio{}, last
		}
	}
	if host == deepinfraHost { // DeepInfra's own route knows every speech model it hosts
		st, ct, rb, err := speechPost(ctx, "https://"+deepinfraHost+"/v1/inference/"+u.Model, u.Conn, map[string]any{"text": text})
		if err != nil {
			return Audio{}, err
		}
		if st == 200 {
			if strings.Contains(ct, "json") {
				return audioFromJSON(rb, false)
			}
			return audioOf(rb, ct, false)
		}
		last = fmt.Errorf("the text-to-speech model %s answered http %d: %s", u.Model, st, clip(string(rb), 300))
	}
	return Audio{}, last
}

// geminiSpeak uses Gemini's own API: first the Interactions API its documentation describes now, then
// generateContent, which older speech models answer on.
func geminiSpeak(ctx context.Context, u Use, text, voice string) (Audio, error) {
	root, model := geminiRoot(u.Conn.BaseURL), geminiModel(u.Model)
	if voice == "" {
		voice = "Kore"
	}
	st, _, rb, err := speechPost(ctx, root+"/interactions", u.Conn, map[string]any{
		"model":             model,
		"input":             []any{map[string]any{"type": "user_input", "content": []any{map[string]any{"type": "text", "text": text}}}},
		"response_format":   map[string]any{"type": "audio"},
		"generation_config": map[string]any{"speech_config": []any{map[string]any{"voice": voice}}},
	})
	if err != nil {
		return Audio{}, err
	}
	if st == 200 {
		if a, err := audioFromJSON(rb, true); err == nil {
			return a, nil
		}
	}
	first := fmt.Sprintf("http %d: %s", st, clip(string(rb), 200))
	if st == 401 || st == 403 || st == 429 {
		return Audio{}, fmt.Errorf("the text-to-speech model %s answered %s", u.Model, first)
	}
	st, _, rb, err = speechPost(ctx, root+"/models/"+model+":generateContent", u.Conn, map[string]any{
		"contents": []any{map[string]any{"parts": []any{map[string]any{"text": text}}}},
		"generationConfig": map[string]any{
			"responseModalities": []string{"AUDIO"},
			"speechConfig":       map[string]any{"voiceConfig": map[string]any{"prebuiltVoiceConfig": map[string]any{"voiceName": voice}}},
		},
	})
	if err != nil {
		return Audio{}, err
	}
	if st != 200 {
		return Audio{}, fmt.Errorf("the text-to-speech model %s answered http %d: %s (and before that, on the Interactions API, %s)", u.Model, st, clip(string(rb), 200), first)
	}
	return audioFromJSON(rb, true)
}

// toOpus turns audio into the OGG/Opus that Telegram shows as a voice message. It needs ffmpeg; without it the
// audio stays as it is and is sent as an ordinary audio file.
func toOpus(ctx context.Context, src string) (string, bool) {
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		return "", false
	}
	dst := strings.TrimSuffix(src, filepath.Ext(src)) + ".voice.ogg"
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, ff, "-y", "-loglevel", "error", "-i", src, "-vn", "-ac", "1", "-c:a", "libopus", "-b:a", "32k", dst)
	if out, err := cmd.CombinedOutput(); err != nil {
		log.Printf("ffmpeg could not make a voice message: %v: %s", err, clip(string(out), 200))
		os.Remove(dst)
		return "", false
	}
	return dst, true
}

var speechMu sync.Mutex

// say reads a chat answer aloud and returns the audio file. The same text with the same voice is made once and
// kept in the data folder for a week, so pressing Listen again costs nothing.
func (a *App) say(ctx context.Context, text, voice, want string) (Attachment, error) {
	u := a.use("tts")
	if !u.OK {
		return Attachment{}, fmt.Errorf("no text-to-speech model is set. Choose one in Settings")
	}
	if text = speakable(text); text == "" {
		return Attachment{}, fmt.Errorf("there is nothing to read aloud in this message")
	}
	if want == "" {
		want = "mp3"
	}
	dir := filepath.Join(a.conf().DataDir, "speech")
	os.MkdirAll(dir, 0o755)
	sum := sha1.Sum([]byte(u.Conn.BaseURL + "\n" + u.Model + "\n" + voice + "|" + u.Def.Voice + "\n" + want + "\n" + text))
	key := filepath.Join(dir, hex.EncodeToString(sum[:10]))
	speechMu.Lock() // one at a time: a second request for the same text then finds the first one's file
	defer speechMu.Unlock()
	found := func() (Attachment, bool) {
		for _, ext := range []string{".voice.ogg", ".ogg", ".mp3", ".wav", ".flac"} {
			if st, err := os.Stat(key + ext); err == nil && st.Size() > 0 {
				mime := map[string]string{".ogg": "audio/ogg", ".mp3": "audio/mpeg", ".wav": "audio/wav", ".flac": "audio/flac"}[filepath.Ext(ext)]
				return Attachment{Path: key + ext, Name: "answer" + filepath.Ext(ext), Mime: mime, Size: st.Size()}, true
			}
		}
		return Attachment{}, false
	}
	if f, ok := found(); ok {
		return f, nil
	}
	au, err := synth(ctx, u, text, voice, want)
	if err != nil {
		return Attachment{}, err
	}
	path := key + au.Ext
	if err := os.WriteFile(path, au.Data, 0o644); err != nil {
		return Attachment{}, err
	}
	if want == "opus" && au.Ext != ".ogg" {
		if _, ok := toOpus(ctx, path); ok {
			os.Remove(path)
		}
	}
	if old, _ := filepath.Glob(filepath.Join(dir, "*")); len(old) > 0 { // forget audio nobody asked for in a week
		for _, p := range old {
			if st, err := os.Stat(p); err == nil && time.Since(st.ModTime()) > 7*24*time.Hour {
				os.Remove(p)
			}
		}
	}
	f, _ := found()
	return f, nil
}

const speechSkillTitle = "Speak: turn text into an audio file"
const speechSkillBody = "Ask the text-to-speech model through the agent's own API: `curl -s -X POST \"$MW_URL/api/speech\" -H 'Content-Type: application/json' -H \"Authorization: Bearer $MW_KEY\" -d '{\"text\":\"Good morning. Here is your summary.\",\"name\":\"summary\"}'`. Optional: \"voice\". The audio is saved in outbox/ (so it is delivered with your answer) and the reply gives its path. Use it when the user asks to hear something or asks for a voice message. If the reply says no text-to-speech model is set, tell the user to choose one in Settings."

// speak asks the text-to-speech model to read a text exactly as given and saves the audio in the outbox. The
// agent calls this itself (see the skill above) when the user asks for an audio file.
func (a *App) speak(ctx context.Context, text, voice, name string) (string, error) {
	u := a.use("tts")
	if !u.OK {
		return "", fmt.Errorf("no text-to-speech model is set. Choose one in Settings")
	}
	if strings.TrimSpace(text) == "" {
		return "", fmt.Errorf("text is required")
	}
	au, err := synth(ctx, u, text, voice, "mp3")
	if err != nil {
		return "", err
	}
	name = strings.Trim(unsafeName.ReplaceAllString(strings.TrimSuffix(filepath.Base(name), filepath.Ext(name)), "_"), "._")
	if name == "" {
		name = "speech-" + time.Now().Format("150405")
	}
	dir := filepath.Join(a.conf().Workspace, "outbox")
	os.MkdirAll(dir, 0o755)
	if err := os.WriteFile(filepath.Join(dir, name+au.Ext), au.Data, 0o644); err != nil {
		return "", err
	}
	return "outbox/" + name + au.Ext, nil
}

// speechSkill makes sure the agent knows how to speak once a text-to-speech model is chosen.
func (a *App) speechSkill() {
	var n int
	a.db.QueryRow(`SELECT COUNT(*) FROM nodes WHERE kind='skill' AND title=?`, speechSkillTitle).Scan(&n)
	if n == 0 && a.use("tts").OK {
		a.mem.Add(context.Background(), "skill", speechSkillTitle, speechSkillBody, `{"source":"starter"}`, 0, "system")
	}
}

// ---------- speech to text ----------

var audioMimes = map[string]string{".ogg": "audio/ogg", ".oga": "audio/ogg", ".opus": "audio/ogg", ".mp3": "audio/mp3", ".wav": "audio/wav",
	".m4a": "audio/m4a", ".mp4": "audio/m4a", ".aac": "audio/aac", ".flac": "audio/flac", ".webm": "audio/webm", ".aiff": "audio/aiff"}

// transcribeRemote sends an audio file to the speech-to-text model chosen in Settings.
func (a *App) transcribeRemote(ctx context.Context, u Use, path string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	host := hostOf(u.Conn.BaseURL)
	if host == geminiHost {
		return geminiTranscribe(ctx, u, path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	name := filepath.Base(path)
	if filepath.Ext(name) == "" || strings.HasSuffix(name, ".oga") { // Telegram voice notes: servers go by the extension
		name = strings.TrimSuffix(name, ".oga") + ".ogg"
	}
	base := strings.TrimRight(u.Conn.BaseURL, "/")
	urls := []string{base + "/audio/transcriptions"}
	if host == deepinfraHost && base != "https://"+deepinfraHost+"/v1" {
		urls = append(urls, "https://"+deepinfraHost+"/v1/audio/transcriptions")
	}
	var last error
	for _, target := range urls {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		mw.WriteField("model", u.Model)
		part, _ := mw.CreateFormFile("file", name)
		part.Write(raw)
		mw.Close()
		req, err := http.NewRequestWithContext(ctx, "POST", target, &body)
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", mw.FormDataContentType())
		setAuth(req, u.Conn)
		resp, err := httpc.Do(req)
		if err != nil {
			return "", err
		}
		rb, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if resp.StatusCode == 404 || resp.StatusCode == 405 {
			last = fmt.Errorf("http %d: %s", resp.StatusCode, clip(string(rb), 300))
			continue
		}
		if resp.StatusCode != 200 {
			return "", fmt.Errorf("http %d: %s", resp.StatusCode, clip(string(rb), 300))
		}
		var out struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(rb, &out) != nil || strings.TrimSpace(out.Text) == "" {
			return "", fmt.Errorf("no speech recognised")
		}
		return strings.TrimSpace(out.Text), nil
	}
	return "", last
}

const transcribeAsk = "Generate a transcript of the speech in this audio. Reply with the transcript only, in the language that is spoken, with no comments."

// findText collects the text of a Gemini answer: candidates[].content.parts[].text on generateContent,
// steps[].content[]{type:"text"} on the Interactions API.
func findText(v any) string {
	var out []string
	var walk func(v any, in bool)
	walk = func(v any, in bool) {
		switch x := v.(type) {
		case map[string]any:
			if t, ok := x["text"].(string); ok && in && x["thought"] != true {
				out = append(out, t)
			}
			for k, c := range x {
				walk(c, in || k == "candidates" || k == "steps" || k == "outputs")
			}
		case []any:
			for _, c := range x {
				walk(c, in)
			}
		}
	}
	walk(v, false)
	return strings.TrimSpace(strings.Join(out, ""))
}

// geminiTranscribe gives the audio to a Gemini model that listens, and asks it for the words.
func geminiTranscribe(ctx context.Context, u Use, path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if len(raw) > 14<<20 {
		return "", fmt.Errorf("the audio is %s: Gemini takes about 14 MB at most this way", sizeText(int64(len(raw))))
	}
	mime := audioMimes[strings.ToLower(filepath.Ext(path))]
	if mime == "" {
		mime = "audio/ogg"
	}
	root, model, data := geminiRoot(u.Conn.BaseURL), geminiModel(u.Model), base64.StdEncoding.EncodeToString(raw)
	read := func(st int, rb []byte) (string, error) {
		if st != 200 {
			return "", fmt.Errorf("http %d: %s", st, clip(string(rb), 300))
		}
		var v any
		json.Unmarshal(rb, &v)
		if t := findText(v); t != "" {
			return t, nil
		}
		return "", fmt.Errorf("no speech recognised")
	}
	st, _, rb, err := speechPost(ctx, root+"/models/"+model+":generateContent", u.Conn, map[string]any{
		"contents": []any{map[string]any{"parts": []any{
			map[string]any{"text": transcribeAsk},
			map[string]any{"inline_data": map[string]any{"mime_type": mime, "data": data}},
		}}},
	})
	if err != nil {
		return "", err
	}
	text, err1 := read(st, rb)
	if err1 == nil || st == 401 || st == 403 || st == 429 {
		return text, err1
	}
	// a model that only answers on the newer Interactions API
	st, _, rb, err = speechPost(ctx, root+"/interactions", u.Conn, map[string]any{
		"model": model,
		"input": []any{
			map[string]any{"type": "text", "text": transcribeAsk},
			map[string]any{"type": "audio", "data": data, "mime_type": mime},
		},
	})
	if err != nil {
		return "", err
	}
	if text, err := read(st, rb); err == nil {
		return text, nil
	}
	return "", err1
}
