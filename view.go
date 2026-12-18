package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/draw"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// mw view lets the agent look at a file it made or found itself: a chart it drew, a screenshot, a page of a
// scanned PDF rendered to an image. A tool result is text, so a command cannot hand the model a picture. The
// command asks this program instead, and the program puts the file into the running task the way it puts a file
// the user attaches while the agent works: as a message with the file attached, read at the next turn.

const (
	viewPerCall  = 4         // files one mw view may show
	viewKeep     = 8         // shown files that stay in the conversation: one more, and the oldest are dropped...
	viewKeepLow  = 4         // ...until this many are left (in one step, so the provider's prompt cache is broken rarely)
	viewMaxSide  = 1568      // pixels: a larger picture is scaled down to this before it is sent
	viewMaxBytes = 2 << 20   // a picture file larger than this is re-encoded even when its sides are small enough
	viewMaxArea  = 120 << 20 // pixels: a picture beyond this is not decoded at all
	viewTokens   = 1500      // what one shown file is taken to cost in the context, for making room
)

const viewDropped = "\n[These files were taken out of the conversation again to save room. Run mw view once more for one you still need.]"

// mwView is the command in the agent's shell. It only passes the request on: the file has to reach the model
// through the task that is running, and that lives in the main program.
func mwView(w io.Writer, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("which file? Usage: mw view FILE [FILE...]")
	}
	url, key := os.Getenv("MW_URL"), os.Getenv("MW_KEY")
	if url == "" {
		return fmt.Errorf("this works only in the agent's own shell, while it works on a task")
	}
	var paths []string
	for _, p := range args {
		abs, err := filepath.Abs(mwPath(p))
		if err != nil {
			return err
		}
		paths = append(paths, abs)
	}
	b, _ := json.Marshal(map[string]any{"paths": paths})
	req, _ := http.NewRequest("POST", url+"/api/view", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := (&http.Client{Timeout: 2 * time.Minute}).Do(req)
	if err != nil {
		return fmt.Errorf("the agent's program did not answer: %v", err)
	}
	defer resp.Body.Close()
	var res struct{ Text, Error string }
	if json.NewDecoder(resp.Body).Decode(&res) != nil || (res.Text == "" && res.Error == "") {
		return fmt.Errorf("the agent's program answered with http %d", resp.StatusCode)
	}
	if res.Error != "" {
		return fmt.Errorf("%s", res.Error)
	}
	fmt.Fprintln(w, res.Text)
	return nil
}

// viewFiles shows files to the task that is running now. It returns what the command prints.
func (a *App) viewFiles(paths []string) (string, error) {
	r := a.cur.Load()
	if r == nil || r.By != "agent" {
		return "", fmt.Errorf("no task is running that the file could be shown to")
	}
	if len(paths) == 0 {
		return "", fmt.Errorf("which file? Usage: mw view FILE [FILE...]")
	}
	if len(paths) > viewPerCall {
		return "", fmt.Errorf("at most %d files at a time. Look at these first, note what you need from them, then view the next ones", viewPerCall)
	}
	var files []Attachment
	var lines []string
	for _, p := range paths {
		f, how, err := a.viewFile(r, p)
		if err != nil {
			return "", err
		}
		files = append(files, f)
		lines = append(lines, fmt.Sprintf("- %s (%s)", a.relPath(p), how))
	}
	text := "[system] The files you asked to see with mw view are attached to this message:\n" + strings.Join(lines, "\n")
	in := Msg{Role: "user", Content: text, view: len(files)}
	if in.Parts = mediaParts(text, files); len(in.Parts) != len(files)+1 {
		return "", fmt.Errorf("a file could not be read")
	}
	r.inMu.Lock()
	if r.closed {
		r.inMu.Unlock()
		return "", fmt.Errorf("the task has already given its answer")
	}
	r.inbox = append(r.inbox, in)
	r.inMu.Unlock()
	a.saveMsg(r, "note", text, msgOpt{ok: true})
	r.emit(a, Event{"type": "status", "text": "Looking at " + clip(filepath.Base(paths[0]), 60) + "…"})
	return "You will see this with your next turn, attached to a message:\n" + strings.Join(lines, "\n") +
		"\nOnly the last few files you view stay in the conversation, so note what you need from each before viewing more.", nil
}

