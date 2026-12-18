package main

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const tsLayout = "2006-01-02T15:04:05Z"

func parseLocal(s string) (time.Time, error) {
	s = strings.TrimSpace(strings.Replace(s, "T", " ", 1))
	for _, layout := range []string{"2006-01-02 15:04", "2006-01-02 15:04:05"} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("bad time %q", s)
}

// Schedule is a reminder: once (RepeatMin 0), or every RepeatMin minutes, optionally only until a time (Until)
// and/or only a number of times (Times). Model is the chat model it runs on, as the agent or the page names it,
// with a thinking level (Effort); empty is the agent's own model at the time the reminder is due.
type Schedule struct {
	Title, Note, By string
	At, Until       time.Time
	RepeatMin       int
	Times           int
	Model, Effort   string
}

func (a *App) addSchedule(s Schedule) (int64, error) {
	if strings.TrimSpace(s.Note) == "" {
		return 0, fmt.Errorf("a note is required: what to do when the reminder is due")
	}
	if s.Title == "" {
		s.Title = clip(s.Note, 50)
	}
	s.RepeatMin, s.Times = max(s.RepeatMin, 0), max(s.Times, 0)
	if s.RepeatMin == 0 && s.At.Before(time.Now().Add(-time.Minute)) {
		return 0, fmt.Errorf("that time is in the past (now is %s)", time.Now().Format("2006-01-02 15:04"))
	}
	until := ""
	if s.RepeatMin == 0 {
		s.Times = 0 // "once" needs no limits
	} else if !s.Until.IsZero() {
		if s.Until.Before(s.At) {
			return 0, fmt.Errorf("until is before the first wake-up")
		}
		until = s.Until.UTC().Format(tsLayout)
	}
	model, effort, err := a.pinModel(s.Model, s.Effort)
	if err != nil {
		return 0, err
	}
	// a model fills in optional arguments out of habit, often with its own name. That is not a wish to keep this
	// reminder on that model when the user later gives the agent another one. The user pins it in the Tasks tab.
	if s.By != "user" && model == a.setup().Agent.Model {
		model, effort = "", ""
	}
	res, err := a.db.Exec(`INSERT INTO schedules(title,prompt,next_run,repeat_minutes,until,max_runs,created_by,created_at,model,effort) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		s.Title, s.Note, s.At.UTC().Format(tsLayout), s.RepeatMin, until, s.Times, s.By, now(), model, effort)
	if err != nil {
		return 0, err
	}
	a.hub.publish(Event{"type": "schedule"})
	return res.LastInsertId()
}

// schedulerLoop fires due tasks and makes the daily backup.
func (a *App) schedulerLoop() {
	filled := time.Now()
	for {
		for _, s := range a.q(`SELECT id, title, prompt, next_run, repeat_minutes FROM schedules WHERE enabled=1 AND state!='running' AND next_run<=? ORDER BY next_run`, now()) {
			id, rep := s["id"].(int64), s["repeat_minutes"].(int64)
			// a repeating task moves forward BEFORE it runs, so a slow run can never fire it twice.
			// The task is marked 'running' and only marked finished when the run ends: after a crash it is picked up again.
			if rep > 0 {
				next, _ := time.Parse(tsLayout, fmt.Sprint(s["next_run"]))
				for !next.After(time.Now()) {
					next = next.Add(time.Duration(rep) * time.Minute)
				}
				a.db.Exec(`UPDATE schedules SET next_run=? WHERE id=?`, next.UTC().Format(tsLayout), id)
			}
			a.db.Exec(`UPDATE schedules SET state='running', attempts=attempts+1, fired=fired+1 WHERE id=?`, id)
			go a.runSchedule(id, fmt.Sprint(s["title"]), fmt.Sprint(s["prompt"]), true)
		}
		if last, _ := time.Parse(tsLayout, a.setting("last_backup", "")); time.Since(last) > 24*time.Hour {
			if _, err := a.backup(); err != nil {
				log.Printf("backup failed: %v", err)
			} else {
				a.prune()
			}
		}
		if time.Since(filled) > 10*time.Minute {
			filled = time.Now()
			go a.backfill() // memories written or changed while the embedding server did not answer
		}
		time.Sleep(20 * time.Second)
	}
}

// a finished wake-up switches the reminder off when it was a one-off, when it has fired its set number of times,
// or when the next wake-up would fall after its end time
const scheduleDone = `UPDATE schedules SET state='', attempts=0, enabled=CASE
	WHEN repeat_minutes=0 OR (max_runs>0 AND fired>=max_runs) OR (until!='' AND next_run>until) THEN 0 ELSE enabled END WHERE id=?`

func localTime(ts string) string {
	t, err := time.Parse(tsLayout, ts)
	if err != nil {
		return ts
	}
	return t.Local().Format("2006-01-02 15:04")
}

// repeatText describes a reminder's rhythm and limits in words.
func repeatText(rep int64, until string, maxRuns, fired int64) string {
	if rep == 0 {
		return "once"
	}
	s := fmt.Sprintf("every %d min", rep)
	if maxRuns > 0 {
		s += fmt.Sprintf(", %d of %d times done", fired, maxRuns)
	}
	if until != "" {
		s += ", until " + localTime(until)
	}
	return s
}

// scheduleUse is the model a reminder runs on: the one chosen for it, or the agent's. A chosen model that is no
// longer in Settings does not stop the reminder: it runs on the agent's model, and the note (for the user) says so.
func (a *App) scheduleUse(id int64) (Use, string) {
	var model, effort string
	a.db.QueryRow(`SELECT model, effort FROM schedules WHERE id=?`, id).Scan(&model, &effort)
	if model == "" {
		return a.use("agent"), ""
	}
	s := a.setup()
	if u := s.resolve(Choice{Model: model, Effort: effort}, "chat"); u.OK {
		return u, ""
	}
	u := a.use("agent")
	_, name, _ := strings.Cut(model, "/")
	log.Printf("scheduled task #%d: its model %s is no longer in Settings, running on %s", id, name, u.Model)
	return u, fmt.Sprintf("[The model chosen for this reminder (%s) is no longer in Settings, so it ran on %s. Choose another in the Tasks tab.]", name, u.Model)
}

// scheduleModelName is a reminder's own model as shown in a list of reminders ("" when it has none).
func (a *App) scheduleModelName(ref string) string {
	if ref == "" {
		return ""
	}
	s := a.setup()
	if _, names := s.chatNames(); names[ref] != "" {
		return names[ref]
	}
	_, name, _ := strings.Cut(ref, "/")
	return name + " (no longer in Settings: the agent's model is used)"
}

// runSchedule carries out one task. due is true when the scheduler fired it (false for "Run now" in the web UI).
// A due task that fails (model server down, network) is tried once more after five minutes.
func (a *App) runSchedule(id int64, title, prompt string, due bool) {
	text := fmt.Sprintf("[Reminder #%d \"%s\" is due now. It was set earlier, with this note about what to check and do. Carry it out and write the message the user should receive.]\n%s", id, title, prompt)
	u, note := a.scheduleUse(id)
	ans, runID, err := a.HandleOn(u, "schedule", text)
	if a.closing.Load() {
		return // shut down in the middle: the reminder stays marked as running and is carried out at the next start
	}
	if err != nil && due && !errors.Is(err, context.Canceled) {
		log.Printf("scheduled task #%d failed (%v): trying once more in 5 minutes", id, err)
		time.Sleep(5 * time.Minute)
		u, note = a.scheduleUse(id) // the models may have changed meanwhile
		ans, runID, _ = a.HandleOn(u, "schedule", text)
	}
	if note != "" {
		ans += "\n\n" + note
	}
	a.db.Exec(`UPDATE schedules SET last_run=?, last_run_id=?, runs=runs+1 WHERE id=?`, now(), runID, id)
	if due {
		a.db.Exec(scheduleDone, id)
	}
	a.hub.publish(Event{"type": "schedule"})
	a.tgBroadcast("⏰ "+title+"\n\n"+ans, a.files(runID, "out")...)
}

// recoverSchedules runs at start-up: a task that was being carried out when the process stopped is run again.
// After two interrupted attempts it is given up, so a task that crashes the agent cannot do so forever.
func (a *App) recoverSchedules() {
	for _, s := range a.q(`SELECT id, title, prompt, attempts FROM schedules WHERE state='running'`) {
		id := s["id"].(int64)
		if n, _ := s["attempts"].(int64); n >= 2 {
			log.Printf("scheduled task #%d was interrupted twice: giving up on this run", id)
			a.db.Exec(scheduleDone, id)
			continue
		}
		log.Printf("scheduled task #%d was interrupted by a restart: running it again", id)
		a.db.Exec(`UPDATE schedules SET attempts=attempts+1 WHERE id=?`, id)
		go a.runSchedule(id, fmt.Sprint(s["title"]), fmt.Sprint(s["prompt"]), true)
	}
}

// prune keeps the database small over months: the bulky parts of old runs (raw tool output, model thinking) are trimmed.
// User messages, answers and memories are never touched.
func (a *App) prune() {
	if a.conf().HistoryKeepDays <= 0 {
		return
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -a.conf().HistoryKeepDays).Format(tsLayout)
	res, err := a.db.Exec(`UPDATE messages SET content=substr(content,1,500) || char(10) || '[older tool output trimmed]'
		WHERE role='tool' AND created_at<? AND length(content)>600`, cutoff)
	if err != nil {
		log.Printf("prune: %v", err)
		return
	}
	a.db.Exec(`UPDATE messages SET thinking='' WHERE created_at<? AND thinking!=''`, cutoff)
	a.db.Exec(`UPDATE runs SET raw_request='' WHERE started_at<? AND raw_request!=''`, cutoff)
	// the saved full tool outputs of old runs go too (.tmp/runs/<run>/)
	if es, err := os.ReadDir(filepath.Join(a.conf().Workspace, ".tmp", "runs")); err == nil {
		old := time.Now().AddDate(0, 0, -a.conf().HistoryKeepDays)
		for _, e := range es {
			if info, err := e.Info(); err == nil && e.IsDir() && info.ModTime().Before(old) {
				os.RemoveAll(filepath.Join(a.conf().Workspace, ".tmp", "runs", e.Name()))
			}
		}
	}
	if n, _ := res.RowsAffected(); n > 0 {
		log.Printf("trimmed %d tool outputs older than %d days", n, a.conf().HistoryKeepDays)
	}
}

// backup writes a consistent copy of the database and a zip of the agent's own tools, keeping the newest N.
func (a *App) backup() (string, error) {
	dir := filepath.Join(a.conf().DataDir, "backups")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	stamp := time.Now().Format("20060102-150405")
	dbFile := filepath.Join(dir, "agent-"+stamp+".db")
	if _, err := a.db.Exec(`VACUUM INTO ?`, dbFile); err != nil {
		return "", err
	}
	if err := zipDir(filepath.Join(a.conf().Workspace, "tools"), filepath.Join(dir, "tools-"+stamp+".zip")); err != nil {
		log.Printf("tools backup: %v", err)
	}
	a.setSetting("last_backup", now())
	keep := max(a.conf().BackupKeep, 1)
	for _, pat := range []string{"agent-*.db", "tools-*.zip"} {
		files, _ := filepath.Glob(filepath.Join(dir, pat))
		sort.Strings(files)
		for len(files) > keep {
			os.Remove(files[0])
			files = files[1:]
		}
	}
	log.Printf("backup written: %s", dbFile)
	return dbFile, nil
}

func zipDir(src, dst string) error {
	if es, err := os.ReadDir(src); err != nil || len(es) == 0 {
		return nil // nothing to back up yet
	}
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	defer zw.Close()
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if strings.Contains(rel, "__pycache__") || strings.HasPrefix(rel, ".venv") {
			return nil
		}
		w, err := zw.Create(filepath.ToSlash(rel))
		if err != nil {
			return err
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		_, err = io.Copy(w, in)
		return err
	})
}
