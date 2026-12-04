package browser

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/imyousuf/agentic-test-runner/internal/config"
)

// restoreDesktopViewport puts the shared browser back on a desktop viewport,
// which also turns touch emulation off, so later tests click with a mouse.
func restoreDesktopViewport(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		if _, _, err := testBrowser.SetViewport(1280, 800); err != nil {
			t.Errorf("restoring the desktop viewport: %v", err)
		}
	})
}

func serveHTML(t *testing.T, html string) string {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(html))
	}))
	t.Cleanup(ts.Close)
	return ts.URL
}

const pointerPage = `<!doctype html><html><body>
<button id="b" style="width:200px;height:80px">press</button>
<script>
window.seen = [];
const b = document.getElementById('b');
b.addEventListener('pointerdown', e => seen.push('pointerdown:' + e.pointerType));
b.addEventListener('touchstart', () => seen.push('touchstart'));
b.addEventListener('click', () => seen.push('click'));
</script></body></html>`

func TestAPhoneViewportTapsAndADesktopViewportClicks(t *testing.T) {
	restoreDesktopViewport(t)
	ctx := context.Background()
	if err := testBrowser.Navigate(ctx, serveHTML(t, pointerPage)); err != nil {
		t.Fatal(err)
	}

	press := func() string {
		t.Helper()
		if _, err := testBrowser.Evaluate("window.seen = []"); err != nil {
			t.Fatal(err)
		}
		if err := testBrowser.Click(ctx, "#b", false); err != nil {
			t.Fatalf("Click: %v", err)
		}
		seen, err := testBrowser.Evaluate("window.seen.join(',')")
		if err != nil {
			t.Fatal(err)
		}
		return seen.(string)
	}

	_, phone, err := testBrowser.SetViewport(390, 844)
	if err != nil {
		t.Fatal(err)
	}
	if !phone.Touch {
		t.Error("a phone-sized viewport should report touch")
	}
	if vp, err := testBrowser.GetViewport(); err != nil || !vp.Touch {
		t.Errorf("the page should see a touch screen at phone width: %+v, %v", vp, err)
	}
	if coarse, _ := testBrowser.Evaluate("matchMedia('(pointer: coarse)').matches"); coarse != true {
		t.Errorf("(pointer: coarse) = %v at phone width, want true", coarse)
	}
	if seen := press(); !strings.Contains(seen, "touchstart") || !strings.Contains(seen, "pointerdown:touch") || !strings.Contains(seen, "click") {
		t.Errorf("at phone width a click should be a tap that still clicks, saw %q", seen)
	}

	_, desktop, err := testBrowser.SetViewport(1280, 800)
	if err != nil {
		t.Fatal(err)
	}
	if desktop.Touch {
		t.Error("a desktop viewport should not report touch")
	}
	if seen := press(); strings.Contains(seen, "touchstart") || !strings.Contains(seen, "pointerdown:mouse") || !strings.Contains(seen, "click") {
		t.Errorf("at desktop width a click should be a mouse click, saw %q", seen)
	}
}

func TestADoubleClickAtPhoneWidthStaysADoubleClick(t *testing.T) {
	restoreDesktopViewport(t)
	ctx := context.Background()
	page := `<!doctype html><html><body><button id="b" style="width:200px;height:80px">x</button>
<script>window.dbl = 0; document.getElementById('b').addEventListener('dblclick', () => window.dbl++);</script></body></html>`
	if err := testBrowser.Navigate(ctx, serveHTML(t, page)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := testBrowser.SetViewport(390, 844); err != nil {
		t.Fatal(err)
	}
	if err := testBrowser.Click(ctx, "#b", true); err != nil {
		t.Fatalf("Click: %v", err)
	}
	if n, _ := testBrowser.Evaluate("window.dbl"); n != float64(1) {
		t.Errorf("dblclick fired %v times, want 1", n)
	}
}

// A phone-width viewport from the configuration is a phone too: the pages
// the browser adopts get touch, and a click on them taps, the same as after
// SetViewport.
func TestAConfiguredPhoneViewportTaps(t *testing.T) {
	b, err := New(config.BrowserConfig{
		Headless:  true,
		NoSandbox: true,
		Viewport:  config.ViewportConfig{Width: 390, Height: 844},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	if err := b.Launch(ctx); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	defer b.Close()

	if err := b.NewPage(ctx, serveHTML(t, pointerPage)); err != nil {
		skipIfRendererWedged(t, err)
		t.Fatalf("NewPage: %v", err)
	}
	vp, err := b.GetViewport()
	if err != nil {
		t.Fatal(err)
	}
	if !vp.Touch {
		t.Errorf("a configured 390-wide viewport should be a touch screen: %+v", vp)
	}
	if err := b.Click(ctx, "#b", false); err != nil {
		t.Fatalf("Click: %v", err)
	}
	seen, err := b.Evaluate("window.seen.join(',')")
	if err != nil {
		t.Fatal(err)
	}
	if s, _ := seen.(string); !strings.Contains(s, "touchstart") || !strings.Contains(s, "pointerdown:touch") {
		t.Errorf("a click at a configured phone width should tap; page saw %q", s)
	}
}