// viewFile checks one file and gets it ready: a large picture is scaled down first. how describes it in words.
func (a *App) viewFile(r *Run, p string) (f Attachment, how string, err error) {
	info, err := os.Stat(p)
	rel := a.relPath(p)
	switch {
	case err != nil:
		return f, "", fmt.Errorf("%s does not exist", rel)
	case info.IsDir():
		return f, "", fmt.Errorf("%s is a folder", rel)
	}
	head := make([]byte, 512)
	if fh, err := os.Open(p); err == nil {
		n, _ := fh.Read(head)
		head = head[:n]
		fh.Close()
	}
	f = Attachment{Dir: "in", Path: p, Name: filepath.Base(p), Mime: guessMime(p, "", head), Size: info.Size()}
	kind := fileKind(f.Mime, f.Name)
	if kind == "file" {
		return f, "", fmt.Errorf("%s is not a picture, PDF, audio or video file (%s). Read text with mw read", rel, f.Mime)
	}
	if !has(r.Use.Def.Inputs, kind) {
		hint := "Work on it with the shell instead"
		switch kind {
		case "image":
			hint = "Read its text with OCR instead, or describe what you need and ask the user"
		case "pdf":
			hint = "Render the page to a PNG and view that, or take its text with pdftotext"
		case "audio", "video":
			hint = "Transcribe it instead"
		}
		return f, "", fmt.Errorf("your model (%s) is not marked as reading %s files, so %s cannot be shown to you. %s. If the model does read them, the user can mark it in Settings, APIs", r.Use.Model, kind, rel, hint)
	}
	how = kind + ", " + sizeText(f.Size)
	if kind == "image" {
		if small, note, err := a.viewImage(r, p, info.Size()); err != nil {
			return f, "", fmt.Errorf("%s: %v", rel, err)
		} else if small != "" {
			si, _ := os.Stat(small)
			f.Path, f.Mime, f.Size = small, "image/jpeg", si.Size()
			how += ", " + note
		} else if note != "" {
			how += ", " + note
		}
	}
	if !native(r.Use, f) {
		return f, "", fmt.Errorf("%s is too large to be shown (%s)", rel, sizeText(f.Size))
	}
	return f, how, nil
}

// viewImage makes a smaller copy of a picture that is too large to send as it is, and returns the copy's path
// ("" when the picture goes as it is). A page scanned at 300 dpi would otherwise cost many times the tokens and
// be scaled down by the provider anyway.
func (a *App) viewImage(r *Run, p string, size int64) (small, note string, err error) {
	fh, err := os.Open(p)
	if err != nil {
		return "", "", err
	}
	defer fh.Close()
	cfg, _, err := image.DecodeConfig(fh)
	if err != nil { // a format this program does not decode (webp, ...): it goes as it is
		return "", "", nil
	}
	w, h := cfg.Width, cfg.Height
	if max(w, h) <= viewMaxSide && size <= viewMaxBytes {
		return "", fmt.Sprintf("%dx%d", w, h), nil
	}
	if w*h > viewMaxArea {
		return "", "", fmt.Errorf("the picture is %dx%d, too large to open. Scale it down or crop it first, then view that", w, h)
	}
	if _, err := fh.Seek(0, io.SeekStart); err != nil {
		return "", "", err
	}
	src, _, err := image.Decode(fh)
	if err != nil {
		return "", "", fmt.Errorf("the picture could not be opened: %v", err)
	}
	dst := shrinkImage(src, viewMaxSide)
	small = filepath.Join(a.conf().Workspace, ".tmp", "runs", fmt.Sprint(r.ID), fmt.Sprintf("view-%d.jpg", time.Now().UnixNano()))
	if err := os.MkdirAll(filepath.Dir(small), 0o755); err != nil {
		return "", "", err
	}
	out, err := os.Create(small)
	if err != nil {
		return "", "", err
	}
	err = jpeg.Encode(out, dst, &jpeg.Options{Quality: 88})
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", "", err
	}
	if b := dst.Bounds(); b.Dx() != w {
		return small, fmt.Sprintf("shown at %dx%d, the file is %dx%d: for small print, crop the part you need and view the crop", b.Dx(), b.Dy(), w, h), nil
	}
	return small, fmt.Sprintf("%dx%d", w, h), nil
}

