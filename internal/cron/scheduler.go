package cron

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	robfig "github.com/robfig/cron/v3"
)

type Job struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Schedule  string    `json:"schedule"` // 5-field cron, "+10m", or RFC3339
	Prompt    string    `json:"prompt"`
	Channel   string    `json:"channel,omitempty"`
	ChatID    string    `json:"chat_id,omitempty"`
	OneShot   bool      `json:"one_shot,omitempty"`
	RunAt     time.Time `json:"run_at,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

type TriggerFunc func(ctx context.Context, job Job)

type Scheduler struct {
	storePath string
	trigger   TriggerFunc
	mu        sync.Mutex
	jobs      map[string]Job
	cron      *robfig.Cron
	entryIDs  map[string]robfig.EntryID
	timers    map[string]*time.Timer
	ctx       context.Context
	cancel    context.CancelFunc
}

func NewScheduler(storePath string, trigger TriggerFunc) *Scheduler {
	return &Scheduler{
		storePath: storePath,
		trigger:   trigger,
		jobs:      make(map[string]Job),
		cron:      robfig.New(),
		entryIDs:  make(map[string]robfig.EntryID),
		timers:    make(map[string]*time.Timer),
	}
}

func (s *Scheduler) SetTrigger(fn TriggerFunc) {
	s.mu.Lock()
	s.trigger = fn
	s.mu.Unlock()
}

func (s *Scheduler) fire(job Job) {
	s.mu.Lock()
	fn := s.trigger
	ctx := s.ctx
	s.mu.Unlock()
	if fn != nil && ctx != nil && ctx.Err() == nil {
		fn(ctx, job)
	}
}

func (s *Scheduler) Start(ctx context.Context) error {
	s.ctx, s.cancel = context.WithCancel(ctx)
	s.load()

	s.mu.Lock()
	for _, j := range s.jobs {
		if err := s.armLocked(j); err != nil {
			log.Printf("[cron] skip invalid job %s (%s): %v", j.ID, j.Name, err)
		}
	}
	s.mu.Unlock()

	s.cron.Start()
	return nil
}

func (s *Scheduler) Stop() {
	if s.cancel != nil {
		s.cancel()
	}
	if s.cron != nil {
		s.cron.Stop()
	}
	s.mu.Lock()
	for _, t := range s.timers {
		t.Stop()
	}
	s.timers = make(map[string]*time.Timer)
	s.mu.Unlock()
}

func (s *Scheduler) AddJob(name, schedule, prompt, channel, chatID string) (string, error) {
	if name == "" || schedule == "" || prompt == "" {
		return "", fmt.Errorf("name, schedule, and prompt are required")
	}

	job := Job{
		ID:        newID(),
		Name:      name,
		Schedule:  schedule,
		Prompt:    prompt,
		Channel:   channel,
		ChatID:    chatID,
		CreatedAt: time.Now(),
	}

	if strings.HasPrefix(schedule, "+") {
		d, err := time.ParseDuration(strings.TrimPrefix(schedule, "+"))
		if err != nil || d <= 0 {
			return "", fmt.Errorf("invalid relative duration %q", schedule)
		}
		job.OneShot = true
		job.RunAt = time.Now().Add(d)
	} else if ts, err := time.Parse(time.RFC3339, schedule); err == nil {
		if ts.Before(time.Now()) {
			return "", fmt.Errorf("timestamp %s is in the past", schedule)
		}
		job.OneShot = true
		job.RunAt = ts
	} else {
		parser := robfig.NewParser(robfig.Minute | robfig.Hour | robfig.Dom | robfig.Month | robfig.Dow)
		if _, err := parser.Parse(schedule); err != nil {
			return "", fmt.Errorf("invalid cron schedule %q: %w", schedule, err)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.armLocked(job); err != nil {
		return "", err
	}
	s.jobs[job.ID] = job
	if err := s.saveLocked(); err != nil {
		if eid, ok := s.entryIDs[job.ID]; ok {
			s.cron.Remove(eid)
			delete(s.entryIDs, job.ID)
		}
		if t, ok := s.timers[job.ID]; ok {
			t.Stop()
			delete(s.timers, job.ID)
		}
		delete(s.jobs, job.ID)
		return "", fmt.Errorf("persist cron job: %w", err)
	}
	return job.ID, nil
}

func (s *Scheduler) armLocked(job Job) error {
	if s.ctx == nil {
		return nil
	}
	if job.OneShot {
		delay := time.Until(job.RunAt)
		if delay <= 0 {
			return fmt.Errorf("one-shot job already passed")
		}
		j := job
		s.timers[job.ID] = time.AfterFunc(delay, func() {
			s.fire(j)
			_ = s.RemoveJob(j.ID)
		})
		return nil
	}
	j := job
	eid, err := s.cron.AddFunc(job.Schedule, func() {
		s.fire(j)
	})
	if err != nil {
		return err
	}
	s.entryIDs[job.ID] = eid
	return nil
}

func (s *Scheduler) RemoveJob(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.jobs[id]; !ok {
		return fmt.Errorf("job %q not found", id)
	}
	if eid, ok := s.entryIDs[id]; ok {
		s.cron.Remove(eid)
		delete(s.entryIDs, id)
	}
	if t, ok := s.timers[id]; ok {
		t.Stop()
		delete(s.timers, id)
	}
	delete(s.jobs, id)
	return s.saveLocked()
}

func (s *Scheduler) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.jobs)
}

func (s *Scheduler) ListJobs() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.jobs) == 0 {
		return "No scheduled cron jobs."
	}
	list := make([]Job, 0, len(s.jobs))
	for _, j := range s.jobs {
		list = append(list, j)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].CreatedAt.Before(list[j].CreatedAt) })
	var sb strings.Builder
	for _, j := range list {
		target := j.Channel
		if j.ChatID != "" {
			target += ":" + j.ChatID
		}
		if target == "" {
			target = "local"
		}
		sb.WriteString(fmt.Sprintf("- [%s] %s | sched=%q | target=%s | prompt=%q\n", j.ID, j.Name, j.Schedule, target, j.Prompt))
	}
	return strings.TrimSpace(sb.String())
}

func (s *Scheduler) load() {
	raw, err := os.ReadFile(s.storePath)
	if err != nil {
		return
	}
	var list []Job
	if err := json.Unmarshal(raw, &list); err != nil {
		return
	}
	s.mu.Lock()
	for _, j := range list {
		s.jobs[j.ID] = j
	}
	s.mu.Unlock()
}

func (s *Scheduler) saveLocked() error {
	if s.storePath == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.storePath), 0o755); err != nil {
		return err
	}
	list := make([]Job, 0, len(s.jobs))
	for _, j := range s.jobs {
		list = append(list, j)
	}
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.storePath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.storePath)
}

func newID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
