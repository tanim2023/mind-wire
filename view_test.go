package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// writePNG makes a picture file of the given size in the agent's workspace.
func writePNG(t *testing.T, a *App, name string, w, h int) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y += 7 {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{uint8(x), uint8(y), 90, 255})
		}
	}
	p := filepath.Join(a.conf().Workspace, name)
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
	return p
}

// chatLog is a stand-in model server that keeps every request it gets and answers with the next reply in turn.
type chatLog struct {
	mu      sync.Mutex
	bodies  []string
	replies []func(w http.ResponseWriter, body string)
}

func (c *chatLog) handle(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	c.mu.Lock()
	n := len(c.bodies)
	c.bodies = append(c.bodies, string(b))
	c.mu.Unlock()
	if n < len(c.replies) {
		c.replies[n](w, string(b))
		return
	}
	stream(w, true, "done")
}

func (c *chatLog) body(i int) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if i >= len(c.bodies) {
		return ""
	}
	return c.bodies[i]
}

// shownImages returns the pictures in the last message of a chat request.
func shownImages(t *testing.T, body string) (role string, imgs []image.Config) {
	t.Helper()
	var req struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(body), &req); err != nil || len(req.Messages) == 0 {
		t.Fatalf("not a chat request: %v", err)
	}
	last := req.Messages[len(req.Messages)-1]
	var parts []struct {
		Type     string `json:"type"`
		ImageURL struct {
			URL string `json:"url"`
		} `json:"image_url"`
	}
	json.Unmarshal(last.Content, &parts)
	for _, p := range parts {
		if p.Type != "image_url" {
			continue
		}
		_, data, _ := strings.Cut(p.ImageURL.URL, ";base64,")
		raw, err := base64.StdEncoding.DecodeString(data)
		if err != nil {
			t.Fatal(err)
		}
		cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("the picture sent to the model cannot be opened: %v", err)
		}
		imgs = append(imgs, cfg)
	}
	return last.Role, imgs
}

// The agent runs `mw view` in its shell and sees the picture with its next turn: scaled down, in a message of
// its own after the command's result.
func TestAgentLooksAtAFileItMade(t *testing.T) {
	log := &chatLog{}
	log.replies = []func(http.ResponseWriter, string){
		func(w http.ResponseWriter, _ string) {
			streamCalls(w, "bash", `{"name":"look at page","command":"mw view pages/page-1.png"}`)
		},
		func(w http.ResponseWriter, _ string) { stream(w, true, "It is an invoice.") },
	}
	a := newTestApp(t, log.handle)
	if _, err := a.shell(); err != nil {
		t.Skip("no POSIX shell on this machine")
	}
	c := *a.conf()
	c.Listen = fmt.Sprintf("127.0.0.1:%d", freePort(t))
	a.base = &c
	a.cfgp.Store(&c)
	ln, err := net.Listen("tcp", c.Listen)
	if err != nil {
		t.Fatal(err)
	}
	a.serveWeb(ln)
	t.Cleanup(func() { a.srvMu.Lock(); a.srv.Close(); a.srvMu.Unlock() })
	saved := cmdEnvNow.Load()
	t.Cleanup(func() { cmdEnvNow.Store(saved) })
	a.setCmdEnv()

	os.MkdirAll(filepath.Join(a.conf().Workspace, "pages"), 0o755)
	writePNG(t, a, "pages/page-1.png", 2480, 3508) // A4 at 300 dpi

	ans, runID, err := a.Handle("web", "read the scanned page")
	if err != nil || ans != "It is an invoice." {
		t.Fatalf("answer %q, error %v", ans, err)
	}
	var out string
	a.db.QueryRow(`SELECT content FROM messages WHERE run_id=? AND role='tool'`, runID).Scan(&out)
	if !strings.Contains(out, "You will see this with your next turn") || !strings.Contains(out, "pages/page-1.png") {
		t.Fatalf("what the command said: %s", out)
	}
	role, imgs := shownImages(t, log.body(1))
	if role != "user" || len(imgs) != 1 {
		t.Fatalf("the next request ends with a %s message holding %d pictures", role, len(imgs))
	}
	if imgs[0].Width != 1108 || imgs[0].Height != viewMaxSide {
		t.Fatalf("the picture was sent at %dx%d", imgs[0].Width, imgs[0].Height)
	}
	if !strings.Contains(log.body(1), "the file is 2480x3508") {
		t.Fatal("the agent is not told that the picture was scaled down")
	}
	var note string
	a.db.QueryRow(`SELECT content FROM messages WHERE run_id=? AND role='note'`, runID).Scan(&note)
	if !strings.Contains(note, "pages/page-1.png") {
		t.Fatalf("the run does not record what was shown: %q", note)
	}
}

