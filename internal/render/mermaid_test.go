//go:build chromium

// These tests drive a real Chrome and are therefore gated behind the chromium
// build tag:
//
//	go test -tags chromium ./internal/render -run Mermaid -v
//
// They are skipped (not failed) when no Chrome/Chromium binary is installed.
package render_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"notebook/internal/render"
)

// chromeBinary locates a Chrome/Chromium executable, preferring the env
// override so CI can point at a specific build.
func chromeBinary(t *testing.T) string {
	t.Helper()
	candidates := []string{os.Getenv("NOTEBOOK_CHROME")}
	candidates = append(candidates,
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		"/Applications/Chromium.app/Contents/MacOS/Chromium",
		"/usr/bin/google-chrome",
		"/usr/bin/google-chrome-stable",
		"/usr/bin/chromium",
		"/usr/bin/chromium-browser",
		"/snap/bin/chromium",
	)
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	for _, name := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "chrome"} {
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
	}
	t.Skip("no chrome/chromium binary found; set NOTEBOOK_CHROME to run these tests")
	return ""
}

func TestMermaidRenderAll(t *testing.T) {
	renderer := render.NewChromedpRenderer(chromeBinary(t))

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	srcs := []string{
		"graph LR\n  A[开始] --> B{ok?}\n  B -->|yes| C[完成]\n  B -->|no| A",
		"sequenceDiagram\n  participant A as 客户端\n  participant B as 服务端\n  A->>B: 请求\n  B-->>A: 响应",
		"this is not a mermaid diagram",
	}
	got, err := renderer.RenderAll(ctx, srcs)
	if err != nil {
		t.Fatalf("RenderAll: %v", err)
	}
	if len(got) != len(srcs) {
		t.Fatalf("RenderAll returned %d results for %d sources", len(got), len(srcs))
	}

	for i := 0; i < 2; i++ {
		svg := got[i]
		if !strings.HasPrefix(svg, "<svg") {
			t.Fatalf("diagram %d: want an <svg> root, got %q", i, truncate(svg, 200))
		}
		if strings.Contains(svg, "foreignObject") {
			t.Errorf("diagram %d: foreignObject survived sanitizing", i)
		}
		if strings.Contains(strings.ToLower(svg), "<script") {
			t.Errorf("diagram %d: script survived sanitizing", i)
		}
		if strings.Contains(strings.ToLower(svg), "onerror") || strings.Contains(strings.ToLower(svg), "onclick") {
			t.Errorf("diagram %d: event handler attribute survived sanitizing", i)
		}
		if strings.Contains(svg, "http://") {
			// The SVG namespace is the only permitted http:// string.
			stripped := strings.ReplaceAll(svg, "http://www.w3.org/2000/svg", "")
			if strings.Contains(stripped, "http://") {
				t.Errorf("diagram %d: external URL survived sanitizing", i)
			}
		}
	}

	if !strings.Contains(got[0], "开始") || !strings.Contains(got[0], "完成") {
		t.Errorf("flowchart labels were lost: labels must be <text>, not <foreignObject>: %q", truncate(got[0], 400))
	}
	if !strings.Contains(got[1], "客户端") {
		t.Errorf("sequence diagram labels were lost: %q", truncate(got[1], 400))
	}
	// The theme lives in an inline <style> block; losing it would leave every
	// diagram unstyled, so the sanitizer must keep benign CSS.
	if !strings.Contains(got[0], "<style") || !strings.Contains(got[0], "fill:") {
		t.Errorf("mermaid's theme stylesheet did not survive sanitizing: %q", truncate(got[0], 300))
	}
	if got[2] != "" {
		t.Fatalf("invalid diagram: want an empty slot so the caller degrades just that diagram, got %q", truncate(got[2], 200))
	}
	t.Logf("flowchart %d bytes, sequence %d bytes", len(got[0]), len(got[1]))
}

