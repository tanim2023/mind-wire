package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSpeakableDropsWhatCannotBeRead(t *testing.T) {
	got := speakable("## Result\n\nIt **works**, see [the docs](https://x.test/a) or https://y.test.\n\n```go\nfmt.Println(1)\n```\n\n| a | b |\n|---|---|\n| 1 | 2 |\n\n- first\n- second `x`")
	want := "Result\nIt works, see the docs or\n" + spokenSkip + "\nfirst\nsecond x"
	if got != want {
		t.Fatalf("speakable = %q, want %q", got, want)
	}
	if got := speakable("Here is the script.\n\n```sh\nls\n```\n\nRun it once."); got != "Here is the script.\n"+spokenSkip+"\nRun it once." {
		t.Fatalf("a code block is announced, not read: %q", got)
	}
	if long := speakable(strings.Repeat("One sentence here. ", 400)); len(long) > maxSpeechText || !strings.HasSuffix(long, ".") {
		t.Fatalf("a long text was cut to %d characters ending %q", len(long), long[len(long)-10:])
	}
}

func TestSpeechModelsAreRecognised(t *testing.T) {
	for id, want := range map[string]string{"mistralai/voxtral-mini-tts-2603": "tts", "google/gemini-3.8-flash-tts": "tts", "hexgrad/Kokoro-82M": "tts",
		"ResembleAI/chatterbox": "tts", "openai/whisper-large-v3": "stt", "mistralai/voxtral-mini-transcribe": "stt", "gpt-5": "chat"} {
		if got := guessType(id); got != want {
			t.Errorf("guessType(%s) = %s, want %s", id, got, want)
		}
	}
	var d map[string]any
	json.Unmarshal([]byte(`{"id":"elevenlabs/eleven-v3","input_modalities":[{"type":"text"}],"output_modalities":[{"type":"speech","supported_parameters":{"voice":{"type":"enum","values":["george","sarah"]}}}]}`), &d)
	if m := modelInfo(d); m.Type != "tts" || len(m.Voices) != 2 || m.Voices[0] != "george" {
		t.Fatalf("OpenRouter speech model read as %+v", m)
	}
}

// An OpenAI-style server that has no mp3 (as Gemini through OpenRouter) is asked again for the next format, and
// raw samples come back as a playable WAV file.
func TestSpeechFallsBackToAFormatTheModelGives(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		json.NewDecoder(r.Body).Decode(&b)
		f, _ := b["response_format"].(string)
		asked = append(asked, f)
		if r.URL.Path != "/v1/audio/speech" || b["voice"] != "Kore" || r.Header.Get("Authorization") != "Bearer k" {
			w.WriteHeader(500)
			return
		}
		if f != "pcm" {
			w.WriteHeader(400)
			io.WriteString(w, `{"error":{"message":"response_format `+f+` is not supported by this model"}}`)
			return
		}
		w.Header().Set("Content-Type", "audio/pcm")
		w.Write(bytes.Repeat([]byte{1, 2}, 100))
	}))
	defer srv.Close()
	u := Use{Conn: Conn{BaseURL: srv.URL + "/v1", APIKey: "k"}, Model: "google/gemini-3.8-flash-tts", OK: true}
	au, err := synth(context.Background(), u, "hello", "", "opus")
	if err != nil || au.Ext != ".wav" || !bytes.HasPrefix(au.Data, []byte("RIFF")) || len(au.Data) != 244 {
		t.Fatalf("synth = %s, %d bytes, %v", au.Ext, len(au.Data), err)
	}
	if strings.Join(asked, ",") != "opus,mp3,wav,pcm" {
		t.Fatalf("formats asked: %v", asked)
	}
}

// Gemini is asked through its own API, with its own key header, and both of its APIs are understood.
func TestGeminiSpeaksAndListensThroughItsOwnAPI(t *testing.T) {
	pcm := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{3, 4}, 100))
	wav := base64.StdEncoding.EncodeToString(wavFrom(bytes.Repeat([]byte{3, 4}, 50), 24000))
	interactions := true
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("x-goog-api-key") != "gk" {
			w.WriteHeader(401)
			return
		}
		switch {
		case r.URL.Path == "/v1beta/interactions" && interactions:
			io.WriteString(w, `{"steps":[{"type":"model_output","content":[{"type":"audio","mime_type":"audio/wav","data":"`+wav+`"}]}]}`)
		case r.URL.Path == "/v1beta/interactions":
			w.WriteHeader(404)
		case r.URL.Path == "/v1beta/models/gemini-2.5-flash-preview-tts:generateContent":
			if !strings.Contains(string(body), `"voiceName":"Puck"`) {
				w.WriteHeader(400)
				return
			}
			io.WriteString(w, `{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"audio/L16;codec=pcm;rate=24000","data":"`+pcm+`"}}]}}]}`)
		case r.URL.Path == "/v1beta/models/gemini-4-hydrogen:generateContent":
			if !strings.Contains(string(body), `"mime_type":"audio/ogg"`) {
				w.WriteHeader(400)
				return
			}
			io.WriteString(w, `{"candidates":[{"content":{"parts":[{"text":"hello "},{"text":"there"}]}}]}`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	old := geminiHost
	geminiHost = "127.0.0.1"
	defer func() { geminiHost = old }()
	conn := Conn{BaseURL: srv.URL + "/v1beta/openai", APIKey: "gk"}

	au, err := synth(context.Background(), Use{Conn: conn, Model: "models/gemini-3.8-flash-tts", OK: true}, "hi", "", "mp3")
	if err != nil || au.Ext != ".wav" || len(au.Data) != 144 {
		t.Fatalf("Interactions API: %s, %d bytes, %v", au.Ext, len(au.Data), err)
	}
	interactions = false
	au, err = synth(context.Background(), Use{Conn: conn, Model: "gemini-2.5-flash-preview-tts", Def: ModelDef{Voice: "Puck"}, OK: true}, "hi", "", "mp3")
	if err != nil || au.Ext != ".wav" || len(au.Data) != 244 || !bytes.HasPrefix(au.Data, []byte("RIFF")) {
		t.Fatalf("generateContent: %s, %d bytes, %v (asked %v)", au.Ext, len(au.Data), err, paths)
	}
	voice := filepath.Join(t.TempDir(), "voice.oga")
	os.WriteFile(voice, []byte("OggS-not-really-audio"), 0o644)
	app := &App{}
	text, err := app.transcribeRemote(context.Background(), Use{Conn: conn, Model: "gemini-4-hydrogen", OK: true}, voice)
	if err != nil || text != "hello there" {
		t.Fatalf("transcript = %q, %v", text, err)
	}
}

// A picture sent while the agent is working (a second photo on Telegram, say) is shown to the model, not just
// listed as a file.
func TestPictureSentWhileWorkingIsShownToTheModel(t *testing.T) {
	app := newTestApp(t, func(w http.ResponseWriter, r *http.Request) { stream(w, true, "ok") })
	r := app.startRun("telegram", "first", "agent")
	r.Use.Def.Inputs = []string{"image"}
	app.cur.Store(r)
	defer app.cur.Store(nil)
	att, err := app.saveUpload("photo.png", "image/png", bytes.NewReader(append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 64)...)))
	if err != nil {
		t.Fatal(err)
	}
	if cur, _ := app.interject("telegram", "", []int64{att.ID}, 7); cur != r {
		t.Fatal("the message did not reach the running task")
	}
	in := r.takeInbox()
	if len(in) != 1 || len(in[0].Parts) != 2 || !strings.Contains(in[0].Content, "given to you directly") {
		t.Fatalf("inbox = %+v", in)
	}
}
