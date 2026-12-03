package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"

	"github.com/andreujuanc/atelier/internal/config"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/learn"
	"github.com/andreujuanc/atelier/internal/model"
)

// LearnConfig is the workspace's learning settings: atelier.toml's [learn]
// over learn.Defaults.
func (a *App) LearnConfig() learn.Config {
	if a.Workspace != nil && a.Workspace.Config.Learn != nil {
		return *a.Workspace.Config.Learn
	}
	return learn.Defaults()
}

// TaskExtract is one task's learning extract, with what could not be read
// for it (a transcript or input history that could not be opened or read).
type TaskExtract struct {
	learn.Extract
	TaskID   int64
	Warnings []string
}

// LearnExtracts builds the learning extract (learn.Build) of task ref, or
// of every task in the workspace, open or closed, when ref is "" (by id).
// Prompts come from every transcript file each session has had
// (session_transcripts, and transcript_path), each read once, opened as
// openTranscript does, with Claude Code's input history (history.jsonl
// in the same Claude dir) for prompts with pasted content; an Antigravity
// session's, from every agy conversation it has had (collectAgy). A file
// that cannot be opened or read is a warning, not an error.
func (a *App) LearnExtracts(ctx context.Context, ref string) ([]TaskExtract, error) {
	var tasks []model.Task
	if ref != "" {
		t, err := a.Store.ResolveTask(ctx, ref)
		if err != nil {
			return nil, err
		}
		tasks = []model.Task{*t}
	} else {
		var err error
		if tasks, err = a.Store.ListTasks(ctx); err != nil {
			return nil, err
		}
		sort.Slice(tasks, func(i, j int) bool { return tasks[i].ID < tasks[j].ID })
	}
	ids := make([]int64, len(tasks))
	for i, t := range tasks {
		ids[i] = t.ID
	}
	sessions, err := a.Store.ListSessionsByTask(ctx, ids)
	if err != nil {
		return nil, err
	}
	var sessIDs []int64
	for _, ss := range sessions {
		for _, s := range ss {
			sessIDs = append(sessIDs, s.ID)
		}
	}
	paths, err := a.Store.ListSessionTranscripts(ctx, sessIDs)
	if err != nil {
		return nil, err
	}
	cfg := a.LearnConfig()
	out := make([]TaskExtract, 0, len(tasks))
	for i := range tasks {
		t := &tasks[i]
		te, err := a.taskExtract(ctx, t, sessions[t.ID], paths, cfg)
		if err != nil {
			return nil, err
		}
		out = append(out, te)
	}
	return out, nil
}

// learnFile is one transcript file of a task and the first session
// that had it.
type learnFile struct {
	session int64
	path    string
}

func (a *App) taskExtract(ctx context.Context, t *model.Task, sessions []model.Session, paths map[int64][]string, cfg learn.Config) (TaskExtract, error) {
	te := TaskExtract{TaskID: t.ID}
	warn := func(format string, args ...any) {
		te.Warnings = append(te.Warnings, fmt.Sprintf("task %s, ", t.Slug)+fmt.Sprintf(format, args...))
	}
	var files []learnFile
	seen := map[string]bool{}
	claudeIDs := map[string]bool{} // Claude session ids: the files' names
	roots := map[string]bool{}     // the Claude dirs they are in
	var agySessions []model.Session
	for _, s := range sessions {
		if s.Harness == string(harness.Antigravity) {
			agySessions = append(agySessions, s)
			continue
		}
		for _, p := range append(paths[s.ID], s.TranscriptPath) {
			if p == "" || seen[p] {
				continue
			}
			seen[p] = true
			files = append(files, learnFile{s.ID, p})
			claudeIDs[strings.TrimSuffix(filepath.Base(p), ".jsonl")] = true
			if r := a.claudeRootOf(t, p); r != "" {
				roots[r] = true
			}
		}
	}
	pastes := &learn.Pastes{}
	rootList := make([]string, 0, len(roots))
	for r := range roots {
		rootList = append(rootList, r)
	}
	sort.Strings(rootList)
	for _, r := range rootList {
		f, err := a.openTranscript(t, filepath.Join(r, "history.jsonl"))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			warn("input history: %v", err)
			continue
		}
		err = learn.ReadHistory(f, claudeIDs, pastes)
		f.Close()
		if err != nil {
			warn("input history: %v", err)
		}
	}
	c := learn.NewCollector(cfg, pastes)
	for _, tf := range files {
		f, err := a.openTranscript(t, tf.path)
		if err != nil {
			warn("session %d: transcript: %v", tf.session, err)
			continue
		}
		err = c.Parse(f, tf.session)
		f.Close()
		if err != nil {
			warn("session %d: transcript %s: %v", tf.session, tf.path, err)
		}
	}
	a.collectAgy(t, agySessions, paths, c, warn)
	blame, err := a.Store.NotesBlame(ctx, t.ID)
	if err != nil {
		return te, err
	}
	prompts, dropped := c.Prompts()
	te.Extract = learn.Build(learn.TaskInfoOf(t), prompts, dropped, blame, cfg)
	return te, nil
}

