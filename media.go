package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Attachment is a file that came in with a prompt ("in") or that the agent sends back ("out").
type Attachment struct {
	ID      int64  `json:"id"`
	RunID   int64  `json:"run_id"`
	Dir     string `json:"direction"`
	Path    string `json:"-"`
	Name    string `json:"name"`
	Mime    string `json:"mime"`
	Size    int64  `json:"size"`
	Caption string `json:"caption"`
}

const mediaSchema = `CREATE TABLE IF NOT EXISTS attachments(
  id INTEGER PRIMARY KEY, run_id INTEGER DEFAULT 0, direction TEXT, path TEXT, name TEXT, mime TEXT,
  size INTEGER, caption TEXT DEFAULT '', created_at TEXT);
CREATE INDEX IF NOT EXISTS attachments_run ON attachments(run_id);
CREATE TRIGGER IF NOT EXISTS messages_au AFTER UPDATE OF content ON messages BEGIN
  INSERT INTO messages_fts(messages_fts, rowid, content) VALUES ('delete', old.id, old.content);
  INSERT INTO messages_fts(rowid, content) VALUES (new.id, new.content); END;`

var extMime = map[string]string{".oga": "audio/ogg", ".ogg": "audio/ogg", ".opus": "audio/ogg", ".mp3": "audio/mpeg", ".wav": "audio/wav",
	".m4a": "audio/mp4", ".webm": "video/webm", ".mp4": "video/mp4", ".mov": "video/quicktime", ".png": "image/png", ".jpg": "image/jpeg",
	".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp", ".pdf": "application/pdf", ".csv": "text/csv", ".txt": "text/plain",
	".md": "text/markdown", ".json": "application/json", ".zip": "application/zip", ".svg": "image/svg+xml"}

