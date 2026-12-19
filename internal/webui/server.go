package webui

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/millerled/pigo/internal/agent"
	"github.com/millerled/pigo/internal/session"
)

//go:embed index.html
var indexHTML []byte

// When unified_stream is enabled, Agent.ChatKey("webui", "desktop") resolves to "main".
const desktopChatKey = "main"

type Server struct {
	addr string
	ag   *agent.Agent
	srv  *http.Server
}

func NewServer(addr string, ag *agent.Agent) *Server {
	s := &Server{
		addr: addr,
		ag:   ag,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/api/state", s.handleState)
	mux.HandleFunc("/api/events", s.handleEvents)
	mux.HandleFunc("/api/media", s.handleMedia)
	mux.HandleFunc("/api/model", s.handleModel)
	mux.HandleFunc("/api/chat", s.handleChat)
	mux.HandleFunc("/api/tasks", s.handleTasks)
	mux.HandleFunc("/api/tasks/cancel", s.handleTaskCancel)
	mux.HandleFunc("/api/session/new", s.handleNewSession)
	mux.HandleFunc("/api/session/compact", s.handleCompact)

	s.srv = &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	return s
}

func (s *Server) Start() error {
	return s.srv.ListenAndServe()
}

func (s *Server) Shutdown(ctx context.Context) error {
	return s.srv.Shutdown(ctx)
}

func (s *Server) Handler() http.Handler {
	return s.srv.Handler
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(indexHTML)
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, s.ag.StateSummary(s.ag.ChatKey("webui", "desktop")))
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	flusher, _ := w.(http.Flusher)
	ch := s.ag.Subscribe()
	defer s.ag.Unsubscribe(ch)

	if flusher != nil {
		fmt.Fprintf(w, ": connected\n\n")
		flusher.Flush()
	}

	heartbeat := time.NewTicker(25 * time.Second)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			if flusher != nil {
				fmt.Fprintf(w, ": ping\n\n")
				flusher.Flush()
			}
		case ev, ok := <-ch:
			if !ok {
				return
			}
			b, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			fmt.Fprintf(w, "data: %s\n\n", b)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
}

func (s *Server) handleModel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Model  string `json:"model"`
		Global bool   `json:"global"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	resolved, err := s.ag.SetModel(s.ag.ChatKey("webui", "desktop"), req.Model, req.Global)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"model": resolved, "global": req.Global})
}

func (s *Server) handleNewSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id := s.ag.NewChat(s.ag.ChatKey("webui", "desktop"))
	writeJSON(w, http.StatusOK, map[string]string{"session_id": id})
}

func (s *Server) handleCompact(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	msg, err := s.ag.CompactChat(r.Context(), s.ag.ChatKey("webui", "desktop"))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"message": msg})
}

func (s *Server) handleTasks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": s.ag.ListTasks()})
}

func (s *Server) handleTaskCancel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	n, err := s.ag.CancelTask(req.ID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"cancelled": n})
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	flusher, _ := w.(http.Flusher)
	var writeMu sync.Mutex
	sendEvent := func(payload map[string]any) {
		b, _ := json.Marshal(payload)
		writeMu.Lock()
		fmt.Fprintf(w, "data: %s\n\n", b)
		if flusher != nil {
			flusher.Flush()
		}
		writeMu.Unlock()
	}

	var progMu sync.Mutex
	var latestPlan *session.PlanState
	var updates []string
	reply, err := s.ag.HandleMessage(r.Context(), agent.IncomingMessage{
		Channel: "webui",
		ChatID:  "desktop",
		UserID:  "local",
		Text:    req.Text,
		OnProgressEvent: func(ev agent.ProgressEvent) {
			switch ev.Kind {
			case "plan":
				if ev.Plan != nil {
					progMu.Lock()
					latestPlan = agent.ClonePlan(ev.Plan)
					progMu.Unlock()
				}
				sendEvent(map[string]any{
					"type": "plan",
					"plan": ev.Plan,
					"text": ev.Formatted,
				})
			case "commentary":
				if c := strings.TrimSpace(ev.Commentary); c != "" {
					progMu.Lock()
					if len(updates) < 10 && (len(updates) == 0 || updates[len(updates)-1] != c) {
						updates = append(updates, c)
					}
					progMu.Unlock()
					sendEvent(map[string]any{
						"type": "commentary",
						"text": c,
					})
				}
			case "tool":
				if ev.ToolLine != "" {
					sendEvent(map[string]any{
						"type": "status",
						"text": ev.ToolLine,
					})
				}
			}
		},
	})
	if err != nil {
		sendEvent(map[string]any{"type": "error", "error": err.Error()})
		return
	}
	progMu.Lock()
	planSnap := agent.ClonePlan(latestPlan)
	updatesSnap := append([]string(nil), updates...)
	progMu.Unlock()
	st := s.ag.StateSummary(s.ag.ChatKey("webui", "desktop"))
	sendEvent(map[string]any{
		"type":                 "done",
		"reply":                reply,
		"plan":                 planSnap,
		"updates":              updatesSnap,
		"estimated_tokens":     st.EstimatedTokens,
		"context_limit_tokens": st.ContextLimitTokens,
	})
}

func (s *Server) handleMedia(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	reqPath := strings.TrimSpace(r.URL.Query().Get("path"))
	if reqPath == "" {
		http.Error(w, "missing path", http.StatusBadRequest)
		return
	}
	abs, err := filepath.Abs(reqPath)
	if err != nil {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	ext := strings.ToLower(filepath.Ext(abs))
	switch ext {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp":
	default:
		http.Error(w, "unsupported media type", http.StatusForbidden)
		return
	}
	home, _ := os.UserHomeDir()
	allowedRoots := s.ag.MediaRoots()
	if home != "" {
		pigoHome := filepath.Join(home, ".pigo")
		allowedRoots = append(allowedRoots, pigoHome)
	}
	lowerAbs := strings.ToLower(abs)
	allowed := false
	for _, root := range allowedRoots {
		if strings.HasPrefix(lowerAbs, strings.ToLower(root)+string(filepath.Separator)) {
			allowed = true
			break
		}
	}
	if !allowed {
		http.Error(w, "forbidden path", http.StatusForbidden)
		return
	}
	http.ServeFile(w, r, abs)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
