package main

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"log"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// What the bot does around the agent: it reads what arrives (text, files, albums, replies, locations), answers
// the commands itself, puts buttons under its messages, and keeps the list of chats that may talk to it.

// tgUpdate is one thing Telegram reports: a message, or a tap on a button under one of the bot's messages.
type tgUpdate struct {
	UpdateID int64       `json:"update_id"`
	Message  *tgMessage  `json:"message"`
	Callback *tgCallback `json:"callback_query"`
}

type tgCallback struct {
	ID      string     `json:"id"`
	Data    string     `json:"data"`
	Message *tgMessage `json:"message"` // the message the button is under
}

type tgMessage struct {
	ID      int64  `json:"message_id"`
	Text    string `json:"text"`
	Caption string `json:"caption"`
	GroupID string `json:"media_group_id"` // the same for every photo or file of one album
	Photo   []struct {
		FileID string `json:"file_id"`
	} `json:"photo"`
	Document  *tgMedia `json:"document"`
	Voice     *tgMedia `json:"voice"`
	Audio     *tgMedia `json:"audio"`
	Video     *tgMedia `json:"video"`
	VideoNote *tgMedia `json:"video_note"`
	Location  *struct {
		Latitude  float64 `json:"latitude"`
		Longitude float64 `json:"longitude"`
	} `json:"location"`
	Venue *struct {
		Title   string `json:"title"`
		Address string `json:"address"`
	} `json:"venue"`
	Contact *struct {
		Phone     string `json:"phone_number"`
		FirstName string `json:"first_name"`
		LastName  string `json:"last_name"`
	} `json:"contact"`
	Chat struct {
		ID    int64  `json:"id"`
		Title string `json:"title"`
	} `json:"chat"`
	From struct {
		Username  string `json:"username"`
		FirstName string `json:"first_name"`
		IsBot     bool   `json:"is_bot"`
	} `json:"from"`
	ReplyTo *tgMessage `json:"reply_to_message"`
	Quote   *struct {
		Text string `json:"text"`
	} `json:"quote"` // the part of the earlier message the user picked out
}

// tgFile is a file a message carries. Extra marks one that came along from the message being replied to: it is
// left out without a word when it cannot be fetched or the model cannot read it.
type tgFile struct {
	ID, Name, Mime string
	Extra          bool
}

const tgMaxFetch = 20 << 20 // bots cannot download larger files

// files lists whatever media the message carries.
func (m *tgMessage) files() []tgFile {
	var out []tgFile
	if n := len(m.Photo); n > 0 {
		out = append(out, tgFile{ID: m.Photo[n-1].FileID, Name: "photo.jpg", Mime: "image/jpeg"})
	}
	for _, x := range []struct {
		f          *tgMedia
		name, mime string
	}{{m.Document, "", ""}, {m.Voice, "voice.oga", "audio/ogg"}, {m.Audio, "audio.mp3", "audio/mpeg"}, {m.Video, "video.mp4", "video/mp4"}, {m.VideoNote, "video_note.mp4", "video/mp4"}} {
		if x.f == nil {
			continue
		}
		f := tgFile{ID: x.f.FileID, Name: x.f.FileName, Mime: x.f.MimeType}
		if f.Name == "" {
			f.Name = x.name
		}
		if f.Mime == "" {
			f.Mime = x.mime
		}
		out = append(out, f)
	}
	return out
}