func TestMermaidRenderAllEscapesInjectionInLabels(t *testing.T) {
	renderer := render.NewChromedpRenderer(chromeBinary(t))

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	srcs := []string{
		"graph LR\n  A[\"<img src=x onerror=alert(1)>\"] --> B[\"<script>alert(2)</script>\"]",
	}
	got, err := renderer.RenderAll(ctx, srcs)
	if err != nil {
		t.Fatalf("RenderAll: %v", err)
	}
	svg := strings.ToLower(got[0])
	for _, bad := range []string{"<img", "<script", "onerror", "alert(1)"} {
		if strings.Contains(svg, bad) {
			t.Errorf("injected markup %q reached the sanitized output: %q", bad, truncate(got[0], 400))
		}
	}
}

func TestMermaidRenderAllEmptySourcesSkipsBrowser(t *testing.T) {
	// An empty batch must not launch Chrome at all: a bogus path proves it.
	renderer := render.NewChromedpRenderer("/nonexistent/chrome")
	got, err := renderer.RenderAll(context.Background(), nil)
	if err != nil {
		t.Fatalf("RenderAll(nil): %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("RenderAll(nil) returned %d results", len(got))
	}
}

func TestMermaidRenderAllRejectsBadExecutable(t *testing.T) {
	cases := map[string]string{
		"empty":      "",
		"missing":    "/nonexistent/chrome",
		"directory":  t.TempDir(),
		"app bundle": "/Applications/Google Chrome.app",
	}
	for name, path := range cases {
		t.Run(name, func(t *testing.T) {
			renderer := render.NewChromedpRenderer(path)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			got, err := renderer.RenderAll(ctx, []string{"graph LR\n  A-->B"})
			if err == nil {
				t.Fatal("want an error for a non-executable path")
			}
			if len(got) != 1 || got[0] != "" {
				t.Fatalf("failed call must return empty slots, got %q", got)
			}
			if !strings.Contains(err.Error(), "render: mermaid:") {
				t.Errorf("error is not attributed to the renderer: %v", err)
			}
		})
	}
}

func TestMermaidRenderAllHonoursCancelledContext(t *testing.T) {
	renderer := render.NewChromedpRenderer(chromeBinary(t))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	done := make(chan error, 1)
	go func() {
		_, err := renderer.RenderAll(ctx, []string{"graph LR\n  A-->B"})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("want an error for a cancelled context")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("RenderAll ignored a cancelled context")
	}
}

func TestMermaidRenderAllCleansUp(t *testing.T) {
	renderer := render.NewChromedpRenderer(chromeBinary(t))

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// Two calls in a row: each one must clean up after itself, so nothing
	// accumulates between renders.
	for i := 0; i < 2; i++ {
		if _, err := renderer.RenderAll(ctx, []string{"graph LR\n  A-->B"}); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
		if leftovers := tempProfiles(t); len(leftovers) != 0 {
			t.Fatalf("call %d left temp profiles behind: %v", i, leftovers)
		}
	}

	// Chrome's exit is asynchronous even after chromedp's Kill, so allow a
	// moment for the process to disappear.
	deadline := time.Now().Add(10 * time.Second)
	for {
		orphans := chromiumProcesses(t)
		if len(orphans) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("chrome processes survived RenderAll: %v", orphans)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// tempProfiles lists leftover throwaway profiles created by RenderAll.
func tempProfiles(t *testing.T) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(os.TempDir(), "notebook-mermaid-*"))
	if err != nil {
		t.Fatalf("glob temp profiles: %v", err)
	}
	return matches
}

// chromiumProcesses lists live Chrome processes still pointed at one of our
// throwaway profiles.
func chromiumProcesses(t *testing.T) []string {
	t.Helper()
	out, err := exec.Command("ps", "-axo", "pid=,command=").Output()
	if err != nil {
		t.Skipf("cannot list processes: %v", err)
	}
	var found []string
	for _, line := range strings.Split(string(out), "\n") {
		// Only a process actually started with one of our profiles counts.
		// Matching the profile name anywhere in the command line would also
		// catch shells that merely mention it (this test's own wrapper, for
		// example).
		if !profileFlagPattern.MatchString(line) {
			continue
		}
		found = append(found, strings.TrimSpace(line))
	}
	return found
}

// profileFlagPattern matches a browser started on one of our throwaway
// profiles.
var profileFlagPattern = regexp.MustCompile(`--user-data-dir=\S*notebook-mermaid-`)

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
