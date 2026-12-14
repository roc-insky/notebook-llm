package render

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/chromedp/chromedp"
)

// mermaidVersion is the exact upstream release vendored in
// vendor/mermaid.min.js:
//
//	https://cdn.jsdelivr.net/npm/mermaid@11.4.1/dist/mermaid.min.js
//
// The file is the UMD bundle that exposes globalThis.mermaid (it ends with
// "globalThis.mermaid = globalThis.__esbuild_esm_mermaid.default"). Bump the
// file and this constant together; never fetch "latest".
const mermaidVersion = "11.4.1"

//go:embed vendor/mermaid.min.js
var mermaidJS []byte

// renderTimeout bounds one RenderAll call: browser start, page load, every
// diagram in the batch. A call that reaches it loses the browser and reports
// an error; callers leave their placeholders alone.
const renderTimeout = 10 * time.Second

// diagramTimeout is the page-side budget for a single diagram. It is shorter
// than renderTimeout so one pathological diagram cannot starve the rest of the
// batch: the harness records its error and moves on.
const diagramTimeout = 5 * time.Second

// MermaidRenderer turns diagram sources into sanitized inline SVG.
//
// RenderAll returns a slice aligned with srcs. A diagram that could not be
// rendered is the empty string at its index (the caller keeps the placeholder
// for that diagram); a non-nil error means the rendering session itself failed
// and every slot is empty. Implementations must be safe for sequential reuse.
type MermaidRenderer interface {
	RenderAll(ctx context.Context, srcs []string) ([]string, error)
}

// chromedpRenderer renders mermaid through a throwaway headless Chrome.
type chromedpRenderer struct {
	execPath string
}

// NewChromedpRenderer returns a renderer that drives the Chrome/Chromium
// binary at execPath. execPath must name the executable file, not an
// application bundle or directory.
func NewChromedpRenderer(execPath string) MermaidRenderer {
	return &chromedpRenderer{execPath: execPath}
}

// RenderAll renders every source in one browser session and sanitises each
// resulting SVG with SanitizeSVG.
//
// The browser is launched once per call with a fresh temporary profile, its
// network access is cut off at the resolver, and it is killed before the call
// returns. Nothing the page emits escapes SanitizeSVG.
func (r *chromedpRenderer) RenderAll(ctx context.Context, srcs []string) ([]string, error) {
	out := make([]string, len(srcs))
	if len(srcs) == 0 {
		return out, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateExecPath(r.execPath); err != nil {
		return out, err
	}

	// One temporary directory per call: it holds the disposable Chrome profile
	// and the harness page, and it is removed before RenderAll returns.
	workDir, err := os.MkdirTemp("", "notebook-mermaid-")
	if err != nil {
		return out, fmt.Errorf("render: mermaid: temp profile: %w", err)
	}
	defer cleanupWorkDir(workDir)

	harnessDir := filepath.Join(workDir, "harness")
	if err := os.MkdirAll(harnessDir, 0o700); err != nil {
		return out, fmt.Errorf("render: mermaid: harness dir: %w", err)
	}
	harnessPath := filepath.Join(harnessDir, "harness.html")
	if err := os.WriteFile(harnessPath, harnessHTML(srcs), 0o600); err != nil {
		return out, fmt.Errorf("render: mermaid: harness page: %w", err)
	}
	if err := os.WriteFile(filepath.Join(harnessDir, "mermaid.min.js"), mermaidJS, 0o600); err != nil {
		return out, fmt.Errorf("render: mermaid: vendored mermaid: %w", err)
	}

	opts := append([]chromedp.ExecAllocatorOption{}, chromeFlags(workDir)...)
	opts = append(opts, chromedp.ExecPath(r.execPath))

	allocCtx, allocCancel := chromedp.NewExecAllocator(ctx, opts...)
	// Cancelling the allocator kills the browser process (chromedp starts it
	// with exec.CommandContext and waits for it), so no orphan survives.
	defer allocCancel()

	browserCtx, browserCancel := chromedp.NewContext(allocCtx)
	defer browserCancel()

	runCtx, cancel := context.WithTimeout(browserCtx, renderTimeout)
	defer cancel()

	var result harnessResult
	if err := chromedp.Run(runCtx,
		chromedp.Navigate(fileURL(harnessPath)),
		chromedp.Poll("window.__notebookMermaid || null", &result,
			chromedp.WithPollingInterval(20*time.Millisecond),
			chromedp.WithPollingTimeout(renderTimeout),
		),
	); err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return out, fmt.Errorf("render: mermaid: timed out after %s: %w", renderTimeout, err)
		}
		return out, fmt.Errorf("render: mermaid: %w", err)
	}
	if result.Fatal != "" {
		return out, fmt.Errorf("render: mermaid: harness: %s", result.Fatal)
	}
	if len(result.Results) != len(srcs) {
		return out, fmt.Errorf("render: mermaid: harness returned %d diagrams for %d sources", len(result.Results), len(srcs))
	}

	for i, diagram := range result.Results {
		if diagram.SVG == "" {
			continue
		}
		cleaned, err := SanitizeSVG(diagram.SVG)
		if err != nil {
			continue
		}
		out[i] = cleaned
	}
	return out, nil
}

