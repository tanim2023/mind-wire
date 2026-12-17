package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// A terminal is one shell command the agent started that is still running. Every bash call is one: the command
// the agent is waiting for (in front), and the ones it left running in the background, such as a dev server.
// They are counted, so the agent cannot pile up processes, and listed, so the page can always show what is
// running on the machine and stop it.
type Terminal struct {
	ID         int64
	Name       string // what the agent said the command is for
	Command    string
	RunID      int64
	Background bool
	Started    time.Time
	Log        string // background only: where its output goes, relative to the workspace

	cancel  context.CancelFunc
	stopped atomic.Bool   // ended on request (the page, or the agent's own stop), not by itself
	done    chan struct{} // closed when the command has ended
}

const (
	maxTerminals   = 3 // commands running at the same time, in front and in the background together
	maxBackground  = 2 // of those, in the background: one place is always left for the command in front
	backgroundWait = 2 * time.Second
)

type terminals struct {
	mu   sync.Mutex
	seq  int64
	live map[int64]*Terminal
}

// termOpen registers a command that is about to start, or refuses it when too many are running.
func (a *App) termOpen(name, command string, runID int64, background bool, cancel context.CancelFunc) (*Terminal, error) {
	ts := &a.terms
	ts.mu.Lock()
	defer ts.mu.Unlock()
	bg := 0
	for _, t := range ts.live {
		if t.Background {
			bg++
		}
	}
	if background && bg >= maxBackground {
		return nil, fmt.Errorf("%d commands are already running in the background, which is the most allowed. Stop one first with bash stop=<id>:\n%s", bg, a.termLines())
	}
	if len(ts.live) >= maxTerminals {
		return nil, fmt.Errorf("%d commands are already running, which is the most allowed at a time. Wait, or stop one with bash stop=<id>:\n%s", len(ts.live), a.termLines())
	}
	if ts.live == nil {
		ts.live = map[int64]*Terminal{}
	}
	ts.seq++
	t := &Terminal{ID: ts.seq, Name: name, Command: command, RunID: runID, Background: background, Started: time.Now(), cancel: cancel, done: make(chan struct{})}
	if background {
		t.Log = fmt.Sprintf(".tmp/terminals/%d.log", t.ID)
	}
	ts.live[t.ID] = t
	a.hub.publish(Event{"type": "terminals"})
	return t, nil
}

func (a *App) termClose(t *Terminal) {
	a.terms.mu.Lock()
	_, was := a.terms.live[t.ID]
	delete(a.terms.live, t.ID)
	a.terms.mu.Unlock()
	if was {
		close(t.done)
		a.hub.publish(Event{"type": "terminals"})
	}
}

// termStop ends a running command with everything it started. It returns nil when there is no such terminal.
func (a *App) termStop(id int64) *Terminal {
	a.terms.mu.Lock()
	t := a.terms.live[id]
	a.terms.mu.Unlock()
	if t != nil {
		t.stopped.Store(true)
		t.cancel()
	}
	return t
}

// termStopAll ends every running command and waits a moment for them to go (used when the process shuts down).
func (a *App) termStopAll() {
	for _, t := range a.termList() {
		a.termStop(t.ID)
	}
	for _, t := range a.termList() {
		select {
		case <-t.done:
		case <-time.After(5 * time.Second):
		}
	}
}

func (a *App) termList() []*Terminal {
	a.terms.mu.Lock()
	defer a.terms.mu.Unlock()
	return a.termListLocked()
}