// shrinkImage scales a picture down so that its longer side is at most maxSide, averaging the pixels that fall
// together (which keeps text readable). Transparent parts become white.
func shrinkImage(src image.Image, maxSide int) *image.RGBA {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	full := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(full, full.Bounds(), image.White, image.Point{}, draw.Src)
	draw.Draw(full, full.Bounds(), src, b.Min, draw.Over)
	if max(w, h) <= maxSide {
		return full
	}
	dw, dh := max(w*maxSide/max(w, h), 1), max(h*maxSide/max(w, h), 1)
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		y0 := y * h / dh
		y1 := max((y+1)*h/dh, y0+1)
		for x := 0; x < dw; x++ {
			x0 := x * w / dw
			x1 := max((x+1)*w/dw, x0+1)
			var cr, cg, cb, n uint32
			for sy := y0; sy < y1; sy++ {
				i := sy*full.Stride + x0*4
				for sx := x0; sx < x1; sx++ {
					cr, cg, cb = cr+uint32(full.Pix[i]), cg+uint32(full.Pix[i+1]), cb+uint32(full.Pix[i+2])
					i += 4
					n++
				}
			}
			o := y*dst.Stride + x*4
			dst.Pix[o], dst.Pix[o+1], dst.Pix[o+2], dst.Pix[o+3] = uint8(cr/n), uint8(cg/n), uint8(cb/n), 255
		}
	}
	return dst
}

// dropView takes the files out of a message made by mw view. The text stays, and says what happened.
func dropView(m *Msg, why string) {
	m.Parts, m.view = nil, 0
	m.Content += why
}

// dropOldViews keeps the conversation from filling up with pictures: every turn sends all of them again. Once
// more than viewKeep shown files are in it, the oldest messages lose theirs until viewKeepLow are left.
func dropOldViews(msgs []Msg) {
	total, newest := 0, -1
	for i := range msgs {
		if msgs[i].view > 0 {
			total, newest = total+msgs[i].view, i
		}
	}
	if total <= viewKeep {
		return
	}
	for i := 0; i < newest && total > viewKeepLow; i++ { // what was asked for last is never dropped
		if n := msgs[i].view; n > 0 {
			total -= n
			dropView(&msgs[i], viewDropped)
		}
	}
}

// refusedViews is called when the model's server would not take the request. If files shown with mw view were
// sent for the first time in it, they are the likely cause (not every server takes a picture in the middle of a
// conversation): they are taken out, the agent is told, and the caller asks again.
func refusedViews(msgs []Msg, err error) bool {
	if err == nil || !strings.HasPrefix(err.Error(), "llm http 4") {
		return false
	}
	found := false
	for i := range msgs {
		if msgs[i].view > 0 && !msgs[i].sent {
			dropView(&msgs[i], "\n[The model's server refused the request with these files in it ("+clip(err.Error(), 200)+"), so you cannot see them. Work on them with the shell instead: OCR for text in a picture.]")
			found = true
		}
	}
	return found
}

// ---- the skill in memory that tells the agent about mw view ----

const viewSkillTitle = "Look at a picture, screenshot or scanned page yourself (mw view)"

const viewSkillBody = "`mw view FILE [FILE...]` (built into your shell) shows you a file from disk, up to 4 at a time: a chart you drew, a screenshot, a photo you downloaded, a page of a scanned PDF rendered to PNG. You see it with your next turn, as if the user had attached it, so you can read and describe it directly instead of using OCR.\n" +
	"It needs a model that reads images; if yours does not, the command says so (then use OCR).\n" +
	"Large pictures are scaled to 1568 px: for small print, crop the part and view the crop.\n" +
	"Only the last few viewed files stay in the conversation: note what you need from each before viewing more.\n" +
	"Also takes PDF, audio and video files when the model reads those."

// viewSkill puts the skill into a database that was made before mw view existed.
func (a *App) viewSkill() {
	if a.setting("skill_view", "") == "1" {
		return
	}
	var id int64
	if a.db.QueryRow(`SELECT id FROM nodes WHERE kind='skill' AND status='active' AND title=? LIMIT 1`, viewSkillTitle).Scan(&id) != nil {
		if _, _, err := a.mem.Add(context.Background(), "skill", viewSkillTitle, viewSkillBody, `{"source":"starter"}`, 0, "system"); err != nil {
			return
		}
	}
	a.setSetting("skill_view", "1")
}
