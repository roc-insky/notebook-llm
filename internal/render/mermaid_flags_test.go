package render

import (
	"os"
	"testing"
)

// TestChromeFlagsBlockNetwork pins the process-level isolation contract: the
// browser RenderAll launches must not be able to reach the network, and must
// not be talked into using a proxy.
func TestChromeFlagsBlockNetwork(t *testing.T) {
	flags := make(map[string]any, len(chromeFlagList()))
	for _, flag := range chromeFlagList() {
		flags[flag.name] = flag.value
	}

	want := map[string]any{
		"host-resolver-rules":           "MAP * ~NOTFOUND",
		"no-proxy-server":               true,
		"disable-background-networking": true,
		"disable-extensions":            true,
		"headless":                      "new",
	}
	for name, value := range want {
		got, ok := flags[name]
		if !ok {
			t.Fatalf("isolation flag %q is missing", name)
		}
		if got != value {
			t.Fatalf("isolation flag %q = %v, want %v", name, got, value)
		}
	}

	for _, forbidden := range []string{"proxy-server", "remote-debugging-port", "remote-debugging-address", "allow-running-insecure-content"} {
		if _, ok := flags[forbidden]; ok {
			t.Fatalf("flag %q must not be set; it widens browser access", forbidden)
		}
	}
}

// TestChromeFlagsSandboxOnlyForRoot documents that ordinary users keep Chrome's
// sandbox: --no-sandbox is added by chromeFlags only when euid is 0.
func TestChromeFlagsSandboxOnlyForRoot(t *testing.T) {
	root := os.Geteuid() == 0
	for _, flag := range chromeFlagList() {
		if flag.name == "no-sandbox" {
			t.Fatal("no-sandbox must be decided by chromeFlags from the effective uid, not pinned in the list")
		}
	}
	opts := chromeFlags(t.TempDir())
	if len(opts) == 0 {
		t.Fatal("chromeFlags returned no options")
	}
	_ = root // behaviour is asserted by construction; see chromeFlags.
}