func guessMime(name, given string, head []byte) string {
	given = strings.TrimSpace(strings.Split(given, ";")[0])
	if given != "" && given != "application/octet-stream" {
		return given
	}
	ext := strings.ToLower(filepath.Ext(name))
	if m, ok := extMime[ext]; ok {
		return m
	}
	if m := mime.TypeByExtension(ext); m != "" {
		return strings.Split(m, ";")[0]
	}
	return strings.Split(http.DetectContentType(head), ";")[0]
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// saveUpload stores an incoming file under workspace/uploads so the agent's tools can work on it.
func (a *App) saveUpload(name, givenMime string, src io.Reader) (*Attachment, error) {
	dir := filepath.Join(a.cfg.Workspace, "uploads")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	name = strings.Trim(unsafeName.ReplaceAllString(filepath.Base(name), "_"), "._")
	if name == "" {
		name = "file"
	}
	path := filepath.Join(dir, time.Now().Format("20060102-150405.000")+"_"+name)
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	n, err := io.Copy(f, io.LimitReader(src, 100<<20))
	f.Close()
	if err != nil {
		os.Remove(path)
		return nil, err
	}
	head := make([]byte, 512)
	if hf, err := os.Open(path); err == nil {
		k, _ := hf.Read(head)
		head = head[:k]
		hf.Close()
	}
	att := &Attachment{Dir: "in", Path: path, Name: name, Mime: guessMime(name, givenMime, head), Size: n}
	res, err := a.db.Exec(`INSERT INTO attachments(direction,path,name,mime,size,created_at) VALUES('in',?,?,?,?,?)`, path, name, att.Mime, n, now())
	if err != nil {
		return nil, err
	}
	att.ID, _ = res.LastInsertId()
	return att, nil
}

func (a *App) files(runID int64, dir string) []Attachment {
	rows, err := a.db.Query(`SELECT id, run_id, direction, path, name, mime, size, caption FROM attachments WHERE run_id=? AND direction=? ORDER BY id`, runID, dir)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []Attachment
	for rows.Next() {
		var f Attachment
		rows.Scan(&f.ID, &f.RunID, &f.Dir, &f.Path, &f.Name, &f.Mime, &f.Size, &f.Caption)
		out = append(out, f)
	}
	return out
}

func (a *App) relPath(p string) string {
	if rel, err := filepath.Rel(a.cfg.Workspace, p); err == nil && !strings.HasPrefix(rel, "..") {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(p)
}

func sizeText(n int64) string {
	if n >= 1<<20 {
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%d KB", (n+1023)/1024)
}

// prepareInputs turns a prompt's attachments into something the model can use. A file the model reads itself
// (image, audio, video, PDF, as marked on the model in Settings) is given to it directly; audio it cannot hear
// is transcribed here; everything is listed with its workspace path so the agent can also work on it with the shell.
func (a *App) prepareInputs(r *Run, prompt string) string {
	atts := a.files(r.ID, "in")
	if len(atts) == 0 {
		return prompt
	}
	var notes []string
	for _, f := range atts {
		rel, kind := a.relPath(f.Path), fileKind(f.Mime, f.Name)
		switch {
		case native(r.Use, f) && len(r.Media) < 4:
			r.Media = append(r.Media, f)
			notes = append(notes, fmt.Sprintf("- %s (%s, %s): given to you directly with this message", rel, kind, sizeText(f.Size)))
		case kind == "audio":
			r.emit(a, Event{"type": "status", "text": "Transcribing audio… (the first time downloads the speech model)"})
			text, err := a.transcribe(r.ctx, f.Path)
			if err != nil {
				log.Printf("transcription failed: %v", err)
				notes = append(notes, fmt.Sprintf("- %s (audio, %s): automatic transcription failed: %s", rel, sizeText(f.Size), clip(err.Error(), 200)))
				break
			}
			if strings.TrimSpace(prompt) != "" {
				prompt += "\n\n"
			}
			prompt += "[Voice message] " + text
			notes = append(notes, fmt.Sprintf("- %s (audio, %s): transcribed above", rel, sizeText(f.Size)))
		case kind == "image" || kind == "video":
			notes = append(notes, fmt.Sprintf("- %s (%s, %s): you cannot see it: your model does not read %s files, or it is too large. Say so if the task needs it", rel, kind, sizeText(f.Size), kind))
		default:
			notes = append(notes, fmt.Sprintf("- %s (%s, %s)", rel, f.Mime, sizeText(f.Size)))
		}
	}
	if strings.TrimSpace(prompt) == "" && len(r.Media) > 0 { // a photo sent with no words, as people do on Telegram
		notes = append(notes, "The user sent this with no text: look at it and respond to what it shows.")
	}
	full := strings.TrimSpace(prompt) + "\n\n[Attached files, saved in the workspace:\n" + strings.Join(notes, "\n") + "]"
	a.db.Exec(`UPDATE runs SET prompt=? WHERE id=?`, full, r.ID)
	a.db.Exec(`UPDATE messages SET content=? WHERE id=?`, full, r.UserMsgID)
	r.emit(a, Event{"type": "prompt", "text": full})
	return full
}

const transcribeScript = `# /// script
# requires-python = ">=3.10,<3.13"
# dependencies = ["faster-whisper", "av<17"]
# ///
import os, sys, json
os.environ.setdefault("HF_HUB_DISABLE_SYMLINKS_WARNING", "1")
from faster_whisper import WhisperModel
a = json.load(sys.stdin)
model = WhisperModel(a.get("model") or "small", device="cpu", compute_type="int8")
segments, info = model.transcribe(a["path"])
text = " ".join(s.text.strip() for s in segments).strip()
print("<<<T>>>" + json.dumps({"language": info.language, "text": text}) + "<<<E>>>")
`

// writeTranscribeScript keeps the speech-to-text script in the data folder, where the agent's own skill finds it too.
func (a *App) writeTranscribeScript() (string, error) {
	script := filepath.Join(a.cfg.DataDir, "transcribe.py")
	if old, _ := os.ReadFile(script); string(old) != transcribeScript {
		if err := os.WriteFile(script, []byte(transcribeScript), 0o644); err != nil {
			return "", err
		}
	}
	return script, nil
}

// transcribe turns speech into text: with the speech-to-text model chosen in Settings, or else on this machine with
// faster-whisper through uv (no cloud service involved).
func (a *App) transcribe(ctx context.Context, path string) (string, error) {
	if u := a.use("stt"); u.OK { // a speech-to-text model is chosen in Settings: ask it, and fall back to this machine
		text, err := a.transcribeRemote(ctx, u, path)
		if err == nil {
			return text, nil
		}
		log.Printf("speech-to-text with %s failed, transcribing on this machine instead: %v", u.Model, err)
	}
	script, err := a.writeTranscribeScript()
	if err != nil {
		return "", err
	}
	in, _ := json.Marshal(map[string]any{"path": path, "model": a.cfg.WhisperModel})
	out, err := runCmd(ctx, 20*time.Minute, a.cfg.Workspace, string(in), "uv", "run", "--quiet", script)
	i, j := strings.Index(out, "<<<T>>>"), strings.LastIndex(out, "<<<E>>>")
	if i < 0 || j < i {
		if err == nil {
			err = fmt.Errorf("no transcript produced")
		}
		if len(out) > 400 { // the real error is at the end, after any warnings
			out = "…" + out[len(out)-400:]
		}
		return "", fmt.Errorf("%v: %s", err, out)
	}
	var res struct{ Language, Text string }
	json.Unmarshal([]byte(out[i+7:j]), &res)
	if res.Text == "" {
		return "", fmt.Errorf("no speech recognised")
	}
	return res.Text, nil
}

// attachOut registers a file as an attachment of the run's answer and shows it in the web chat right away.
func (a *App) attachOut(r *Run, p string) {
	info, err := os.Stat(p)
	if err != nil || info.IsDir() {
		return
	}
	head := make([]byte, 512)
	if f, err := os.Open(p); err == nil {
		k, _ := f.Read(head)
		head = head[:k]
		f.Close()
	}
	att := Attachment{RunID: r.ID, Dir: "out", Path: p, Name: filepath.Base(p), Mime: guessMime(p, "", head), Size: info.Size()}
	res, err := a.db.Exec(`INSERT INTO attachments(run_id,direction,path,name,mime,size,caption,created_at) VALUES(?,?,?,?,?,?,?,?)`,
		r.ID, "out", p, att.Name, att.Mime, att.Size, "", now())
	if err != nil {
		log.Printf("attach %s: %v", p, err)
		return
	}
	att.ID, _ = res.LastInsertId()
	r.emit(a, Event{"type": "file", "file": att})
}

// ---------- web ----------

func (a *App) mediaRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/upload", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 210<<20)
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			http.Error(w, "upload too large or malformed (limit 100 MB per file)", 400)
			return
		}
		out := []*Attachment{}
		for _, fh := range r.MultipartForm.File["files"] {
			f, err := fh.Open()
			if err != nil {
				continue
			}
			att, err := a.saveUpload(fh.Filename, fh.Header.Get("Content-Type"), f)
			f.Close()
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			if err := a.accepts(att); err != nil { // the agent's model cannot take this kind of file
				os.Remove(att.Path)
				a.db.Exec(`DELETE FROM attachments WHERE id=?`, att.ID)
				http.Error(w, err.Error(), http.StatusUnsupportedMediaType)
				return
			}
			out = append(out, att)
		}
		writeJSON(w, out)
	})
	mux.HandleFunc("GET /api/file/{id}", func(w http.ResponseWriter, r *http.Request) {
		var path, name, mt string
		if a.db.QueryRow(`SELECT path, name, mime FROM attachments WHERE id=?`, pathID(r)).Scan(&path, &name, &mt) != nil {
			http.Error(w, "not found", 404)
			return
		}
		// only passive media is shown inline; anything that could run script in this page's origin is downloaded
		inline := mt == "application/pdf" || strings.HasPrefix(mt, "audio/") || strings.HasPrefix(mt, "video/") ||
			mt == "image/png" || mt == "image/jpeg" || mt == "image/gif" || mt == "image/webp"
		disp := "attachment"
		if inline {
			disp = "inline"
		} else {
			mt = "application/octet-stream"
		}
		w.Header().Set("Content-Type", mt)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Disposition", mime.FormatMediaType(disp, map[string]string{"filename": name}))
		http.ServeFile(w, r, path)
	})
}

