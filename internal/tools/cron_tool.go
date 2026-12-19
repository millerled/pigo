package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// CronManager decouples cron tools from internal/cron implementation.
type CronManager interface {
	AddJob(name, schedule, prompt, channel, chatID string) (string, error)
	ListJobs() string
	RemoveJob(id string) error
}

type CronAddTool struct{ Manager CronManager }

func (t *CronAddTool) Name() string { return "cron_add" }
func (t *CronAddTool) Description() string {
	return "Schedule a recurring cron job (5-field cron like '0 9 * * *') or relative delay ('+10m', '+2h') or RFC3339 timestamp."
}
func (t *CronAddTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name":     map[string]any{"type": "string"},
			"schedule": map[string]any{"type": "string", "description": "5-field cron, '+10m', or RFC3339 time"},
			"prompt":   map[string]any{"type": "string", "description": "Prompt to execute when triggered"},
			"channel":  map[string]any{"type": "string", "description": "Delivery channel: weixin, feishu, or cli"},
			"chat_id":  map[string]any{"type": "string", "description": "Target chat/user ID"},
		},
		"required": []string{"name", "schedule", "prompt"},
	}
}

func (t *CronAddTool) Execute(_ context.Context, raw json.RawMessage) (string, error) {
	if t.Manager == nil {
		return "", fmt.Errorf("cron scheduler is disabled")
	}
	var args struct {
		Name     string `json:"name"`
		Schedule string `json:"schedule"`
		Prompt   string `json:"prompt"`
		Channel  string `json:"channel"`
		ChatID   string `json:"chat_id"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	id, err := t.Manager.AddJob(strings.TrimSpace(args.Name), strings.TrimSpace(args.Schedule), args.Prompt, args.Channel, args.ChatID)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Scheduled job %q (id=%s)", args.Name, id), nil
}

type CronListTool struct{ Manager CronManager }

func (t *CronListTool) Name() string        { return "cron_list" }
func (t *CronListTool) Description() string { return "List all scheduled cron jobs." }
func (t *CronListTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}

func (t *CronListTool) Execute(_ context.Context, _ json.RawMessage) (string, error) {
	if t.Manager == nil {
		return "Cron scheduler is disabled.", nil
	}
	return t.Manager.ListJobs(), nil
}

type CronRemoveTool struct{ Manager CronManager }

func (t *CronRemoveTool) Name() string        { return "cron_remove" }
func (t *CronRemoveTool) Description() string { return "Remove a scheduled cron job by ID." }
func (t *CronRemoveTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"id": map[string]any{"type": "string"},
		},
		"required": []string{"id"},
	}
}

func (t *CronRemoveTool) Execute(_ context.Context, raw json.RawMessage) (string, error) {
	if t.Manager == nil {
		return "", fmt.Errorf("cron scheduler is disabled")
	}
	var args struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	if err := t.Manager.RemoveJob(strings.TrimSpace(args.ID)); err != nil {
		return "", err
	}
	return fmt.Sprintf("Removed cron job %s", args.ID), nil
}