// validateExecPath rejects the mistake the brief calls out explicitly: an
// application bundle or directory instead of the executable inside it.
func validateExecPath(execPath string) error {
	if strings.TrimSpace(execPath) == "" {
		return errors.New("render: mermaid: chrome executable path is empty")
	}
	info, err := os.Stat(execPath)
	if err != nil {
		return fmt.Errorf("render: mermaid: chrome executable: %w", err)
	}
	if info.IsDir() {
		return fmt.Errorf("render: mermaid: chrome executable %q is a directory, not a binary", execPath)
	}
	return nil
}

// chromeFlags is the process's whole isolation boundary.
//
// Network isolation is enforced by the resolver: every hostname resolves to
// NXDOMAIN, and no proxy is consulted, so neither mermaid nor its output can
// fetch anything. The harness only ever navigates to a local file:// URL.
//
// --no-sandbox is added only when running as root (Linux containers), because
// Chrome refuses to start as root with its sandbox on. As a normal user
// (os.Geteuid() != 0, e.g. uid 501 on this Mac) Chrome keeps its own sandbox;
// the flag is pinned to false so chromedp cannot add it behind our back.
// Process isolation is not what stops network access: the resolver rules do,
// and they are identical either way.
func chromeFlags(workDir string) []chromedp.ExecAllocatorOption {
	opts := []chromedp.ExecAllocatorOption{chromedp.UserDataDir(workDir)}
	for _, flag := range chromeFlagList() {
		opts = append(opts, chromedp.Flag(flag.name, flag.value))
	}
	if os.Geteuid() == 0 {
		opts = append(opts, chromedp.Flag("no-sandbox", true))
	} else {
		// Present-but-false: chromedp only adds --no-sandbox by itself when the
		// key is absent and the process is root. Setting it keeps Chrome's own
		// sandbox on for ordinary users.
		opts = append(opts, chromedp.Flag("no-sandbox", false))
	}
	return opts
}

// chromeFlag is one command-line switch; chromeFlags turns these into options.
type chromeFlag struct {
	name  string
	value any
}

// chromeFlagList is the flag set the isolation guarantees are stated over, kept
// separate from chromeFlags so the contract can be tested without launching a
// browser.
func chromeFlagList() []chromeFlag {
	return []chromeFlag{
		{"headless", "new"},
		{"disable-gpu", true},
		// No background traffic of Chrome's own (component updates, variations,
		// safe browsing).
		{"disable-background-networking", true},
		{"disable-extensions", true},
		{"disable-dev-shm-usage", true},
		{"disable-sync", true},
		{"no-first-run", true},
		{"no-default-browser-check", true},
		// Every hostname, including localhost-adjacent names, resolves to
		// NXDOMAIN; no proxy is consulted.
		{"no-proxy-server", true},
		{"host-resolver-rules", "MAP * ~NOTFOUND"},
		{"mute-audio", true},
		{"hide-scrollbars", true},
	}
}

