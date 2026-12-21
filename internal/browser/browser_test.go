package browser

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/millerled/pigo/internal/config"
)

func TestParseScoopShim(t *testing.T) {
	dir := t.TempDir()
	shim := filepath.Join(dir, "chrome.shim")
	content := "path = \"C:\\Program Files\\Google\\Chrome\\Application\\chrome.exe\"\nargs = --test\n"
	if err := os.WriteFile(shim, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	got := parseScoopShim(shim)
	want := `C:\Program Files\Google\Chrome\Application\chrome.exe`
	if got != want {
		t.Fatalf("parseScoopShim() = %q, want %q", got, want)
	}
}

func TestNativeBrowserCDPRealEndToEnd(t *testing.T) {
	exe, kind := DiscoverExecutable("")
	if exe == "" {
		t.Skip("no local Chromium executable found")
	}
	t.Logf("using browser (%s): %s", kind, exe)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html>
<html>
<head><meta charset="utf-8"><title>PiGo Browser Test</title></head>
<body>
  <h1>Interactive Demo</h1>
  <label for="q">Search Query</label>
  <input id="q" type="text" placeholder="Type here" />
  <button id="go" type="button">Submit</button>
  <div id="out">waiting</div>
  <div id="host"></div>
  <script>
    document.getElementById('go').addEventListener('click', () => {
      document.getElementById('out').textContent = 'result:' + document.getElementById('q').value;
    });
    const host = document.getElementById('host');
    const sr = host.attachShadow({ mode: 'open' });
    const sb = document.createElement('button');
    sb.id = 'shadow-btn';
    sb.textContent = 'Shadow Action';
    sb.addEventListener('click', () => {
      document.getElementById('out').textContent += '|shadow-ok';
    });
    sr.appendChild(sb);
  </script>
</body>
</html>`))
	}))
	defer srv.Close()

	base := t.TempDir()
	mgr := NewManager(config.BrowserConfig{
		ProfileDir:     filepath.Join(base, "profile"),
		CacheDir:       filepath.Join(base, "cache"),
		IdleTimeoutSec: 120,
		Proxy:          "direct",
	}, nil)
	defer func() { _ = mgr.Close() }()

	// Must remain idle before first command.
	if st := mgr.Status(); st.Running || st.Mode != "idle" {
		t.Fatalf("expected idle browser before Open, got %+v", st)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	snap, err := mgr.Open(ctx, srv.URL, "", false, "direct", false, 2000)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	if snap.Title != "PiGo Browser Test" {
		t.Fatalf("unexpected title: %q", snap.Title)
	}
	var inputRef, submitRef, shadowRef string
	for _, el := range snap.Elements {
		switch el.Name {
		case "Search Query":
			inputRef = el.Ref
		case "Submit":
			submitRef = el.Ref
		case "Shadow Action":
			shadowRef = el.Ref
		}
	}
	if inputRef == "" || submitRef == "" || shadowRef == "" {
		t.Fatalf("expected normal & shadow DOM refs in snapshot, got:\n%s", snap.Format())
	}

	out, err := mgr.Batch(ctx, BatchRequest{
		Page: snap.Page,
		Steps: []BatchStep{
			{Action: "fill", Target: inputRef, Value: "pigo-cdp"},
			{Action: "click", Target: submitRef},
			{Action: "click", Target: shadowRef},
			{Action: "wait", MS: 150},
		},
		SnapshotAfter: true,
		MaxChars:      2000,
	})
	if err != nil {
		t.Fatalf("Batch failed: %v\nout=%s", err, out)
	}
	if !strings.Contains(out, "result:pigo-cdp|shadow-ok") {
		t.Fatalf("expected updated #out text in snapshot, got:\n%s", out)
	}

	shotPath, err := mgr.Screenshot(ctx, snap.Page, false)
	if err != nil {
		t.Fatalf("Screenshot failed: %v", err)
	}
	data, err := os.ReadFile(shotPath)
	if err != nil || len(data) < 8 || string(data[:8]) != "\x89PNG\r\n\x1a\n" {
		t.Fatalf("invalid PNG screenshot at %s (len=%d, err=%v)", shotPath, len(data), err)
	}

	if err := mgr.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if st := mgr.Status(); st.Running || st.Mode != "idle" {
		t.Fatalf("expected idle after Close, got %+v", st)
	}
}
