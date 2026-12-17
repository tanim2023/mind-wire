package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

var tgAPI = "https://api.telegram.org"

// tgError is Telegram's refusal of a request. Retry is the number of seconds Telegram asks us to wait (rate limit).
type tgError struct {
	Method, Desc string
	Retry        int
}

func (e *tgError) Error() string { return "telegram " + e.Method + ": " + e.Desc }

// tgState is the bot connection as the Settings page shows it. The polling loop can be restarted with a new token.
type tgState struct {
	mu     sync.Mutex
	cancel context.CancelFunc
	Bot    string // @username once connected
	Err    string
	access sync.Mutex          // one change at a time to the lists of approved and waiting chats
	albums map[string]*tgAlbum // photos and files sent together, collected until the last one has arrived
}

// tgToken is the bot token: the one saved on the Settings page, else the one in config.json.
func (a *App) tgToken() string {
	if t := a.setting("tg_token", ""); t != "" {
		return t
	}
	return a.conf().TelegramToken
}

func tgCall(ctx context.Context, token, method string, payload any, out any) error {
	b, _ := json.Marshal(payload)
	req, _ := http.NewRequestWithContext(ctx, "POST", tgAPI+"/bot"+token+"/"+method, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 70 * time.Second}).Do(req)
	if err != nil {
		// never log the raw error: it contains the bot token in the URL
		return fmt.Errorf("telegram %s: network error", method)
	}
	defer resp.Body.Close()
	var env struct {
		OK          bool            `json:"ok"`
		Description string          `json:"description"`
		Result      json.RawMessage `json:"result"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return err
	}
	if !env.OK {
		return &tgError{Method: method, Desc: env.Description, Retry: env.Parameters.RetryAfter}
	}
	if out != nil {
		return json.Unmarshal(env.Result, out)
	}
	return nil
}

func (a *App) tg(method string, payload any, out any) error {
	return tgCall(context.Background(), a.tgToken(), method, payload, out)
}

// tgStart (re)starts the polling loop with the current token; with no token it only stops the old one.
func (a *App) tgStart() {
	a.tgs.mu.Lock()
	if a.tgs.cancel != nil {
		a.tgs.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.tgs.cancel, a.tgs.Bot, a.tgs.Err = cancel, "", ""
	a.tgs.mu.Unlock()
	if tok := a.tgToken(); tok != "" {
		go a.telegramLoop(ctx, tok)
	}
}

var tgGap = 1100 * time.Millisecond // between two messages to one chat

// tgPace keeps to Telegram's limit of about one message a second in a chat: it waits until this chat may be
// written to again and books the next slot.
func (a *App) tgPace(chat int64) {
	a.tgs.mu.Lock()
	if a.tgNext == nil {
		a.tgNext = map[int64]time.Time{}
	}
	wait := time.Until(a.tgNext[chat])
	if wait < 0 {
		wait = 0
	}
	a.tgNext[chat] = time.Now().Add(wait + tgGap)
	a.tgs.mu.Unlock()
	time.Sleep(wait)
}

// tgPost sends or edits one message as HTML. If Telegram cannot read the formatting, the same text goes out plain;
// if Telegram says "slow down", it waits as long as asked (up to half a minute) and tries once more.
func (a *App) tgPost(method string, p map[string]any, html string, out any) error {
	p["text"], p["parse_mode"] = html, "HTML"
	p["link_preview_options"] = map[string]any{"is_disabled": true}
	err := a.tg(method, p, out)
	if te, ok := err.(*tgError); ok && te.Retry > 0 && te.Retry <= 30 {
		time.Sleep(time.Duration(te.Retry) * time.Second)
		err = a.tg(method, p, out)
	}
	if te, ok := err.(*tgError); ok && te.Retry == 0 && strings.Contains(te.Desc, "parse") {
		delete(p, "parse_mode")
		p["text"] = tgPlain(html)
		err = a.tg(method, p, out)
	}
	return err
}

// tgSend sends an answer. A long one goes out as several messages, one a second; a code block is never cut in two.
func (a *App) tgSend(chat int64, text string) {
	for _, m := range tgMessages(text) {
		a.tgPace(chat)
		if err := a.tgPost("sendMessage", map[string]any{"chat_id": chat}, m, nil); err != nil {
			log.Print(err)
		}
	}
}

// tgStep is one entry of the trail of tools in the progress message: a tool name and how often it ran in a row.
type tgStep struct {
	name string
	n    int
}

// tgProgressText is the progress message: what the agent is doing now, what it said in this turn, and the trail
// of tools it has used so far (names only, repeats counted), so a tool that ran for a blink is still seen.
func tgProgressText(status, said string, trail []tgStep, running bool, turn int) string {
	var sb strings.Builder
	switch {
	case status != "":
		sb.WriteString("⏳ " + html.EscapeString(status))
	case running && len(trail) > 0:
		sb.WriteString("🔧 Running <b>" + html.EscapeString(trail[len(trail)-1].name) + "</b>…")
	case said != "":
		sb.WriteString("✍️ Writing…")
	default:
		sb.WriteString("💭 Thinking…")
	}
	if turn > 1 {
		fmt.Fprintf(&sb, "  <i>turn %d</i>", turn)
	}
	if said != "" {
		if rs := []rune(said); len(rs) > 320 { // the newest part of a long text
			said = "…" + string(rs[len(rs)-320:])
		}
		sb.WriteString("\n<blockquote>" + html.EscapeString(said) + "</blockquote>")
	}
	if len(trail) > 0 {
		show, lead := trail, ""
		if len(show) > 6 {
			show, lead = show[len(show)-6:], "… → "
		}
		var names []string
		for _, t := range show {
			if t.n > 1 {
				names = append(names, fmt.Sprintf("%s ×%d", html.EscapeString(t.name), t.n))
			} else {
				names = append(names, html.EscapeString(t.name))
			}
		}
		sb.WriteString("\n<code>" + lead + strings.Join(names, " → ") + "</code>")
	}
	return sb.String()
}

// tgProgress shows what the agent is doing in one Telegram message that is edited as the run goes on, and removes
// it when the run ends. Under it is a Stop button. Meanwhile the chat shows "typing…". Edits are at least 3 seconds apart and only happen
// when the text changed, which stays far below Telegram's limits; if Telegram still asks to slow down, the next
// edit waits as long as it says.
func (a *App) tgProgress(chat int64, r *Run) (done func()) {
	var mu sync.Mutex
	var said strings.Builder // the assistant's words in this turn
	var trail []tgStep       // every tool of the run so far
	status, running, turn := "", false, 0
	render := func() string {
		mu.Lock()
		defer mu.Unlock()
		return tgProgressText(status, strings.TrimSpace(said.String()), trail, running, turn)
	}
	typing := func() { a.tg("sendChatAction", map[string]any{"chat_id": chat, "action": "typing"}, nil) }
	typing()
	var msg struct {
		ID int64 `json:"message_id"`
	}
	sent := render()
	a.tgPace(chat)
	if err := a.tgPost("sendMessage", map[string]any{"chat_id": chat, "disable_notification": true, "reply_markup": tgStopKeys}, sent, &msg); err != nil || msg.ID == 0 {
		return func() {}
	}
	stop, finished := make(chan struct{}), make(chan struct{})
	go func() { // the editor: one edit at most every 3 seconds
		defer close(finished)
		gap := 3 * time.Second
		if chat < 0 { // a group: Telegram allows a bot about 20 messages a minute there, so edit less often
			gap = 6 * time.Second
		}
		notBefore := time.Now().Add(gap)
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for n := 1; ; n++ {
			select {
			case <-stop:
				return
			case <-t.C:
			}
			if n%5 == 0 { // Telegram shows "typing…" for about five seconds after each call
				typing()
			}
			text := render()
			if text == sent || time.Now().Before(notBefore) {
				continue
			}
			err := a.tg("editMessageText", map[string]any{"chat_id": chat, "message_id": msg.ID, "text": text, "parse_mode": "HTML",
				"link_preview_options": map[string]any{"is_disabled": true}, "reply_markup": tgStopKeys}, nil)
			sent, notBefore = text, time.Now().Add(gap)
			if te, ok := err.(*tgError); ok && te.Retry > 0 {
				notBefore = time.Now().Add(time.Duration(te.Retry+1) * time.Second)
				sent = "" // not shown: try again after the wait
			}
		}
	}()
	if r.stream != nil {
		go r.stream.follow(r.ctx, func(e Event) {
			mu.Lock()
			defer mu.Unlock()
			switch e["type"] {
			case "status":
				status = fmt.Sprint(e["text"])
			case "user_msg": // the user wrote while the agent works
				status = "📩 Got your message, carrying on"
			case "step": // a new turn: its words replace the last turn's, the trail of tools stays
				said.Reset()
				status, running = "", false
				if n, ok := e["n"].(int); ok {
					turn = n + 1
				}
			case "delta":
				said.WriteString(fmt.Sprint(e["text"]))
			case "tool_start":
				name := fmt.Sprint(e["name"])
				if l, _ := e["label"].(string); l != "" { // a shell command the agent named after its purpose
					name = l
				}
				if len(trail) > 0 && trail[len(trail)-1].name == name {
					trail[len(trail)-1].n++
				} else {
					trail = append(trail, tgStep{name, 1})
				}
				running = true
			case "tool_end":
				running = false
			}
		})
	}
	return func() {
		close(stop)
		<-finished
		a.tg("deleteMessage", map[string]any{"chat_id": chat, "message_id": msg.ID}, nil)
	}
}

// Telegram access is an allow-list: unknown chats are parked as "pending" until approved, on the web page or
// with the buttons an approved chat is sent (see tgKnock).
func (a *App) tgAllowed() map[string]string {
	m := map[string]string{}
	json.Unmarshal([]byte(a.setting("tg_allowed", "{}")), &m)
	for _, id := range a.conf().TelegramAllowed {
		m[strconv.FormatInt(id, 10)] = "config.json"
	}
	return m
}

func (a *App) tgPending() map[string]string {
	m := map[string]string{}
	json.Unmarshal([]byte(a.setting("tg_pending", "{}")), &m)
	return m
}

func (a *App) telegramLoop(ctx context.Context, token string) {
	note := func(bot, e string) { // only the loop that is still the current one reports its state
		a.tgs.mu.Lock()
		if ctx.Err() == nil {
			a.tgs.Bot, a.tgs.Err = bot, e
		}
		a.tgs.mu.Unlock()
	}
	var me struct {
		Username string `json:"username"`
	}
	if err := tgCall(ctx, token, "getMe", map[string]any{}, &me); err != nil {
		if ctx.Err() == nil {
			log.Printf("telegram disabled: %v", err)
			note("", err.Error())
		}
		return
	}
	note("@"+me.Username, "")
	// the commands appear in Telegram's menu button, so nobody has to remember them
	var menu []map[string]string
	for _, c := range tgCommands {
		menu = append(menu, map[string]string{"command": c.name, "description": c.menu})
	}
	tgCall(ctx, token, "setMyCommands", map[string]any{"commands": menu}, nil)
	log.Printf("telegram bot @%s is polling", me.Username)
	offset, _ := strconv.ParseInt(a.setting("tg_offset", "0"), 10, 64)
	for {
		var ups []tgUpdate
		err := tgCall(ctx, token, "getUpdates", map[string]any{"offset": offset, "timeout": 50, "allowed_updates": []string{"message", "callback_query"}}, &ups)
		if ctx.Err() != nil {
			return // the token was changed or removed
		}
		if err != nil {
			log.Print(err)
			note("@"+me.Username, err.Error())
			time.Sleep(5 * time.Second)
			continue
		}
		note("@"+me.Username, "")
		for _, u := range ups {
			offset = u.UpdateID + 1
			a.setSetting("tg_offset", strconv.FormatInt(offset, 10))
			a.tgIncoming(u)
		}
	}
}

// tgMedia is the part of Telegram's document/voice/audio/video objects that we need.
type tgMedia struct {
	FileID   string `json:"file_id"`
	FileName string `json:"file_name"`
	MimeType string `json:"mime_type"`
}

// tgHandle gives one message (its words and its files) to the agent and brings the answer back to the chat.
func (a *App) tgHandle(chat int64, text string, media []tgFile) {
	var atts []int64
	spoken := false // the user sent a voice message: the answer is spoken as well as written
	for _, m := range media {
		att, err := a.tgDownload(m.ID, m.Name, m.Mime)
		if err != nil {
			log.Print(err)
			if m.Extra {
				continue
			}
			a.tgSend(chat, "I could not download that file from Telegram (files over 20 MB cannot be fetched by bots).")
			return
		}
		if err := a.accepts(att); err != nil {
			os.Remove(att.Path)
			a.db.Exec(`DELETE FROM attachments WHERE id=?`, att.ID)
			if m.Extra {
				continue
			}
			a.tgSend(chat, err.Error()+".")
			return
		}
		atts = append(atts, att.ID)
		spoken = spoken || fileKind(att.Mime, att.Name) == "audio"
	}
	if text == "" && len(atts) == 0 {
		return
	}
	// the agent is working: it gets the message and carries on. A chat that was not following the task yet
	// (it was started from the web page, or from another chat) now sees its progress and gets its answer too.
	if cur, joined := a.interject("telegram", text, atts, chat); cur != nil {
		if spoken {
			cur.inMu.Lock()
			cur.voiceTo[chat] = true
			cur.inMu.Unlock()
		}
		if joined {
			a.tgRuns.Store(chat, cur)
			done := a.tgProgress(chat, cur)
			<-cur.doneCh
			a.tgRuns.CompareAndDelete(chat, cur)
			done()
			a.tgAnswer(chat, cur, cur.Answer)
		}
		return
	}
	r := a.startRun("telegram", text, "agent", atts...)
	r.inMu.Lock()
	r.tgChats[chat] = true
	r.voiceTo[chat] = spoken
	r.inMu.Unlock()
	r.Spoken = spoken && a.use("tts").OK // the answer goes back as a voice message: written for the ear
	a.tgRuns.Store(chat, r)
	done := a.tgProgress(chat, r) // one message that says what the agent is doing, edited as it works
	ans, _ := a.execRun(r, text)
	a.tgRuns.CompareAndDelete(chat, r)
	done()
	a.tgAnswer(chat, r, ans)
}

// tgAnswer delivers a finished task to a chat: the text, the files, and the answer read aloud when the user
// spoke to the agent and a text-to-speech model is set.
func (a *App) tgAnswer(chat int64, r *Run, ans string) {
	a.tgSend(chat, ans)
	files := a.files(r.ID, "out")
	for _, f := range files {
		a.tgSendFile(chat, f)
	}
	r.inMu.Lock()
	spoken := r.voiceTo[chat]
	r.inMu.Unlock()
	for _, f := range files { // the agent already made audio for this answer itself
		spoken = spoken && !strings.HasPrefix(f.Mime, "audio/")
	}
	if !spoken || !a.use("tts").OK || r.Failed || strings.TrimSpace(ans) == "" {
		return
	}
	stop := make(chan struct{})
	go func() { // "recording a voice message…" under the bot's name while the audio is made
		for {
			a.tg("sendChatAction", map[string]any{"chat_id": chat, "action": "record_voice"}, nil)
			select {
			case <-stop:
				return
			case <-time.After(4 * time.Second):
			}
		}
	}()
	f, err := a.say(context.Background(), ans, "", "opus")
	close(stop)
	if err != nil {
		log.Printf("voice reply failed: %v", err)
		a.tgSend(chat, "I could not make the voice reply: "+clip(err.Error(), 200))
		return
	}
	a.tgSendFile(chat, f)
}

// tgBroadcast sends a message to every approved chat (used for scheduled tasks).
func (a *App) tgBroadcast(text string, files ...Attachment) {
	if a.tgToken() == "" {
		return
	}
	for key := range a.tgAllowed() {
		if id, err := strconv.ParseInt(key, 10, 64); err == nil {
			a.tgSend(id, text)
			for _, f := range files {
				a.tgSendFile(id, f)
			}
		}
	}
}
