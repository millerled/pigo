package browser

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// DiscoverExecutable locates a real local Chromium-family executable (Chrome, Edge,
// or Playwright Chromium), unwrapping Scoop .shim launchers on Windows.
func DiscoverExecutable(explicit string) (string, string) {
	if s := strings.TrimSpace(explicit); s != "" {
		if _, err := os.Stat(s); err == nil {
			return unwrapShim(s), "configured"
		}
	}

	var cands []struct {
		path string
		kind string
	}

	switch runtime.GOOS {
	case "windows":
		pf := os.Getenv("ProgramFiles")
		pf86 := os.Getenv("ProgramFiles(x86)")
		local := os.Getenv("LOCALAPPDATA")
		home, _ := os.UserHomeDir()

		if pf != "" {
			cands = append(cands,
				struct{ path, kind string }{filepath.Join(pf, "Google", "Chrome", "Application", "chrome.exe"), "chrome"},
			)
		}
		if pf86 != "" {
			cands = append(cands,
				struct{ path, kind string }{filepath.Join(pf86, "Google", "Chrome", "Application", "chrome.exe"), "chrome"},
			)
		}
		if local != "" {
			cands = append(cands,
				struct{ path, kind string }{filepath.Join(local, "Google", "Chrome", "Application", "chrome.exe"), "chrome"},
			)
		}
		if home != "" {
			cands = append(cands,
				struct{ path, kind string }{filepath.Join(home, "scoop", "apps", "googlechrome", "current", "chrome.exe"), "chrome"},
			)
		}
		if pf86 != "" {
			cands = append(cands,
				struct{ path, kind string }{filepath.Join(pf86, "Microsoft", "Edge", "Application", "msedge.exe"), "msedge"},
			)
		}
		if pf != "" {
			cands = append(cands,
				struct{ path, kind string }{filepath.Join(pf, "Microsoft", "Edge", "Application", "msedge.exe"), "msedge"},
			)
		}
		if local != "" {
			matches, _ := filepath.Glob(filepath.Join(local, "ms-playwright", "chromium-*", "chrome-win*", "chrome.exe"))
			sort.Sort(sort.Reverse(sort.StringSlice(matches)))
			for _, m := range matches {
				cands = append(cands, struct{ path, kind string }{m, "playwright-chromium"})
			}
		}

	case "darwin":
		cands = append(cands,
			struct{ path, kind string }{"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome", "chrome"},
			struct{ path, kind string }{"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge", "msedge"},
			struct{ path, kind string }{"/Applications/Chromium.app/Contents/MacOS/Chromium", "chromium"},
		)

	default:
		cands = append(cands,
			struct{ path, kind string }{"/usr/bin/google-chrome", "chrome"},
			struct{ path, kind string }{"/usr/bin/chromium", "chromium"},
			struct{ path, kind string }{"/usr/bin/chromium-browser", "chromium"},
			struct{ path, kind string }{"/usr/bin/microsoft-edge", "msedge"},
		)
	}

	for _, c := range cands {
		if c.path == "" {
			continue
		}
		if info, err := os.Stat(c.path); err == nil && !info.IsDir() {
			return unwrapShim(c.path), c.kind
		}
	}

	for _, name := range []string{"chrome", "google-chrome", "chromium", "msedge"} {
		if p, err := exec.LookPath(name); err == nil {
			return unwrapShim(p), name
		}
	}
	return "", ""
}

func unwrapShim(exePath string) string {
	if runtime.GOOS != "windows" {
		return exePath
	}
	lower := strings.ToLower(exePath)
	if !strings.HasSuffix(lower, ".exe") || !strings.Contains(lower, `scoop\shims`) {
		return exePath
	}
	shimPath := exePath[:len(exePath)-4] + ".shim"
	if target := parseScoopShim(shimPath); target != "" {
		if info, err := os.Stat(target); err == nil && !info.IsDir() {
			return target
		}
	}
	return exePath
}

// parseScoopShim extracts the real executable path from a Scoop .shim file.
func parseScoopShim(shimPath string) string {
	raw, err := os.ReadFile(shimPath)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(strings.ToLower(line), "path") {
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq < 0 {
			continue
		}
		val := strings.TrimSpace(line[eq+1:])
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		return strings.TrimSpace(val)
	}
	return ""
}

// DiscoverEgoBrowser returns the path to Ego Lite's ego-browser CLI if installed.
func DiscoverEgoBrowser() string {
	if p, err := exec.LookPath("ego-browser"); err == nil {
		return p
	}
	return ""
}