// ---------- telegram ----------

// tgDownload fetches a file the user sent to the bot (Telegram allows up to 20 MB).
func (a *App) tgDownload(fileID, name, mt string) (*Attachment, error) {
	var info struct {
		FilePath string `json:"file_path"`
	}
	if err := a.tg("getFile", map[string]any{"file_id": fileID}, &info); err != nil {
		return nil, err
	}
	resp, err := (&http.Client{Timeout: 5 * time.Minute}).Get("https://api.telegram.org/file/bot" + a.tgToken() + "/" + info.FilePath)
	if err != nil {
		return nil, fmt.Errorf("telegram download: network error") // the raw error would contain the bot token
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("telegram download: http %d", resp.StatusCode)
	}
	if name == "" {
		name = filepath.Base(info.FilePath)
	}
	return a.saveUpload(name, mt, resp.Body)
}

// tgSendFile uploads a file to a chat, choosing the Telegram method that fits its type.
func (a *App) tgSendFile(chat int64, f Attachment) {
	method, field := "sendDocument", "document"
	switch {
	case (f.Mime == "image/png" || f.Mime == "image/jpeg" || f.Mime == "image/webp") && f.Size < 10<<20:
		method, field = "sendPhoto", "photo"
	case strings.HasPrefix(f.Mime, "video/mp4"):
		method, field = "sendVideo", "video"
	case f.Mime == "audio/mpeg" || f.Mime == "audio/mp4":
		method, field = "sendAudio", "audio"
	case f.Mime == "audio/ogg":
		method, field = "sendVoice", "voice"
	}
	send := func(method, field string) error {
		src, err := os.Open(f.Path)
		if err != nil {
			return err
		}
		defer src.Close()
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		mw.WriteField("chat_id", fmt.Sprint(chat))
		if f.Caption != "" {
			mw.WriteField("caption", clip(f.Caption, 1000))
		}
		part, _ := mw.CreateFormFile(field, f.Name)
		io.Copy(part, src)
		mw.Close()
		resp, err := (&http.Client{Timeout: 10 * time.Minute}).Post("https://api.telegram.org/bot"+a.tgToken()+"/"+method, mw.FormDataContentType(), &body)
		if err != nil {
			return fmt.Errorf("telegram %s: network error", method)
		}
		defer resp.Body.Close()
		var env struct {
			OK          bool   `json:"ok"`
			Description string `json:"description"`
		}
		json.NewDecoder(resp.Body).Decode(&env)
		if !env.OK {
			return fmt.Errorf("telegram %s: %s", method, env.Description)
		}
		return nil
	}
	err := send(method, field)
	if err != nil && method != "sendDocument" { // e.g. odd image dimensions: fall back to a plain document
		err = send("sendDocument", "document")
	}
	if err != nil {
		log.Print(err)
		a.tgSend(chat, "I could not deliver the file "+f.Name+" ("+sizeText(f.Size)+"). It is in the web chat.")
	}
}
