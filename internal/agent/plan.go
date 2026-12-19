package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/millerled/pigo/internal/session"
)

type planCallbackKey struct{}

func withPlanCallback(ctx context.Context, fn func(session.PlanState)) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, planCallbackKey{}, fn)
}

func emitPlanUpdate(ctx context.Context, p session.PlanState) {
	if fn, ok := ctx.Value(planCallbackKey{}).(func(session.PlanState)); ok && fn != nil {
		fn(p)
	}
}

// UpdatePlanTool lets the agent break down complex multi-step tasks into a live checklist
// and tick off completed steps (☑️ / 🔄 / ⬜ / ❌).
type UpdatePlanTool struct{}

func (t *UpdatePlanTool) Name() string { return "update_plan" }
func (t *UpdatePlanTool) Description() string {
	return "For complex multi-step tasks (>=3 steps): decompose into 3-6 concise steps, tick off completed steps (done), and report what comes next in note. Call in parallel with the step's actual tool calls in the same turn so it adds zero extra latency; skip for simple 1-2 step tasks."
}
func (t *UpdatePlanTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"title": map[string]any{"type": "string", "description": "Short plan title (optional)"},
			"steps": map[string]any{
				"type":        "array",
				"description": "Ordered list of 1 to 10 steps",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"title":  map[string]any{"type": "string", "description": "Short imperative step title"},
						"status": map[string]any{"type": "string", "enum": []string{"pending", "in_progress", "done", "skipped", "failed"}},
					},
					"required": []string{"title", "status"},
				},
			},
			"note": map[string]any{"type": "string", "description": "1-2 sentence human phase update: what was just done and what comes next"},
		},
		"required": []string{"steps"},
	}
}

func (t *UpdatePlanTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Title string `json:"title"`
		Steps []struct {
			Title  string `json:"title"`
			Status string `json:"status"`
		} `json:"steps"`
		Note string `json:"note"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	if len(args.Steps) == 0 {
		return "", fmt.Errorf("steps must not be empty")
	}
	if len(args.Steps) > 10 {
		args.Steps = args.Steps[:10]
	}
	steps := make([]session.PlanStep, 0, len(args.Steps))
	for _, s := range args.Steps {
		title := condenseThought(s.Title, 80)
		if title == "" {
			continue
		}
		steps = append(steps, session.PlanStep{
			Title:  title,
			Status: normalizePlanStatus(s.Status),
		})
	}
	if len(steps) == 0 {
		return "", fmt.Errorf("steps must contain at least one non-empty title")
	}
	plan := session.PlanState{
		Title:     condenseThought(args.Title, 60),
		Steps:     steps,
		Note:      condenseThought(args.Note, 180),
		UpdatedAt: time.Now(),
	}
	emitPlanUpdate(ctx, plan)
	done, total := PlanDoneCount(plan)
	return fmt.Sprintf("Plan updated (%d/%d done). Continue executing.", done, total), nil
}

func normalizePlanStatus(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "done", "completed":
		return "done"
	case "in_progress", "running", "active":
		return "in_progress"
	case "skipped":
		return "skipped"
	case "failed", "error":
		return "failed"
	default:
		return "pending"
	}
}

// PlanDoneCount returns (done, total) for a PlanState.
func PlanDoneCount(p session.PlanState) (int, int) {
	done := 0
	for _, st := range p.Steps {
		if st.Status == "done" {
			done++
		}
	}
	return done, len(p.Steps)
}

// ClonePlan deep-copies a PlanState pointer.
func ClonePlan(p *session.PlanState) *session.PlanState {
	if p == nil {
		return nil
	}
	cp := *p
	if len(p.Steps) > 0 {
		cp.Steps = append([]session.PlanStep(nil), p.Steps...)
	}
	return &cp
}

// AutoCompleteFinalStep marks any remaining in_progress steps as done when
// there are no pending or failed steps left.
func AutoCompleteFinalStep(p *session.PlanState) {
	if p == nil || len(p.Steps) == 0 {
		return
	}
	for _, st := range p.Steps {
		if st.Status == "pending" || st.Status == "failed" {
			return
		}
	}
	for i := range p.Steps {
		if p.Steps[i].Status == "in_progress" {
			p.Steps[i].Status = "done"
		}
	}
}

// FormatPlanText formats a PlanState with Antigravity-style status icons (☑️ / 🔄 / ⬜ / ❌).
func FormatPlanText(p session.PlanState) string {
	return formatPlanTextInternal(p, true)
}

// FormatPlanTextNoNote formats a PlanState without the trailing 👉 note line.
func FormatPlanTextNoNote(p session.PlanState) string {
	return formatPlanTextInternal(p, false)
}

// FormatPlanCompact renders a plan as one short chat line, for channels that
// should not receive a multi-line checklist on every step (WeChat).
// e.g. "📋 计划 2/4 · 正在「查看 PR 状态」".
func FormatPlanCompact(p session.PlanState) string {
	done, total := PlanDoneCount(p)
	if total == 0 {
		return ""
	}
	focus := ""
	for _, st := range p.Steps {
		if st.Status == "in_progress" {
			focus = strings.TrimSpace(st.Title)
			break
		}
	}
	if focus == "" {
		for _, st := range p.Steps {
			if st.Status == "pending" {
				focus = strings.TrimSpace(st.Title)
				break
			}
		}
	}
	line := fmt.Sprintf("📋 计划 %d/%d", done, total)
	if focus != "" {
		line += " · 正在「" + truncateRunes(focus, 20) + "」"
	}
	return line
}

func formatPlanTextInternal(p session.PlanState, includeNote bool) string {
	title := strings.TrimSpace(p.Title)
	if title == "" {
		title = "执行计划"
	}
	done, total := PlanDoneCount(p)
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("📋 %s (%d/%d)", title, done, total))
	for _, st := range p.Steps {
		icon := "⬜"
		switch st.Status {
		case "done":
			icon = "☑️"
		case "in_progress":
			icon = "🔄"
		case "skipped":
			icon = "⏭️"
		case "failed":
			icon = "❌"
		}
		sb.WriteString(fmt.Sprintf("\n%s %s", icon, st.Title))
	}
	if includeNote {
		if note := strings.TrimSpace(p.Note); note != "" {
			sb.WriteString("\n👉 " + note)
		}
	}
	return sb.String()
}
