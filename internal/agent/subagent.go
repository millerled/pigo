package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/millerled/pigo/internal/session"
)

// SubagentTool runs an isolated child agent loop for delegated subtasks.
type SubagentTool struct {
	parent *Agent
}

func (t *SubagentTool) Name() string { return "spawn_subagent" }
func (t *SubagentTool) Description() string {
	return "Run an isolated subagent task with full local tools and return its final summary."
}
func (t *SubagentTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"task":      map[string]any{"type": "string", "description": "Clear task prompt for the subagent"},
			"max_turns": map[string]any{"type": "integer", "description": "Optional max turns (default 40)"},
		},
		"required": []string{"task"},
	}
}

func (t *SubagentTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Task     string `json:"task"`
		MaxTurns int    `json:"max_turns"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	if args.Task == "" {
		return "", fmt.Errorf("task must not be empty")
	}
	if args.MaxTurns <= 0 {
		args.MaxTurns = 40
	}

	sessID := fmt.Sprintf("subagent_%d", time.Now().UnixNano())
	history := []session.Message{
		{
			Role:      "user",
			Content:   args.Task,
			Timestamp: time.Now(),
		},
	}
	reply, _, _, _, _, err := t.parent.runLoop(ctx, "subagent", sessID, "subagent", "subagent", history, args.MaxTurns, loopOptions{persistLive: true})
	return reply, err
}