// cleanupWorkDir removes the throwaway profile, retrying briefly: Chrome keeps
// writing to it until it has actually exited, and a single RemoveAll can race
// that exit and leave files behind.
//
// Cleanup never fails the render (the SVG has already been produced), but a
// directory that survives the retries is logged: a silent leak would be
// invisible in production.
func cleanupWorkDir(dir string) {
	deadline := time.Now().Add(2 * time.Second)
	for {
		_ = os.RemoveAll(dir)
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			return
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	// One last attempt after the browser has had time to finish exiting.
	time.Sleep(250 * time.Millisecond)
	if err := os.RemoveAll(dir); err != nil {
		log.Printf("render: mermaid: removing profile %s: %v", dir, err)
		return
	}
	if _, err := os.Stat(dir); err == nil {
		log.Printf("render: mermaid: profile %s still present after cleanup", dir)
	}
}

// fileURL converts an absolute path to a file:// URL for chromedp.Navigate.
func fileURL(path string) string {
	return (&url.URL{Scheme: "file", Path: path}).String()
}

// harnessResult is what the page posts back.
type harnessResult struct {
	Fatal   string           `json:"fatal"`
	Results []harnessDiagram `json:"results"`
}

// harnessDiagram is one diagram's outcome; SVG is empty when Error is set.
type harnessDiagram struct {
	SVG   string `json:"svg"`
	Error string `json:"error"`
}

// harnessHTML builds the throwaway page. The vendored mermaid bundle is loaded
// from a sibling file rather than inlined: the bundle contains "<!--", which is
// legal in an external script but would put an inline <script> into the HTML
// parser's escaped states.
func harnessHTML(srcs []string) []byte {
	sources, err := json.Marshal(srcs)
	if err != nil {
		// []string always marshals; keep the signature honest anyway.
		sources = []byte("[]")
	}
	var b strings.Builder
	b.Grow(len(mermaidJS)/8 + len(sources) + 2048)
	b.WriteString("<!doctype html>\n<html><head><meta charset=\"utf-8\"><title>notebook mermaid</title></head>\n<body>\n")
	b.WriteString("<script src=\"mermaid.min.js\"></script>\n<script>\n")
	b.WriteString("const SOURCES = ")
	b.Write(sources)
	b.WriteString(";\n")
	b.WriteString(harnessJS)
	b.WriteString("\n</script>\n</body></html>\n")
	return []byte(b.String())
}

// harnessJS initialises mermaid and renders every source sequentially, posting
// one {svg, error} pair per source. It never throws: a failure anywhere becomes
// a result with an empty svg, and a failure of the page as a whole becomes
// Fatal, which RenderAll reports as an error.
const harnessJS = `(() => {
  "use strict";

  const DIAGRAM_TIMEOUT_MS = 5000;

  function describe(error) {
    try {
      return String((error && (error.message || error.str)) || error);
    } catch (_) {
      return "unknown error";
    }
  }

  function withTimeout(promise, ms) {
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => reject(new Error("diagram timed out after " + ms + "ms")), ms);
      promise.then(
        (value) => { clearTimeout(timer); resolve(value); },
        (error) => { clearTimeout(timer); reject(error); }
      );
    });
  }

  function finish(value) {
    window.__notebookMermaid = value;
  }

  (async () => {
    // securityLevel strict: mermaid encodes HTML in labels and refuses click
    // handlers. htmlLabels false: labels are <text>/<tspan>, not
    // <foreignObject>, which the sanitizer removes outright.
    mermaid.initialize({
      startOnLoad: false,
      securityLevel: "strict",
      theme: "neutral",
      fontFamily: "-apple-system, BlinkMacSystemFont, 'Segoe UI', 'PingFang SC', 'Hiragino Sans GB', 'Microsoft YaHei', sans-serif",
      htmlLabels: false,
      flowchart: { htmlLabels: false },
      class: { htmlLabels: false },
      state: { htmlLabels: false },
      er: { useMaxWidth: true }
    });

    const results = [];
    for (let i = 0; i < SOURCES.length; i++) {
      try {
        const rendered = await withTimeout(mermaid.render("notebook-mermaid-" + i, SOURCES[i]), DIAGRAM_TIMEOUT_MS);
        const svg = rendered && typeof rendered.svg === "string" ? rendered.svg : "";
        results.push({ svg: svg, error: svg === "" ? "mermaid returned an empty svg" : "" });
      } catch (error) {
        results.push({ svg: "", error: describe(error) });
      }
    }
    finish({ fatal: "", results: results });
  })().catch((error) => finish({ fatal: "harness: " + describe(error), results: [] }));
})();`