// claudeRootOf returns the Claude dir (the task's or the user's, as
// openTranscript allows) that path is in, "" if neither.
func (a *App) claudeRootOf(t *model.Task, path string) string {
	for _, root := range []string{a.Paths.ClaudeDir(t.Slug), config.ClaudeConfigDir()} {
		if root == "" {
			continue
		}
		forms := []string{root}
		if real, err := filepath.EvalSymlinks(root); err == nil {
			forms = append(forms, real)
		}
		for _, form := range forms {
			rel, err := filepath.Rel(form, path)
			if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return root
			}
		}
	}
	return ""
}

// agyConversation is one agy conversation of a task's session and the agy
// config dir its transcript is in.
type agyConversation struct {
	session int64
	id      string
	root    string
}

// collectAgy adds to c the prompts of the Antigravity sessions of t: each
// conversation a session has had (its conversation id, and the earlier
// ones session_transcripts holds for it: agy moves a row to a new id on
// /clear) read once, from its transcript (learn.AgyTranscriptRel) in the
// task's agy dir or the user's ~/.gemini (where sessions run with the
// sandbox off keep theirs), opened as openAgyTranscript does, with agy's
// input history in the same dir. A conversation whose transcript cannot be
// opened or read is a warning.
func (a *App) collectAgy(t *model.Task, sessions []model.Session, paths map[int64][]string, c *learn.Collector, warn func(string, ...any)) {
	var convs []agyConversation
	seen := map[string]bool{}
	ids := map[string]bool{}
	roots := map[string]bool{}
	for _, s := range sessions {
		for _, id := range append(paths[s.ID], s.ClaudeSessionID) {
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			if !learn.AgyIDOK(id) {
				warn("session %d: conversation id %q: not a conversation id; not read", s.ID, id)
				continue
			}
			f, root, err := a.openAgyTranscript(t, id)
			if err != nil {
				warn("session %d: conversation %s: %v", s.ID, id, err)
				continue
			}
			f.Close() // opened again below, after the input history
			convs = append(convs, agyConversation{s.ID, id, root})
			ids[id], roots[root] = true, true
		}
	}
	hists := map[string]*learn.AgyHistory{}
	for root := range roots {
		h := &learn.AgyHistory{}
		hists[root] = h
		f, err := a.openAgyFile(root, learn.AgyHistoryRel)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			warn("agy input history: %v", err)
			continue
		}
		err = learn.ReadAgyHistory(f, ids, a.Paths.TaskDir(t.Slug), h)
		f.Close()
		if err != nil {
			warn("agy input history: %v", err)
		}
	}
	for _, cv := range convs {
		f, err := a.openAgyFile(cv.root, learn.AgyTranscriptRel(cv.id))
		if err != nil {
			warn("session %d: conversation %s: %v", cv.session, cv.id, err)
			continue
		}
		err = c.ParseAgy(f, cv.session, cv.id, hists[cv.root])
		f.Close()
		if err != nil {
			warn("session %d: conversation %s: %v", cv.session, cv.id, err)
		}
	}
}