func (a *App) termListLocked() []*Terminal {
	list := make([]*Terminal, 0, len(a.terms.live))
	for _, t := range a.terms.live {
		list = append(list, t)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	return list
}

// termLines describes the running terminals for the agent, one per line. The caller holds the lock.
func (a *App) termLines() string {
	var sb strings.Builder
	for _, t := range a.termListLocked() {
		where := "in front"
		if t.Background {
			where = "background, output in " + t.Log
		}
		fmt.Fprintf(&sb, "- #%d %q `%s` (%s, started %s)\n", t.ID, t.Name, oneLine(t.Command, 120), where, t.Started.Format("15:04"))
	}
	return strings.TrimRight(sb.String(), "\n")
}

// termNote tells a fresh context which commands are still running from earlier tasks.
func (a *App) termNote() string {
	a.terms.mu.Lock()
	defer a.terms.mu.Unlock()
	if len(a.terms.live) == 0 {
		return ""
	}
	return "\n- Commands still running from earlier (stop one with bash stop=<id> when it is no longer needed):\n" + a.termLines()
}

// termJSON is the list the page shows.
func (a *App) termJSON() []map[string]any {
	out := []map[string]any{}
	for _, t := range a.termList() {
		out = append(out, map[string]any{"id": t.ID, "name": t.Name, "command": clip(t.Command, 400), "run_id": t.RunID,
			"background": t.Background, "started": t.Started.UTC().Format(time.RFC3339), "log": t.Log})
	}
	return out
}

// toolBash is the bash tool: a command the agent waits for, one it leaves running in the background, or the
// stopping of one that runs.
func toolBash(ctx context.Context, a *App, r *Run, args map[string]any) (string, error) {
	if id, ok := toID(args["stop"]); ok && id > 0 {
		t := a.termStop(id)
		if t == nil {
			return "", fmt.Errorf("no command #%d is running", id)
		}
		select {
		case <-t.done:
		case <-time.After(8 * time.Second):
			return "", fmt.Errorf("command #%d was told to stop but has not ended yet", id)
		}
		return fmt.Sprintf("command #%d stopped.%s", id, a.logTail(t)), nil
	}
	cmd := sArg(args, "command")
	if cmd == "" {
		return "", fmt.Errorf("command is required")
	}
	sh, err := a.shell()
	if err != nil {
		return "", err
	}
	name := clip(strings.Join(strings.Fields(sArg(args, "name")), " "), 40)
	if bg, _ := args["background"].(bool); bg {
		return a.runBackground(ctx, r, name, cmd, sh, iArg(args, "timeout_seconds", 0))
	}
	tctx, cancel := context.WithCancel(ctx)
	defer cancel()
	t, err := a.termOpen(name, cmd, r.ID, false, cancel)
	if err != nil {
		return "", err
	}
	defer a.termClose(t)
	to := time.Duration(min(max(iArg(args, "timeout_seconds", 120), 1), 1800)) * time.Second
	out, err := runCmd(tctx, to, a.conf().Workspace, "", sh, "-c", cmd)
	if t.stopped.Load() && ctx.Err() == nil {
		err = fmt.Errorf("the user stopped this command from the page")
	}
	return out, err
}

// runBackground starts a command and does not wait for it: its output goes to a file the agent reads from. The
// command outlives the task that started it, until it ends, is stopped, or the agent shuts down.
func (a *App) runBackground(ctx context.Context, r *Run, name, command, sh string, timeoutSec int) (string, error) {
	bctx, cancel := context.WithCancel(context.Background())
	if timeoutSec > 0 {
		bctx, cancel = context.WithTimeout(context.Background(), time.Duration(min(timeoutSec, 86400))*time.Second)
	}
	t, err := a.termOpen(name, command, r.ID, true, cancel)
	if err != nil {
		cancel()
		return "", err
	}
	fail := func(err error) (string, error) {
		cancel()
		a.termClose(t)
		return "", err
	}
	p := filepath.Join(a.conf().Workspace, filepath.FromSlash(t.Log))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return fail(err)
	}
	f, err := os.Create(p)
	if err != nil {
		return fail(err)
	}
	c := exec.CommandContext(bctx, sh, "-c", command)
	c.Dir = a.conf().Workspace
	c.Env = append(os.Environ(), cmdEnv()...)
	c.WaitDelay = 3 * time.Second
	killTree(c)
	c.Stdout, c.Stderr = f, f
	if err := c.Start(); err != nil {
		f.Close()
		return fail(err)
	}
	var failed atomic.Bool
	go func() {
		err := c.Wait()
		how := "finished"
		switch {
		case t.stopped.Load():
			how = "stopped"
		case bctx.Err() == context.DeadlineExceeded:
			how = "timed out"
		case err != nil:
			how = err.Error()
			failed.Store(true)
		}
		fmt.Fprintf(f, "\n[command #%d ended: %s]\n", t.ID, how)
		f.Close()
		cancel()
		a.termClose(t)
	}()
	select {
	case <-t.done: // it ended at once: usually a mistake in the command, so the agent is shown what it said
		out := fmt.Sprintf("the command ended at once, it is not running.%s", a.logTail(t))
		if failed.Load() {
			return out, fmt.Errorf("the background command failed to stay up")
		}
		return out, nil
	case <-time.After(backgroundWait):
	case <-ctx.Done():
	}
	return fmt.Sprintf("command #%d is running in the background. Its output is written to %s: read it with tail or grep. Stop it with bash stop=%d when it is no longer needed.%s",
		t.ID, t.Log, t.ID, a.logTail(t)), nil
}

// logTail is the end of a background command's output so far.
func (a *App) logTail(t *Terminal) string {
	if t.Log == "" {
		return ""
	}
	b, _ := os.ReadFile(filepath.Join(a.conf().Workspace, filepath.FromSlash(t.Log)))
	s := strings.TrimSpace(strings.ToValidUTF8(string(b), "?"))
	if s == "" {
		return " No output yet."
	}
	if len(s) > 3000 {
		s = "...\n" + s[len(s)-3000:]
	}
	return " Output so far:\n" + s
}