// A server that will not take a picture in the middle of a conversation must not end the task: the picture is
// taken out, the agent is told, and it goes on.
func TestRefusedPictureDoesNotEndTheTask(t *testing.T) {
	log := &chatLog{}
	var a *App
	var p string
	log.replies = []func(http.ResponseWriter, string){
		func(w http.ResponseWriter, _ string) { // while this turn's tool runs, the file is asked for
			if _, err := a.viewFiles([]string{p}); err != nil {
				t.Errorf("viewFiles: %v", err)
			}
			streamCalls(w, "search_history", `{"query":"invoice"}`)
		},
		func(w http.ResponseWriter, body string) {
			if !strings.Contains(body, "image_url") {
				t.Error("the picture was not sent")
			}
			http.Error(w, `{"error":"image input is not supported here"}`, 400)
		},
		func(w http.ResponseWriter, _ string) { stream(w, true, "I used OCR instead.") },
	}
	a = newTestApp(t, log.handle)
	p = writePNG(t, a, "small.png", 300, 200)
	ans, _, err := a.Handle("web", "what is on the picture")
	if err != nil || ans != "I used OCR instead." {
		t.Fatalf("answer %q, error %v", ans, err)
	}
	if b := log.body(2); strings.Contains(b, "image_url") || !strings.Contains(b, "refused the request with these files") {
		t.Fatalf("the request after the refusal: %s", clip(b[max(len(b)-700, 0):], 700))
	}
}

func TestViewChecksTheFileAndTheModel(t *testing.T) {
	a := newTestApp(t, nil)
	pic := writePNG(t, a, "chart.png", 400, 300)
	txt := filepath.Join(a.conf().Workspace, "notes.txt")
	os.WriteFile(txt, []byte("plain text"), 0o644)

	if _, err := a.viewFiles([]string{pic}); err == nil || !strings.Contains(err.Error(), "no task is running") {
		t.Fatalf("with no task running: %v", err)
	}
	r := a.startRun("web", "look", "agent")
	a.cur.Store(r)
	defer a.finishRun(r, "ok", nil)

	for _, c := range []struct {
		paths []string
		want  string
	}{
		{[]string{txt}, "not a picture"},
		{[]string{filepath.Join(a.conf().Workspace, "missing.png")}, "does not exist"},
		{[]string{pic, pic, pic, pic, pic}, "at most 4"},
	} {
		if _, err := a.viewFiles(c.paths); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%v: got %v, want an error with %q", c.paths, err, c.want)
		}
	}
	if len(r.takeInbox()) != 0 {
		t.Fatal("a refused request left something for the model")
	}

	// a small picture goes as it is
	text, err := a.viewFiles([]string{pic})
	if err != nil || !strings.Contains(text, "chart.png (image, ") || !strings.Contains(text, "400x300") {
		t.Fatalf("%q, %v", text, err)
	}
	in := r.takeInbox()
	if len(in) != 1 || in[0].view != 1 || len(in[0].Parts) != 2 || in[0].Role != "user" {
		t.Fatalf("what was queued for the model: %+v", in)
	}

	// a model that does not read images says so, with the way out
	r.Use.Def.Inputs = nil
	if _, err := a.viewFiles([]string{pic}); err == nil || !strings.Contains(err.Error(), "not marked as reading image files") || !strings.Contains(err.Error(), "OCR") {
		t.Fatalf("a model without vision: %v", err)
	}
}

func TestOldPicturesLeaveTheConversation(t *testing.T) {
	var msgs []Msg
	for i := 0; i < viewKeep; i++ {
		msgs = append(msgs, Msg{Role: "user", Content: fmt.Sprint("view ", i), Parts: []any{"text", "picture"}, view: 1}, Msg{Role: "assistant", Content: "noted"})
	}
	dropOldViews(msgs)
	if msgs[0].Parts == nil {
		t.Fatal("pictures were dropped before there were too many")
	}
	msgs = append(msgs, Msg{Role: "user", Content: "view two more", Parts: []any{"text", "a", "b"}, view: 2})
	dropOldViews(msgs)
	left := 0
	for _, m := range msgs {
		if m.Parts != nil {
			left += m.view
		}
	}
	if left != viewKeepLow || msgs[len(msgs)-1].Parts == nil || msgs[0].Parts != nil || !strings.Contains(msgs[0].Content, "mw view once more") {
		t.Fatalf("%d pictures left; the oldest message: %q", left, msgs[0].Content)
	}
	if n := len([]rune(viewSkillBody)); n >= 700 {
		t.Fatalf("the skill is %d characters: over 700 it is not shown whole in a context", n)
	}
}