// words is the message as text: what was written, and a shared place or contact put into words.
func (m *tgMessage) words() string {
	parts := []string{strings.TrimSpace(m.Text + m.Caption)}
	if l := m.Location; l != nil {
		s := fmt.Sprintf("[The user shared a location: latitude %.6f, longitude %.6f", l.Latitude, l.Longitude)
		if v := m.Venue; v != nil {
			s += ", " + strings.TrimSpace(v.Title+", "+v.Address)
		}
		parts = append(parts, s+"]")
	}
	if c := m.Contact; c != nil {
		parts = append(parts, "[The user shared a contact: "+strings.TrimSpace(c.FirstName+" "+c.LastName)+", phone "+c.Phone+"]")
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

// who names the sender for the list of chats on the Settings page.
func (m *tgMessage) who() string {
	s := m.From.FirstName
	if m.From.Username != "" {
		s += " @" + m.From.Username
	}
	if m.Chat.Title != "" {
		s += " in " + m.Chat.Title
	}
	return strings.TrimSpace(s)
}

// tgWithQuote puts the earlier message the user is replying to in front of what they wrote, so "fix this" or
// "what about the second one" has something to point at. "/code" stays in front.
func tgWithQuote(text, quote string, own bool) string {
	who := "an earlier message"
	if own {
		who = "your earlier message"
	}
	block := "[The user is replying to " + who + ":]\n> " + strings.ReplaceAll(clip(quote, 1200), "\n", "\n> ") + "\n\n"
	if p, coding := codingPrefix(text); coding {
		return codeCmd + " " + block + p
	}
	return strings.TrimSpace(block + text)
}

var tgCmdName = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)

// tgParseCommand reads "/name rest" or "/name@bot rest". name is empty when the text is not a command; mine is
// false when it is addressed to another bot in the group.
func tgParseCommand(text, bot string) (name, rest string, mine bool) {
	if !strings.HasPrefix(text, "/") {
		return "", "", false
	}
	head := text
	if i := strings.IndexAny(text, " \n\t"); i >= 0 {
		head = text[:i]
	}
	n, at, addressed := strings.Cut(strings.ToLower(head[1:]), "@")
	if !tgCmdName.MatchString(n) {
		return "", "", false // a path like /usr/bin, not a command
	}
	if addressed && !strings.EqualFold("@"+at, bot) {
		return n, "", false
	}
	return n, text[len(head):], true
}

// tgIncoming takes one update from Telegram.
func (a *App) tgIncoming(u tgUpdate) {
	if u.Callback != nil {
		go a.tgTapped(u.Callback)
		return
	}
	m := u.Message
	if m == nil {
		return
	}
	text, media := m.words(), m.files()
	if text == "" && len(media) == 0 {
		return
	}
	chat := m.Chat.ID
	if _, ok := a.tgAllowed()[strconv.FormatInt(chat, 10)]; !ok {
		a.tgKnock(m)
		return
	}
	if name, rest, mine := tgParseCommand(text, a.tgStatus("bot")); name != "" {
		if !mine {
			return
		}
		if c := tgCommand(name); c != nil && len(media) == 0 {
			go c.run(a, chat, strings.TrimSpace(rest))
			return
		}
		text = "/" + name + rest // "/code@bot fix it" reaches the agent as "/code fix it"
	}
	if r := m.ReplyTo; r != nil {
		quote := r.words()
		if m.Quote != nil && strings.TrimSpace(m.Quote.Text) != "" {
			quote = strings.TrimSpace(m.Quote.Text)
		}
		if quote != "" {
			text = tgWithQuote(text, quote, r.From.IsBot)
		}
		if len(media) == 0 { // "what is in this picture?" as a reply to the picture
			for _, f := range r.files() {
				f.Extra = true
				media = append(media, f)
			}
		}
	}
	if m.GroupID != "" {
		a.tgCollect(strconv.FormatInt(chat, 10)+":"+m.GroupID, chat, text, media)
		return
	}
	go a.tgHandle(chat, text, media)
}

// tgAlbum is a set of photos or files sent together. Telegram delivers each as a message of its own; they are
// held here until no more arrive, and then go to the agent as one task.
type tgAlbum struct {
	chat  int64
	text  []string
	media []tgFile
	timer *time.Timer
}

var tgAlbumWait = 1500 * time.Millisecond

func (a *App) tgCollect(key string, chat int64, text string, media []tgFile) {
	a.tgs.mu.Lock()
	defer a.tgs.mu.Unlock()
	al := a.tgs.albums[key]
	if al == nil {
		al = &tgAlbum{chat: chat}
		if a.tgs.albums == nil {
			a.tgs.albums = map[string]*tgAlbum{}
		}
		a.tgs.albums[key] = al
		al.timer = time.AfterFunc(tgAlbumWait, func() {
			a.tgs.mu.Lock()
			if a.tgs.albums[key] != al { // already handed over
				a.tgs.mu.Unlock()
				return
			}
			delete(a.tgs.albums, key)
			text, media := strings.Join(al.text, "\n"), al.media
			a.tgs.mu.Unlock()
			a.tgHandle(al.chat, text, media)
		})
	} else {
		al.timer.Reset(tgAlbumWait)
	}
	if text != "" {
		al.text = append(al.text, text)
	}
	al.media = append(al.media, media...)
}

// ---- who may talk to the bot ----

// tgAccess changes the lists of approved and waiting chats: "approve" a waiting chat, "add" one by its number,
// or "remove" one from both. It returns the name the chat was known by.
func (a *App) tgAccess(action, chat string) string {
	a.tgs.access.Lock()
	defer a.tgs.access.Unlock()
	allowed, pending := map[string]string{}, a.tgPending()
	json.Unmarshal([]byte(a.setting("tg_allowed", "{}")), &allowed)
	name := pending[chat]
	if name == "" {
		name = allowed[chat]
	}
	switch action {
	case "add":
		allowed[chat] = "added by hand"
	case "approve":
		allowed[chat] = pending[chat]
	case "remove":
		delete(allowed, chat)
	}
	delete(pending, chat)
	b1, _ := json.Marshal(allowed)
	b2, _ := json.Marshal(pending)
	a.setSetting("tg_allowed", string(b1))
	a.setSetting("tg_pending", string(b2))
	a.hub.publish(Event{"type": "telegram"})
	return name
}

// tgKnock handles a message from a chat that is not approved: the chat is put on the waiting list and told so,
// and the first time every approved chat is asked, with buttons, whether to let it in.
func (a *App) tgKnock(m *tgMessage) {
	chat := m.Chat.ID
	key, who := strconv.FormatInt(chat, 10), m.who()
	a.tgs.access.Lock()
	p := a.tgPending()
	_, known := p[key]
	if !known && len(p) >= 50 { // strangers cannot fill the list without end
		a.tgs.access.Unlock()
		return
	}
	p[key] = who
	b, _ := json.Marshal(p)
	a.setSetting("tg_pending", string(b))
	a.tgs.access.Unlock()
	go func() {
		a.tgSay(chat, "This chat is not approved yet. The owner can approve it from a chat that already is, or on the agent's web page: Settings → Telegram, chat <code>"+key+"</code>.", nil)
		if known {
			return
		}
		a.hub.publish(Event{"type": "telegram"})
		ask := "🔔 <b>A new chat wants to talk to me</b>\n" + html.EscapeString(who) + " · chat <code>" + key + "</code>\n\nApprove only someone you trust: an approved chat can use everything I can do on this computer."
		keys := tgKeys([]tgKey{{"✅ Approve", "ok:" + key}, {"🚫 Deny", "no:" + key}})
		for id := range a.tgAllowed() {
			if n, err := strconv.ParseInt(id, 10, 64); err == nil {
				a.tgSay(n, ask, keys)
			}
		}
	}()
}

// ---- buttons ----

type tgKey struct {
	Text string `json:"text"`
	Data string `json:"callback_data"` // what comes back when it is tapped; Telegram allows 64 bytes
}

// tgKeys is the set of buttons under a message, row by row. With no rows it takes the buttons away.
func tgKeys(rows ...[]tgKey) map[string]any {
	if rows == nil {
		rows = [][]tgKey{}
	}
	return map[string]any{"inline_keyboard": rows}
}

var tgStopKeys = tgKeys([]tgKey{{"⏹ Stop", "stop"}})

// tgSay sends one message written in Telegram's HTML, with buttons if any, and returns its number.
func (a *App) tgSay(chat int64, htmlText string, keys map[string]any) int64 {
	p := map[string]any{"chat_id": chat}
	if keys != nil {
		p["reply_markup"] = keys
	}
	var msg struct {
		ID int64 `json:"message_id"`
	}
	a.tgPace(chat)
	if err := a.tgPost("sendMessage", p, htmlText, &msg); err != nil {
		log.Print(err)
	}
	return msg.ID
}

// tgShow sends a message that has buttons: one of the menus below.
func (a *App) tgShow(chat int64, menu func() (string, map[string]any)) {
	text, keys := menu()
	a.tgSay(chat, text, keys)
}

// tgRedraw replaces the text and the buttons of a message the bot sent before.
func (a *App) tgRedraw(chat, msg int64, htmlText string, keys map[string]any) {
	if keys == nil {
		keys = tgKeys()
	}
	err := a.tgPost("editMessageText", map[string]any{"chat_id": chat, "message_id": msg, "reply_markup": keys}, htmlText, nil)
	if err != nil && !strings.Contains(err.Error(), "not modified") {
		log.Print(err)
	}
}

// tgStop stops the task this chat is following, or else the one the agent is working on for the web page.
func (a *App) tgStop(chat int64) bool {
	if v, ok := a.tgRuns.Load(chat); ok && v.(*Run).stream != nil {
		v.(*Run).stream.cancel()
		return true
	}
	if r := a.cur.Load(); r != nil && r.By == "agent" && r.stream != nil && (r.Channel == "web" || r.Channel == "telegram") {
		r.stream.cancel()
		return true
	}
	return false
}

// tgTapped answers a tap on a button. Only approved chats have buttons that do anything.
func (a *App) tgTapped(cb *tgCallback) {
	note := func(text string) { // the small notice Telegram shows over the chat; it also ends the button's spinner
		a.tg("answerCallbackQuery", map[string]any{"callback_query_id": cb.ID, "text": text}, nil)
	}
	if cb.Message == nil {
		note("This message is too old. Send the command again.")
		return
	}
	chat, msg := cb.Message.Chat.ID, cb.Message.ID
	if _, ok := a.tgAllowed()[strconv.FormatInt(chat, 10)]; !ok {
		note("This chat is not approved.")
		return
	}
	redraw := func(text string, keys map[string]any) { a.tgRedraw(chat, msg, text, keys) }
	op, arg, _ := strings.Cut(cb.Data, ":")
	id, _ := strconv.ParseInt(arg, 10, 64)
	switch op {
	case "stop":
		if a.tgStop(chat) {
			note("Stopping…")
		} else {
			note("Nothing is running.")
			a.tgRedraw(chat, msg, "Nothing is running.", nil)
		}
	case "ok", "no":
		who, waiting := a.tgPending()[arg]
		label := strings.TrimSpace(html.EscapeString(who) + " · chat <code>" + html.EscapeString(arg) + "</code>")
		switch {
		case !waiting:
			note("Already answered.")
			a.tgRedraw(chat, msg, "Already answered: "+label, nil)
		case op == "ok":
			a.tgAccess("approve", arg)
			note("Approved")
			a.tgRedraw(chat, msg, "✅ Approved: "+label, nil)
			a.tgSay(id, "Approved. You can talk to me now. /help shows what I can do.", nil)
		default:
			a.tgAccess("remove", arg)
			note("Denied")
			a.tgRedraw(chat, msg, "🚫 Denied: "+label, nil)
		}
	case "m":
		refs := a.chatRefs()
		if arg == "" || id < 0 || int(id) >= len(refs) {
			note("That model is no longer in the list.")
		} else if err := a.setRole("agent", refs[id], a.setup().Agent.Effort); err != nil {
			note(err.Error())
		} else {
			_, model, _ := strings.Cut(refs[id], "/")
			note("Model: " + model)
		}
		redraw(a.tgModelMenu())
	case "t":
		u := a.use("agent")
		if arg != "" && !has(effortsFor(u.Def), arg) {
			note("This model does not have that level.")
		} else if err := a.setRole("agent", a.setup().Agent.Model, arg); err != nil {
			note(err.Error())
		} else if arg == "" {
			note("Thinking: the model's own default")
		} else {
			note("Thinking: " + arg)
		}
		redraw(a.tgThinkMenu())
	case "rp": // pause or resume a reminder
		a.db.Exec(`UPDATE schedules SET enabled=1-enabled WHERE id=?`, id)
		a.hub.publish(Event{"type": "schedule"})
		note("Done")
		redraw(a.tgTasksMenu())
	case "rd": // delete a reminder: asked once more first
		var title string
		if a.db.QueryRow(`SELECT title FROM schedules WHERE id=?`, id).Scan(&title) != nil {
			note("That reminder is gone.")
			redraw(a.tgTasksMenu())
			return
		}
		note("")
		a.tgRedraw(chat, msg, fmt.Sprintf("Delete reminder #%d <b>%s</b>?", id, html.EscapeString(title)),
			tgKeys([]tgKey{{"🗑 Yes, delete it", "rx:" + arg}, {"Keep it", "rl"}}))
	case "rx":
		a.db.Exec(`DELETE FROM schedules WHERE id=?`, id)
		a.hub.publish(Event{"type": "schedule"})
		note("Deleted")
		redraw(a.tgTasksMenu())
	case "rl":
		note("")
		redraw(a.tgTasksMenu())
	default:
		note("")
	}
}

// ---- commands ----

type tgCmd struct {
	name, menu string // menu is the line in Telegram's menu button and in /help
	run        func(a *App, chat int64, arg string)
}

// tgCommands are the commands the bot answers itself, in the order of Telegram's menu button. Anything else
// that starts with "/" goes to the agent as a message ("/code" in front of a task asks for coding mode).
var tgCommands []tgCmd

func init() {
	tgCommands = []tgCmd{
		{"new", "Start a fresh conversation", func(a *App, chat int64, _ string) {
			a.newConversation("telegram")
			a.tgSay(chat, "New conversation, here and on the web page. I start without the last messages; my memory is still there.", nil)
		}},
		{"stop", "Stop the task that is running", func(a *App, chat int64, _ string) {
			if a.tgStop(chat) {
				a.tgSay(chat, "Stopping.", nil)
			} else {
				a.tgSay(chat, "Nothing is running.", nil)
			}
		}},
		{"status", "What I am doing right now", (*App).tgCmdStatus},
		{"model", "Choose the model I work with", func(a *App, chat int64, _ string) { a.tgShow(chat, a.tgModelMenu) }},
		{"think", "Choose how hard I think", func(a *App, chat int64, _ string) { a.tgShow(chat, a.tgThinkMenu) }},
		{"tasks", "Reminders: pause, resume, delete", func(a *App, chat int64, _ string) { a.tgShow(chat, a.tgTasksMenu) }},
		{"memory", "Look something up in my memory", (*App).tgCmdMemory},
		{"stats", "Usage today and this week", (*App).tgCmdStats},
		{"help", "What I can do here", (*App).tgCmdHelp},
		{"start", "", (*App).tgCmdHelp},
	}
}

func tgCommand(name string) *tgCmd {
	for i := range tgCommands {
		if tgCommands[i].name == name {
			return &tgCommands[i]
		}
	}
	return nil
}

// tgHelpLines is the list of commands, for /help and for the Settings page.
func tgHelpLines() [][2]string {
	var out [][2]string
	for _, c := range tgCommands {
		if c.menu != "" {
			out = append(out, [2]string{"/" + c.name, c.menu})
		}
	}
	return append(out, [2]string{codeCmd + " …", "In front of a message: that one task in coding mode (larger context, more turns)"})
}

func (a *App) tgCmdHelp(chat int64, _ string) {
	var sb strings.Builder
	sb.WriteString("<b>Hi, I'm ready.</b>\nWrite or speak to me. You can send photos, files, several at once, or a location. Reply to an earlier message to point me at it. While I work, write again to add something, or tap Stop.\n")
	for _, l := range tgHelpLines() {
		sb.WriteString("\n" + l[0] + " — " + html.EscapeString(l[1]))
	}
	a.tgSay(chat, sb.String(), nil)
}

func (a *App) tgCmdStatus(chat int64, _ string) {
	var sb strings.Builder
	var keys map[string]any
	if r := a.cur.Load(); r != nil {
		took := time.Since(r.start).Round(time.Second)
		switch {
		case r.By != "agent":
			fmt.Fprintf(&sb, "🧠 <b>Mind-wire is tidying my memory</b> (%s so far). A message from you comes first.", took)
		case r.Channel == "schedule":
			fmt.Fprintf(&sb, "⏰ <b>Working on a reminder</b> for %s.", took)
		default:
			var prompt string
			a.db.QueryRow(`SELECT prompt FROM runs WHERE id=?`, r.ID).Scan(&prompt)
			fmt.Fprintf(&sb, "⏳ <b>Working</b> for %s", took)
			if r.Coding {
				sb.WriteString(", in coding mode")
			}
			sb.WriteString("\n<blockquote>" + html.EscapeString(clip(strings.TrimSpace(prompt), 300)) + "</blockquote>")
			keys = tgStopKeys
		}
	} else {
		sb.WriteString("💤 <b>Idle.</b> Nothing is running.")
	}
	u, s := a.use("agent"), a.setup()
	if u.OK {
		level := u.Effort
		if level == "" {
			level = "the model's own default"
		}
		fmt.Fprintf(&sb, "\n\nModel: <code>%s</code> (%s)\nThinking: %s", html.EscapeString(u.Model), html.EscapeString(u.Name), level)
	} else {
		sb.WriteString("\n\nNo model is chosen yet: " + html.EscapeString(s.Agent.Model) + ". Use /model, or Settings on the web page.")
	}
	var reminders, memories int
	a.db.QueryRow(`SELECT COUNT(*) FROM schedules WHERE enabled=1`).Scan(&reminders)
	a.db.QueryRow(`SELECT COUNT(*) FROM nodes WHERE status='active' AND kind!='working_state'`).Scan(&memories)
	fmt.Fprintf(&sb, "\nReminders waiting: %d\nMemories: %d", reminders, memories)
	a.tgSay(chat, sb.String(), keys)
}

// chatRefs lists the chat models of every provider as "provider/model", in the order of the Settings page.
func (a *App) chatRefs() []string {
	var refs []string
	for _, p := range a.setup().Providers {
		for _, m := range p.Models {
			if m.Type == "chat" {
				refs = append(refs, p.ID+"/"+m.ID)
			}
		}
	}
	return refs
}

func (a *App) tgModelMenu() (string, map[string]any) {
	s := a.setup()
	refs := a.chatRefs()
	if len(refs) == 0 {
		return "No chat model is set up yet. Add one on the web page: Settings → APIs.", nil
	}
	var rows [][]tgKey
	for i, ref := range refs {
		if i == 40 {
			break
		}
		label := ref[strings.Index(ref, "/")+1:]
		if p, _, ok := s.find(ref, "chat"); ok && len(s.Providers) > 1 {
			label += " · " + p.Name
		}
		if ref == s.Agent.Model {
			label = "✓ " + label
		}
		rows = append(rows, []tgKey{{clip(label, 56), "m:" + strconv.Itoa(i)}})
	}
	return "<b>Model for the agent</b>\nNow: <code>" + html.EscapeString(a.use("agent").Model) + "</code>\nTap another to switch. A task that is already running keeps the model it started with.", tgKeys(rows...)
}

func (a *App) tgThinkMenu() (string, map[string]any) {
	u := a.use("agent")
	if !u.OK {
		return "No model is chosen yet. Use /model first.", nil
	}
	tick := func(label string, on bool) string {
		if on {
			return "✓ " + label
		}
		return label
	}
	row := []tgKey{{tick("default", u.Effort == ""), "t:"}}
	for _, l := range effortsFor(u.Def) {
		row = append(row, tgKey{tick(l, u.Effort == l), "t:" + l})
	}
	var rows [][]tgKey
	for len(row) > 4 { // four buttons fit side by side on a phone
		rows, row = append(rows, row[:4]), row[4:]
	}
	now := u.Effort
	if now == "" {
		now = "the model's own default"
	}
	return "<b>Thinking level</b> for <code>" + html.EscapeString(u.Model) + "</code>\nNow: " + now + "\nA higher level thinks longer before it answers and uses more tokens.", tgKeys(append(rows, row)...)
}

func (a *App) tgTasksMenu() (string, map[string]any) {
	const show = 8
	list := a.q(`SELECT id, title, next_run, repeat_minutes, until, max_runs, fired, enabled, model FROM schedules ORDER BY enabled DESC, next_run LIMIT ?`, show)
	if len(list) == 0 {
		return "<b>Reminders</b>\nNone yet. Just ask me, for example: “remind me every weekday at 8 to check the weather”.", nil
	}
	var total int
	a.db.QueryRow(`SELECT COUNT(*) FROM schedules`).Scan(&total)
	n := func(v any) int64 { i, _ := v.(int64); return i }
	var sb strings.Builder
	sb.WriteString("<b>Reminders</b>")
	var rows [][]tgKey
	for _, s := range list {
		id := strconv.FormatInt(n(s["id"]), 10)
		rhythm := repeatText(n(s["repeat_minutes"]), fmt.Sprint(s["until"]), n(s["max_runs"]), n(s["fired"]))
		if m := a.scheduleModelName(fmt.Sprint(s["model"])); m != "" { // a reminder with its own model
			rhythm += " · " + html.EscapeString(m)
		}
		toggle := tgKey{"⏸ Pause #" + id, "rp:" + id}
		if n(s["enabled"]) == 1 {
			fmt.Fprintf(&sb, "\n\n#%s <b>%s</b>\n⏰ %s · %s", id, html.EscapeString(clip(fmt.Sprint(s["title"]), 80)), localTime(fmt.Sprint(s["next_run"])), rhythm)
		} else {
			fmt.Fprintf(&sb, "\n\n#%s <b>%s</b>\n⏸ switched off · %s", id, html.EscapeString(clip(fmt.Sprint(s["title"]), 80)), rhythm)
			toggle = tgKey{"▶ Resume #" + id, "rp:" + id}
		}
		rows = append(rows, []tgKey{toggle, {"🗑 Delete #" + id, "rd:" + id}})
	}
	if total > show {
		fmt.Fprintf(&sb, "\n\n…and %d more on the web page (Tasks).", total-show)
	}
	return sb.String(), tgKeys(rows...)
}

func (a *App) tgCmdMemory(chat int64, arg string) {
	if arg == "" {
		a.tgSay(chat, "Write what to look for after the command, for example:\n<code>/memory wifi password</code>", nil)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	nodes, err := a.mem.Search(ctx, Find{Query: arg, K: 5})
	if err != nil {
		a.tgSay(chat, "I could not search my memory: "+html.EscapeString(clip(err.Error(), 200)), nil)
		return
	}
	if len(nodes) == 0 {
		a.tgSay(chat, "Nothing in my memory matches “"+html.EscapeString(clip(arg, 100))+"”.", nil)
		return
	}
	var sb strings.Builder
	sb.WriteString("<b>Memory:</b> " + html.EscapeString(clip(arg, 100)))
	for i, n := range nodes {
		tag := n.Kind
		if n.Score >= 0 {
			tag += fmt.Sprintf(" · %.0f%% match", n.Score)
		}
		body := n.Body
		if len([]rune(body)) > 320 && n.Summary != "" {
			body = n.Summary
		}
		fmt.Fprintf(&sb, "\n\n<b>%d. %s</b>  <i>%s</i>\n%s", i+1, html.EscapeString(clip(n.Title, 100)), html.EscapeString(tag), html.EscapeString(clip(strings.TrimSpace(body), 320)))
	}
	a.tgSay(chat, sb.String(), nil)
}

// tgCount writes a number of tokens the short way: 950, 12.3k, 4.6M.
func tgCount(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 10_000:
		return fmt.Sprintf("%.0fk", float64(n)/1e3)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	}
	return strconv.FormatInt(n, 10)
}

func (a *App) tgCmdStats(chat int64, _ string) {
	line := func(label, since string) string {
		var runs, in, out, tools int64
		var cost float64
		a.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(prompt_tokens),0), COALESCE(SUM(completion_tokens),0), COALESCE(SUM(tool_calls),0), COALESCE(SUM(cost),0)
			FROM runs WHERE channel!='mindwire' AND started_at >= ?`, since).Scan(&runs, &in, &out, &tools, &cost)
		s := fmt.Sprintf("<b>%s</b>: %d tasks, %s tokens in, %s out, %d tool calls", label, runs, tgCount(in), tgCount(out), tools)
		if cost > 0 {
			s += fmt.Sprintf(", cost %.2f", cost)
		}
		return s
	}
	var nodes, edges int
	a.db.QueryRow(`SELECT COUNT(*) FROM nodes WHERE kind!='working_state'`).Scan(&nodes)
	a.db.QueryRow(`SELECT COUNT(*) FROM edges`).Scan(&edges)
	day := time.Now().UTC()
	a.tgSay(chat, line("Today", day.Format("2006-01-02"))+"\n"+line("Last 7 days", day.AddDate(0, 0, -6).Format("2006-01-02"))+
		fmt.Sprintf("\n<b>Memory</b>: %d memories, %d connections", nodes, edges)+"\n<i>Days are counted in UTC. Mind-wire's own work is not included.</i>", nil)
}
