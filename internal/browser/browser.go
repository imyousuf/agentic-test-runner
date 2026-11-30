// Package browser provides browser lifecycle and control for behavior testing.
package browser

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/parser"
	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/cdp"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"

	"github.com/imyousuf/agentic-test-runner/internal/config"
	"github.com/imyousuf/agentic-test-runner/internal/process"
)

// Browser manages browser lifecycle and page interactions.
type Browser struct {
	browser    *rod.Browser
	pages      []*rod.Page
	current    int // index of current page
	config     config.BrowserConfig
	controlURL string // CDP WebSocket URL for connecting to this browser
	connected  bool   // true when connected to an external browser (don't close it)
	mu         sync.RWMutex

	// Track pages created by this instance (for cleanup when connected)
	ownedPages map[*rod.Page]bool

	// pageSwitchMu protects compound operations that switch pages and switch back.
	// Separate from mu to avoid deadlock since SelectPage/GetComputedStyles acquire mu.
	pageSwitchMu sync.Mutex

	// adoptMu serialises taking ownership of a target. See adoptTarget: two
	// callers reaching the same new target must not each attach a session to
	// it. Held across CDP calls, so it is never taken while holding mu.
	adoptMu sync.Mutex

	// Event tracking
	consoleMessages []ConsoleMessage
	networkRequests []NetworkRequest
	consoleMu       sync.Mutex
	networkMu       sync.Mutex

	// Target tracking for detecting manually opened tabs
	targetIDs map[proto.TargetTargetID]*rod.Page

	// touchTargets holds the pages SetViewport gave a phone-sized viewport,
	// which emulate a touch screen; Click taps those rather than clicks.
	// Guarded by mu.
	touchTargets map[proto.TargetTargetID]bool

	// Spoofed user agent derived from the actual browser version
	spoofedUA       string
	spoofedPlatform string

	// Recording session (nil when not recording)
	recording *RecordingSession

	// In-page agent HUD (nil when not enabled)
	hud *hudSession

	// targetEvents serialises target bookkeeping off rod's event-dispatch
	// goroutine. See queueTargetEvent.
	targetEvents chan func()

	// windowed is true when the browser shows its pages in windows on a
	// desktop where ATR keeps it from taking the user's focus — Linux, for
	// now. See focus.go.
	windowed bool
	// focus gives the user's window the focus back when the browser takes
	// it. Nil when there is no desktop to do that on.
	focus *focusKeeper

	// focusHolds are the pages whose focus is being held after the user's
	// window was given the focus back, keyed by target. See holdFocus.
	focusHoldMu sync.Mutex
	focusHolds  map[proto.TargetTargetID]*focusHold
	// focusHoldFor overrides focusHoldTime, for tests that cannot wait two
	// minutes to see a hold lapse.
	focusHoldFor time.Duration
	// focusEmulationMu serialises the calls that put a hold into effect and
	// take it out. See applyFocusHold.
	focusEmulationMu sync.Mutex
}

// ConsoleMessage represents a browser console message.
type ConsoleMessage struct {
	Level     string    `json:"level"`
	Text      string    `json:"text"`
	URL       string    `json:"url,omitempty"`
	Line      int       `json:"line,omitempty"`
	Timestamp time.Time `json:"timestamp"`
}

// NetworkRequest represents a captured network request.
type NetworkRequest struct {
	ID           string            `json:"id"`
	URL          string            `json:"url"`
	Method       string            `json:"method"`
	Status       int               `json:"status"`
	StatusText   string            `json:"status_text"`
	ResourceType string            `json:"resource_type"`
	StartTime    time.Time         `json:"start_time"`
	Duration     time.Duration     `json:"duration,omitempty"`
	Failed       bool              `json:"failed"`
	ErrorText    string            `json:"error_text,omitempty"`
	Headers      map[string]string `json:"headers,omitempty"`
}

// New creates a new browser instance with the given configuration.
// defaultViewport is used when a caller builds a BrowserConfig by hand and
// leaves the viewport at zero.
//
// It exists because NoDefaultDevice took away rod's. rod used to emulate
// devices.LaptopWithMDPIScreen on every page, so a zero viewport silently
// became 1280x800; without that, a headless page falls back to whatever size
// Chrome starts with, and an in-page overlay such as the HUD can end up
// covering the control a test is trying to click. Viper supplies this for the
// CLI, but a struct literal bypasses viper.
const (
	defaultViewportWidth  = 1280
	defaultViewportHeight = 800
)

func New(cfg config.BrowserConfig) (*Browser, error) {
	if cfg.Viewport.Width <= 0 || cfg.Viewport.Height <= 0 {
		cfg.Viewport.Width = defaultViewportWidth
		cfg.Viewport.Height = defaultViewportHeight
	}
	return &Browser{
		config:          cfg,
		pages:           make([]*rod.Page, 0),
		current:         -1,
		ownedPages:      make(map[*rod.Page]bool),
		consoleMessages: make([]ConsoleMessage, 0),
		networkRequests: make([]NetworkRequest, 0),
		targetIDs:       make(map[proto.TargetTargetID]*rod.Page),
		touchTargets:    make(map[proto.TargetTargetID]bool),
	}, nil
}

// CLIOptions configures browser for CLI usage with sensible defaults.
type CLIOptions struct {
	Headless    bool   // default: false (visible browser)
	Sandbox     bool   // default: false (disabled for Ubuntu 23.10+ compatibility)
	CDPEndpoint string // if set, connect to existing browser instead of launching
}

// NewForCLI creates a browser configured for CLI usage.
// It applies CLI-friendly defaults: visible browser, no sandbox.
func NewForCLI(baseCfg config.BrowserConfig, opts CLIOptions) (*Browser, error) {
	// Apply CLI defaults
	baseCfg.Headless = opts.Headless
	baseCfg.NoSandbox = !opts.Sandbox
	return New(baseCfg)
}

// LaunchOrConnect either connects to an existing browser via CDP endpoint,
// or launches a new browser instance.
func (b *Browser) LaunchOrConnect(ctx context.Context, cdpEndpoint string) error {
	if cdpEndpoint != "" {
		return b.Connect(ctx, cdpEndpoint)
	}
	return b.Launch(ctx)
}

// Launch starts a new browser instance.
func (b *Browser) Launch(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	var l *launcher.Launcher

	if b.config.Executable == "auto" || b.config.Executable == "" {
		// Check if a specific version is requested
		if b.config.Version != "" {
			browserPath, err := b.resolveBrowserVersion()
			if err != nil {
				return fmt.Errorf("failed to resolve browser version: %w", err)
			}
			l = launcher.New().Bin(browserPath)
		} else {
			// Use rod's auto-download feature (default bundled version)
			l = launcher.New()
		}
	} else {
		// Use specified browser path
		l = launcher.New().Bin(b.config.Executable)
	}

	// Determine user data directory
	userDataDir := b.config.DataDir
	if userDataDir == "" {
		userDataDir = b.config.CacheDir // Backward compatibility
	}
	if userDataDir == "" && b.config.PersistSession {
		// Use default location when persist is enabled but no dir specified
		atrDir, err := GetATRDir()
		if err != nil {
			return fmt.Errorf("failed to get ATR directory: %w", err)
		}
		userDataDir = filepath.Join(atrDir, "browser-data")
	}

	// Set user data directory if specified
	// Note: When UserDataDir is set, rod does NOT delete it on close
	// (it only cleans up temp directories when UserDataDir is not set)
	if userDataDir != "" {
		var err error
		userDataDir, err = expandPath(userDataDir)
		if err != nil {
			return fmt.Errorf("failed to expand data directory path: %w", err)
		}
		// Create directory with restrictive permissions (user-only) for security
		// Browser data contains sensitive cookies and session data
		if err := os.MkdirAll(userDataDir, 0700); err != nil {
			return fmt.Errorf("failed to create browser data directory %s: %w", userDataDir, err)
		}

		// A persisted profile keeps Chrome's single-instance lock. Stopping
		// the daemon kills Chrome outright, so that lock routinely survives
		// pointing at a process that no longer exists — and the next Chrome
		// sees it, tries to hand the profile to an instance that is gone, and
		// exits before rod can talk to it. The daemon then comes up with no
		// browser behind it and the first command fails with a bare EOF.
		clearStaleProfileLock(userDataDir)
		markProfileCleanExit(userDataDir)
		clearSessionRestore(userDataDir)
		l = l.UserDataDir(userDataDir)
	}

	// Set headless mode
	l = l.Headless(b.config.Headless)

	// Disable sandbox if configured (needed on Ubuntu 23.10+ with AppArmor)
	if b.config.NoSandbox {
		l = l.Set("no-sandbox")
	}

	// Ignore HTTPS certificate errors if configured (useful for local dev with self-signed certs)
	if b.config.IgnoreHTTPSErrors {
		l = l.Set("ignore-certificate-errors")
	}

	// In headless mode, set explicit window size since there's no physical window
	if b.config.Headless && b.config.Viewport.Width > 0 && b.config.Viewport.Height > 0 {
		l = l.Set("window-size", fmt.Sprintf("%d,%d", b.config.Viewport.Width, b.config.Viewport.Height))
	}

	// Launch and get control URL
	controlURL, err := l.Launch()
	if err != nil {
		return fmt.Errorf("failed to launch browser: %w", err)
	}

	b.windowed = !b.config.Headless && keepsOutOfTheWay
	if b.windowed {
		// Connected on first use, not here: launching never waits on the
		// desktop, and b.mu is held.
		if connect := desktopConnector(l.PID()); connect != nil {
			b.focus = newFocusKeeper(connect)
		}
	}

	// Store the control URL for external access (e.g., MCP servers)
	b.controlURL = controlURL

	// NoDefaultDevice: rod otherwise emulates devices.LaptopWithMDPIScreen on
	// every page it touches, so merely listing tabs pins them to 1280x800 and
	// overrides whatever "atr browser viewport" was told to use.
	browser := rod.New().ControlURL(controlURL).NoDefaultDevice()
	if b.config.SlowMotion > 0 {
		browser = browser.SlowMotion(b.config.SlowMotion)
	}

	if err := browser.Connect(); err != nil {
		return fmt.Errorf("failed to connect to browser: %w", err)
	}

	b.browser = browser

	// Build a realistic user agent from the actual browser version
	b.initUserAgent()

	// In headed mode, maximize the window via CDP so it fills the screen.
	// The page will naturally reflow if the user resizes the window.
	if !b.config.Headless {
		b.maximizeWindow()
	}

	// Start listening for new tabs opened manually
	b.startTargetListener()

	return nil
}

// maximizeWindow maximizes the browser window via CDP.
// This is used in headed mode so the page fills the screen naturally.
func (b *Browser) maximizeWindow() {
	pages, err := b.browser.Pages()
	if err != nil || len(pages) == 0 {
		return
	}

	// Get the window ID from the first page
	result, err := proto.BrowserGetWindowForTarget{}.Call(pages[0])
	if err != nil {
		return
	}

	// Maximize the window
	_ = proto.BrowserSetWindowBounds{
		WindowID: result.WindowID,
		Bounds:   &proto.BrowserBounds{WindowState: proto.BrowserWindowStateMaximized},
	}.Call(b.browser)
}

// clearViewportOverride clears any EmulationSetDeviceMetricsOverride on a page,
// restoring the natural window-based viewport.
func (b *Browser) clearViewportOverride(page *rod.Page) {
	_ = proto.EmulationClearDeviceMetricsOverride{}.Call(page)
}

// initUserAgent queries the browser for its real version and builds a realistic
// user agent string that matches a normal Chrome installation on the current OS.
func (b *Browser) initUserAgent() {
	ver, err := proto.BrowserGetVersion{}.Call(b.browser)
	if err != nil {
		return
	}

	// Extract Chrome version from Product (e.g., "Chrome/114.0.5735.199" or "HeadlessChrome/...")
	chromeVersion := ""
	product := ver.Product
	if idx := strings.Index(product, "/"); idx >= 0 {
		chromeVersion = product[idx+1:]
	}
	if chromeVersion == "" {
		return
	}

	// Build a platform-appropriate user agent
	var platformToken string
	switch runtime.GOOS {
	case "darwin":
		platformToken = "Macintosh; Intel Mac OS X 10_15_7"
		b.spoofedPlatform = "macOS"
	case "windows":
		platformToken = "Windows NT 10.0; Win64; x64"
		b.spoofedPlatform = "Windows"
	default:
		platformToken = "X11; Linux x86_64"
		b.spoofedPlatform = "Linux"
	}

	b.spoofedUA = fmt.Sprintf(
		"Mozilla/5.0 (%s) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%s Safari/537.36",
		platformToken, chromeVersion,
	)
}

// applyUserAgent sets the spoofed user agent on a page via CDP.
func (b *Browser) applyUserAgent(page *rod.Page) {
	if b.spoofedUA == "" {
		return
	}
	_ = proto.NetworkSetUserAgentOverride{
		UserAgent: b.spoofedUA,
		Platform:  b.spoofedPlatform,
	}.Call(page)
}

// resolveBrowserVersion resolves and downloads the requested browser version.
// Returns the path to the browser executable.
func (b *Browser) resolveBrowserVersion() (string, error) {
	atrDir, err := GetATRDir()
	if err != nil {
		return "", fmt.Errorf("failed to get ATR directory: %w", err)
	}

	// Resolve version from config
	versionInfo, err := ResolveVersion(b.config.Version, atrDir)
	if err != nil {
		return "", err
	}
	if versionInfo == nil {
		return "", fmt.Errorf("no version info resolved")
	}

	// Check if browser is already downloaded
	browserDir := filepath.Join(atrDir, "browsers", versionInfo.Version)
	browserPath := getBrowserExecutable(browserDir, versionInfo.Platform)

	if _, err := os.Stat(browserPath); err == nil {
		// Browser already exists
		return browserPath, nil
	}

	// Download and extract browser (only print during first-time download)
	fmt.Fprintf(os.Stderr, "Downloading Chrome %s...\n", versionInfo.Version)
	if err := downloadAndExtractBrowser(versionInfo.URL, browserDir); err != nil {
		return "", fmt.Errorf("failed to download browser: %w", err)
	}

	// Verify browser executable exists
	if _, err := os.Stat(browserPath); err != nil {
		return "", fmt.Errorf("browser executable not found after extraction: %s", browserPath)
	}

	return browserPath, nil
}

// getBrowserExecutable returns the path to the browser executable for a platform.
func getBrowserExecutable(browserDir, platform string) string {
	switch {
	case strings.HasPrefix(platform, "mac"):
		// macOS: chrome-mac-arm64/Google Chrome for Testing.app/Contents/MacOS/Google Chrome for Testing
		return filepath.Join(browserDir, "chrome-"+platform, "Google Chrome for Testing.app", "Contents", "MacOS", "Google Chrome for Testing")
	case strings.HasPrefix(platform, "linux"):
		// Linux: chrome-linux64/chrome
		return filepath.Join(browserDir, "chrome-linux64", "chrome")
	case strings.HasPrefix(platform, "win"):
		// Windows: chrome-win64/chrome.exe
		return filepath.Join(browserDir, "chrome-"+platform, "chrome.exe")
	default:
		return ""
	}
}

// downloadAndExtractBrowser downloads and extracts the browser from URL.
func downloadAndExtractBrowser(url, destDir string) error {
	// Create temp file for download
	tmpFile, err := os.CreateTemp("", "chrome-*.zip")
	if err != nil {
		return fmt.Errorf("failed to create temp file: %w", err)
	}
	defer os.Remove(tmpFile.Name())
	defer tmpFile.Close()

	// Download
	resp, err := http.Get(url)
	if err != nil {
		return fmt.Errorf("failed to download: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download failed with status %d", resp.StatusCode)
	}

	if _, err := io.Copy(tmpFile, resp.Body); err != nil {
		return fmt.Errorf("failed to save download: %w", err)
	}
	tmpFile.Close()

	// Create destination directory
	if err := os.MkdirAll(destDir, 0755); err != nil {
		return fmt.Errorf("failed to create directory: %w", err)
	}

	// Extract zip
	if err := extractZip(tmpFile.Name(), destDir); err != nil {
		return fmt.Errorf("failed to extract: %w", err)
	}

	// Make executable on Unix
	if runtime.GOOS != "windows" {
		// Find and chmod the chrome executable
		filepath.Walk(destDir, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				fmt.Fprintf(os.Stderr, "Warning: failed to walk %s: %v\n", path, err)
				return nil
			}
			name := filepath.Base(path)
			if name == "chrome" || name == "Google Chrome for Testing" {
				if err := os.Chmod(path, 0755); err != nil {
					fmt.Fprintf(os.Stderr, "Warning: failed to chmod %s: %v\n", path, err)
				}
			}
			return nil
		})
	}

	return nil
}

// extractZip extracts a zip file to destination directory.
func extractZip(zipPath, destDir string) error {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer r.Close()

	for _, f := range r.File {
		fpath := filepath.Join(destDir, f.Name)

		// Security check: prevent zip slip
		if !strings.HasPrefix(fpath, filepath.Clean(destDir)+string(os.PathSeparator)) {
			return fmt.Errorf("invalid file path in zip: %s", f.Name)
		}

		if f.FileInfo().IsDir() {
			os.MkdirAll(fpath, 0755)
			continue
		}

		if err := os.MkdirAll(filepath.Dir(fpath), 0755); err != nil {
			return err
		}

		outFile, err := os.OpenFile(fpath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, f.Mode())
		if err != nil {
			return err
		}

		rc, err := f.Open()
		if err != nil {
			outFile.Close()
			return err
		}

		_, err = io.Copy(outFile, rc)
		outFile.Close()
		rc.Close()

		if err != nil {
			return err
		}
	}

	return nil
}

// Connect connects to an existing browser instance via CDP endpoint.
func (b *Browser) Connect(ctx context.Context, cdpEndpoint string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	// NoDefaultDevice: see Launch. Attaching must not resize the caller's tabs.
	browser := rod.New().ControlURL(cdpEndpoint).NoDefaultDevice()
	if b.config.SlowMotion > 0 {
		browser = browser.SlowMotion(b.config.SlowMotion)
	}

	if err := browser.Connect(); err != nil {
		return fmt.Errorf("failed to connect to browser at %s: %w", cdpEndpoint, err)
	}

	// Store the control URL for external access
	b.controlURL = cdpEndpoint

	// Ignore HTTPS certificate errors if configured (useful for local dev with self-signed certs)
	if b.config.IgnoreHTTPSErrors {
		// Not the Must form: a browser that refuses this is still usable for
		// everything that is not a self-signed certificate, and panicking
		// here would take down a daemon that was about to work fine.
		if err := browser.IgnoreCertErrors(true); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: could not disable certificate checking: %v\n", err)
		}
	}

	b.browser = browser
	b.connected = true

	// Build a realistic user agent from the actual browser version
	b.initUserAgent()

	// Whether the browser has windows is the browser's to say, not this
	// process's configuration: `atr run --headless` reusing a headed daemon
	// still drives a browser on the user's desktop.
	if ver, err := (proto.BrowserGetVersion{}).Call(browser); err == nil {
		b.windowed = !reportsHeadless(ver.Product, ver.UserAgent) && keepsOutOfTheWay
	}
	if b.windowed {
		// The browser's windows are told from everybody else's by its
		// process ID, which a browser this process did not start has to be
		// asked for. Without it nothing is guarded: telling them apart by
		// class would take the user's own Chrome for this one.
		if connect := desktopConnector(browserProcessID(browser)); connect != nil {
			b.focus = newFocusKeeper(connect)
		}
	}

	// Sync existing pages from the connected browser
	b.syncExistingPages()

	// Start listening for new tabs opened manually
	b.startTargetListener()

	return nil
}

// browserProcessID asks a browser for its own process ID, or returns 0 when it
// will not say.
func browserProcessID(browser *rod.Browser) int {
	info, err := (proto.SystemInfoGetProcessInfo{}).Call(browser)
	if err != nil {
		return 0
	}
	for _, p := range info.ProcessInfo {
		if p.Type == "browser" {
			return p.ID
		}
	}
	return 0
}

// reportsHeadless reports whether a browser's Browser.getVersion says it runs
// headless.
//
// The product name alone does not: Chrome's current headless mode — what a
// plain --headless gives, and what rod launches — reports "Chrome/155..." like
// a headed browser, and only the old mode said "HeadlessChrome". Read from the
// product alone, every headless daemon looked windowed to a process connecting
// to it. The user agent says HeadlessChrome in both modes. It is the browser's
// own, not the per-page override ATR sets.
func reportsHeadless(product, userAgent string) bool {
	return strings.HasPrefix(product, "HeadlessChrome") || strings.Contains(userAgent, "HeadlessChrome")
}

// CDPEndpoint returns the CDP WebSocket URL for this browser.
// This can be used by external tools (like MCP servers) to connect to this browser.
func (b *Browser) CDPEndpoint() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.controlURL
}

// Close closes the browser and all pages.
// When connected to an external browser (e.g., a running server), only pages
// created by this instance are closed; the browser process is left running.
func (b *Browser) Close() error {
	// Stop recording if active (before acquiring lock since StopRecording acquires it)
	if b.recording != nil && b.recording.active {
		b.StopRecording()
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	b.focus.close()
	b.focus = nil
	b.releaseFocusHolds()

	if b.browser == nil {
		return nil
	}

	if b.connected {
		// Only close pages we created, leave the browser running
		for page := range b.ownedPages {
			page.Close()
		}
		b.ownedPages = make(map[*rod.Page]bool)
		return nil
	}

	// The target listener goroutine will naturally stop when browser is closed
	return b.browser.Close()
}

// defaultPageLoadTimeout bounds waiting for a page to finish loading when the
// config does not say.
const defaultPageLoadTimeout = 45 * time.Second

// waitLoad waits for a page to finish loading, bounded.
//
// rod's WaitLoad has no deadline of its own, and Chrome does occasionally
// never answer the Runtime.evaluate it issues — a wedged renderer, or a
// target created while the browser is under load. Unbounded, that turns a
// stalled page into a hung process: the caller waits forever and there is
// nothing to say why. Bounded, it is an ordinary error that can be reported
// or retried.
func (b *Browser) waitLoad(page *rod.Page) error {
	timeout := b.config.PageTimeout
	if timeout <= 0 {
		timeout = defaultPageLoadTimeout
	}

	// The wait is taken in slices, with a liveness probe between them, rather
	// than in one call for the whole budget.
	//
	// Waiting for load means asking the renderer, so a renderer that has
	// stopped answering produces the same silence as a page that is slow —
	// and the whole budget is spent before either is reported. Probing
	// between slices tells the two apart in seconds: a page that is merely
	// slow still evaluates script while it loads.
	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("page did not finish loading within %s", timeout)
		}
		slice := loadProbeInterval
		if slice > remaining {
			slice = remaining
		}

		err := page.Timeout(slice).WaitLoad()
		if err == nil {
			return nil
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		if !rendererResponds(page) {
			return fmt.Errorf("%w after %s", ErrRendererUnresponsive,
				time.Since(deadline.Add(-timeout)).Round(time.Second))
		}
	}
}

// loadProbeInterval is how long to wait for load before checking that the
// renderer is still there. Long enough that an ordinary page load finishes
// inside the first slice and never pays for a probe.
const loadProbeInterval = 3 * time.Second

// ErrRendererUnresponsive reports a page whose renderer has stopped answering.
//
// Distinct from a slow load: the target still answers browser-level calls such
// as Target.getTargetInfo, so it looks alive and reports its URL, while every
// command that has to reach the renderer — evaluating script, reading the DOM,
// waiting for load — goes unanswered indefinitely. Nothing the caller does to
// that page will work, so callers that can start again should.
var ErrRendererUnresponsive = errors.New("the page's renderer stopped responding")

// rendererResponds reports whether the page can still run script.
//
// The probe is deliberately trivial and short. A page that is merely slow to
// load still evaluates script while it loads, so an answer here means the page
// is working and simply is not finished; silence means the renderer is gone.
func rendererResponds(page *rod.Page) bool {
	_, err := proto.RuntimeEvaluate{Expression: "1"}.Call(page.Timeout(rendererProbeTimeout))
	return err == nil
}

// rendererProbeTimeout bounds the liveness probe. Generous enough that a busy
// renderer is not called dead, short enough that the answer is worth having.
const rendererProbeTimeout = 5 * time.Second

// NewPage creates a new page/tab and navigates to the URL.
func (b *Browser) NewPage(ctx context.Context, url string) error {
	// A fresh target's renderer occasionally comes up unable to answer
	// anything — see ErrRendererUnresponsive. It cannot be prevented from
	// here and it does not recover, but a second target almost always comes
	// up healthy, so the wedged one is discarded and the tab opened again.
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		err := b.openPage(ctx, url)
		if err == nil {
			return nil
		}
		if !errors.Is(err, ErrRendererUnresponsive) {
			return err
		}
		lastErr = err
	}
	return lastErr
}

// openPage is one attempt at NewPage.
func (b *Browser) openPage(ctx context.Context, url string) error {
	b.mu.RLock()
	rodBrowser := b.browser
	hudOn := b.hud != nil
	b.mu.RUnlock()

	if rodBrowser == nil {
		return fmt.Errorf("browser not launched")
	}

	// The target is created empty and navigated afterwards, rather than with
	// rod's Browser.Page, so that the target id is known before anything
	// attaches to it. Attaching is adoptTarget's job alone — see there for why
	// a target must not end up with two sessions.
	b.mu.RLock()
	windowed := b.windowed
	b.mu.RUnlock()

	// Not guarded by keepFocus: a background window takes nothing, and
	// watching for a grab that does not come would cost every new page the
	// whole watch.
	target, err := newPageTarget(rodBrowser.BrowserContextID, windowed).Call(rodBrowser)
	if err != nil {
		return fmt.Errorf("failed to create page: %w", err)
	}

	discard := func() {
		b.mu.Lock()
		if tracked, ok := b.targetIDs[target.TargetID]; ok {
			b.forgetPages([]*rod.Page{tracked})
		}
		b.mu.Unlock()
		_, _ = proto.TargetCloseTarget{TargetID: target.TargetID}.Call(rodBrowser)
	}

	page, _, err := b.adoptTarget(target.TargetID)
	if err != nil {
		// Nothing has taken ownership of the tab, so close it rather than
		// leave it open for the life of the browser with no way to reach it.
		_, _ = proto.TargetCloseTarget{TargetID: target.TargetID}.Call(rodBrowser)
		return fmt.Errorf("failed to set up the new page: %w", err)
	}

	// Install the agent HUD into new tabs if it is enabled.
	if hudOn {
		b.mu.RLock()
		hud := b.hud
		b.mu.RUnlock()
		if hud != nil {
			_ = b.attachHudSession(hud, page)
		}
	}

	b.mu.Lock()
	for i, p := range b.pages {
		if p == page {
			b.current = i
			break
		}
	}
	b.ownedPages[page] = true
	b.mu.Unlock()

	if err := page.Navigate(normalizeURL(url)); err != nil {
		discard()
		return fmt.Errorf("failed to navigate the new page: %w", err)
	}

	if err := b.waitLoad(page); err != nil {
		if errors.Is(err, ErrRendererUnresponsive) {
			// Unusable and it will not recover; leaving it in the bookkeeping
			// would leave the daemon pointing at a dead tab.
			discard()
			return err
		}
		return fmt.Errorf("failed to wait for page load: %w", err)
	}

	return nil
}

// adoptTarget returns the one page ATR drives for a target, setting it up the
// first time the target is seen.
//
// Two paths reach a new target: NewPage, which creates it, and the
// target-created worker, which hears about it. Before this existed both could
// attach — PageFromTarget hands out a fresh CDP session every time it is
// called, so the target ended up with two, each enabling the Runtime and
// Network domains and overriding the viewport. Intermittently, under tab
// churn, that left the renderer never answering Runtime.evaluate again: the
// page reported its Info happily while every evaluation against it timed out,
// including the one rod's WaitLoad is built on. The symptom was a page that
// "did not finish loading" for the full timeout and never recovered.
//
// The old code re-checked the target map after doing its setup and dropped
// the duplicate page, which tidied the bookkeeping but only after the second
// session had already been attached and its domains enabled.
//
// Returns the page and whether this call is the one that adopted it.
func (b *Browser) adoptTarget(id proto.TargetTargetID) (*rod.Page, bool, error) {
	b.adoptMu.Lock()
	defer b.adoptMu.Unlock()

	b.mu.RLock()
	existing, known := b.targetIDs[id]
	rodBrowser := b.browser
	headless := b.config.Headless
	viewport := b.config.Viewport
	b.mu.RUnlock()

	if known {
		return existing, false, nil
	}
	if rodBrowser == nil {
		return nil, false, fmt.Errorf("browser not launched")
	}

	page, err := rodBrowser.PageFromTarget(id)
	if err != nil {
		return nil, false, err
	}

	// The CDP setup runs without b.mu held, deliberately: those calls block
	// on Chrome, which can be slow to answer or not answer at all when a
	// renderer is wedged, and the lock only guards the bookkeeping.
	b.setupEventListeners(page)

	touch := false
	if headless {
		// No physical window, so the viewport has to be stated.
		if viewport.Width > 0 && viewport.Height > 0 {
			touch, _ = emulateDevice(page, viewport.Width, viewport.Height, 0)
		}
	} else {
		// Clear any stale override so the page uses the real window size.
		b.clearViewportOverride(page)
	}

	b.applyUserAgent(page)

	b.mu.Lock()
	b.pages = append(b.pages, page)
	b.targetIDs[id] = page
	if touch {
		b.touchTargets[id] = true
	}
	if b.current < 0 {
		b.current = len(b.pages) - 1
	}
	b.mu.Unlock()

	return page, true, nil
}

func (b *Browser) setupEventListeners(page *rod.Page) {
	// An uncaught exception never goes through the console API, so without
	// this a page whose script throws reads as a clean console.
	//
	// Only the page's own exceptions count. ATR runs script of its own in
	// isolated worlds (the HUD's among them), and one of those throwing is
	// not the page's fault; it would fail a test's "No console errors". The
	// worlds are told apart by the contexts Chrome reports: a context whose
	// auxData says it is not the default one is an isolated world. All four
	// callbacks run on one subscription, in order, so the set needs no lock.
	//
	// This subscribes first so that, on a fresh session, its Runtime.enable
	// is the one Chrome answers by reporting every existing context.
	isolated := map[proto.RuntimeExecutionContextID]bool{}
	go page.EachEvent(
		func(e *proto.RuntimeExecutionContextCreated) {
			if isDefault, ok := e.Context.AuxData["isDefault"]; ok && !isDefault.Bool() {
				isolated[e.Context.ID] = true
			}
		},
		func(e *proto.RuntimeExecutionContextDestroyed) {
			delete(isolated, e.ExecutionContextID)
		},
		func(*proto.RuntimeExecutionContextsCleared) {
			clear(isolated)
		},
		func(e *proto.RuntimeExceptionThrown) {
			if d := e.ExceptionDetails; d != nil && isolated[d.ExecutionContextID] {
				return
			}
			msg := exceptionMessage(e.ExceptionDetails)

			b.consoleMu.Lock()
			defer b.consoleMu.Unlock()
			b.consoleMessages = append(b.consoleMessages, msg)
		},
	)()

	// Listen for console messages
	go page.EachEvent(func(e *proto.RuntimeConsoleAPICalled) {
		b.consoleMu.Lock()
		defer b.consoleMu.Unlock()

		level := "log"
		switch e.Type {
		case proto.RuntimeConsoleAPICalledTypeWarning:
			level = "warning"
		case proto.RuntimeConsoleAPICalledTypeError:
			level = "error"
		case proto.RuntimeConsoleAPICalledTypeInfo:
			level = "info"
		case proto.RuntimeConsoleAPICalledTypeDebug:
			level = "debug"
		}

		text := ""
		for _, arg := range e.Args {
			text += fmt.Sprintf("%v ", arg.Value.Val())
		}

		b.consoleMessages = append(b.consoleMessages, ConsoleMessage{
			Level:     level,
			Text:      text,
			Timestamp: time.Now(),
		})
	})()

	// Listen for network requests
	go page.EachEvent(func(e *proto.NetworkRequestWillBeSent) {
		b.networkMu.Lock()
		defer b.networkMu.Unlock()

		b.networkRequests = append(b.networkRequests, NetworkRequest{
			ID:           string(e.RequestID),
			URL:          e.Request.URL,
			Method:       e.Request.Method,
			ResourceType: string(e.Type),
			StartTime:    time.Now(),
		})
	})()

	// Listen for network responses
	go page.EachEvent(func(e *proto.NetworkResponseReceived) {
		b.networkMu.Lock()
		defer b.networkMu.Unlock()

		for i := range b.networkRequests {
			if b.networkRequests[i].ID == string(e.RequestID) {
				b.networkRequests[i].Status = e.Response.Status
				b.networkRequests[i].StatusText = e.Response.StatusText
				b.networkRequests[i].Duration = time.Since(b.networkRequests[i].StartTime)
				break
			}
		}
	})()

	// Listen for network failures
	go page.EachEvent(func(e *proto.NetworkLoadingFailed) {
		b.networkMu.Lock()
		defer b.networkMu.Unlock()

		for i := range b.networkRequests {
			if b.networkRequests[i].ID == string(e.RequestID) {
				b.networkRequests[i].Failed = true
				b.networkRequests[i].ErrorText = e.ErrorText
				break
			}
		}
	})()
}

// CurrentPage returns the currently selected page.
//
// Every call on a page starts here, so this is also where a hold on the
// page's focus is put off lapsing. See holdFocus.
func (b *Browser) CurrentPage() (*rod.Page, error) {
	page, err := b.selectedPage()
	if err != nil {
		return nil, err
	}
	b.touchPage(page)
	return page, nil
}

// selectedPage is the currently selected page, without counting as a call on
// it.
func (b *Browser) selectedPage() (*rod.Page, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	if b.current < 0 || b.current >= len(b.pages) {
		return nil, fmt.Errorf("no page selected")
	}
	return b.pages[b.current], nil
}

// Glance returns the current page's URL and title without counting as a call
// on the page. It is for health checks: one polled from outside would
// otherwise keep a page's focus held for as long as it kept polling. See
// holdFocus.
func (b *Browser) Glance() (url, title string) {
	page, err := b.selectedPage()
	if err != nil {
		return "", ""
	}
	info, err := page.Info()
	if err != nil {
		return "", ""
	}
	return info.URL, info.Title
}

// ListPages returns information about all open pages.
//
// The Info() probes run without b.mu held, for the reason NewPage documents:
// each one is a CDP round trip that Chrome can be slow to answer, or never
// answer at all when the renderer is wedged, and holding the browser lock
// across them freezes every other caller and the target-event worker with
// them. The lock is taken twice and briefly: once to copy the slice, once to
// commit what the probes found.
func (b *Browser) ListPages() []PageInfo {
	b.mu.RLock()
	pages := make([]*rod.Page, len(b.pages))
	copy(pages, b.pages)
	b.mu.RUnlock()

	// A page can die without us hearing about it: the tab is closed from
	// inside the browser, the renderer crashes, or a persisted profile is
	// reopened and the old targets are gone. Asking such a page for its Info
	// fails, and the Must form of that call panics — which, on the daemon,
	// takes the whole server down and surfaces to the client as an
	// unexplained EOF.
	//
	// A page that fails for any other reason is not proven dead. It keeps its
	// place in the bookkeeping and is merely absent from this listing, so a
	// timeout or a dropped message cannot strand a tab that is still open --
	// unreachable ever after, and no longer closed by Close().
	live := make(map[*rod.Page]*proto.TargetTargetInfo, len(pages))
	var gone []*rod.Page
	for _, page := range pages {
		info, err := page.Info()
		switch {
		case err == nil:
			live[page] = info
		case targetGone(err):
			gone = append(gone, page)
		}
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	b.forgetPages(gone)

	// Index is the page's real position in b.pages, not its position in this
	// slice, so every index reported here is one SelectPage and ClosePage can
	// still be given. A page that was opened while the probes were running has
	// no info to report and is left for the next call, which is the only way
	// this listing can have a gap in it.
	infos := make([]PageInfo, 0, len(b.pages))
	for i, page := range b.pages {
		info, ok := live[page]
		if !ok {
			continue
		}
		infos = append(infos, PageInfo{
			Index:    i,
			TargetID: string(info.TargetID),
			URL:      info.URL,
			Title:    info.Title,
			Current:  i == b.current,
		})
	}
	return infos
}

// forgetPages drops pages that are known to be gone, exactly as
// handleTargetDestroyed does for the ones the browser tells us about. Callers
// must hold b.mu.
//
// The selected tab moving is the reason this is a step of its own rather than
// something ListPages does in passing: a caller that asked for a listing has
// no reason to expect the daemon's idea of the current tab to change under it.
func (b *Browser) forgetPages(gone []*rod.Page) {
	for _, dead := range gone {
		for i, page := range b.pages {
			if page != dead {
				continue
			}
			b.pages = append(b.pages[:i], b.pages[i+1:]...)
			delete(b.targetIDs, proto.TargetTargetID(dead.TargetID))
			delete(b.touchTargets, proto.TargetTargetID(dead.TargetID))
			delete(b.ownedPages, dead)
			switch {
			case b.current == i:
				// The selected tab is the one that died. Fall back to another
				// rather than leaving the browser with nothing selected,
				// which would turn every later command into "no page
				// selected" until the user happened to run select-page.
				b.current = 0
			case b.current > i:
				b.current--
			}
			break
		}
	}
	if b.current >= len(b.pages) {
		b.current = len(b.pages) - 1
	}
}

// targetGone reports whether an error from a page means the tab itself is
// gone, rather than a browser that is merely slow or briefly unreachable.
//
// Only the first kind justifies forgetting a page. Chrome answers a request
// for a target it no longer has with a CDP error saying so, and that is the
// signal; a timeout, a dropped websocket or a renderer that has not replied
// yet says nothing about whether the tab is still open.
func targetGone(err error) bool {
	var cdpErr *cdp.Error
	if !errors.As(err, &cdpErr) {
		return false
	}
	for _, phrase := range []string{
		"No target with given id",
		"Session with given id not found",
		"Target closed",
	} {
		if strings.Contains(cdpErr.Message, phrase) {
			return true
		}
	}
	return false
}

// PageInfo contains information about a page.
//
// Index is a position, and positions move: closing a tab renumbers the ones
// after it. TargetID does not, so anything that has to name the same tab twice
// — across a test run, across a REST call — should hold on to that instead.
type PageInfo struct {
	Index    int    `json:"index"`
	TargetID string `json:"target_id"`
	URL      string `json:"url"`
	Title    string `json:"title"`
	Current  bool   `json:"current"`
}

// SelectPage switches to the page at the given index.
func (b *Browser) SelectPage(index int) error {
	// Activate is a CDP call, so the lock is released before making it: the
	// lock guards the bookkeeping, and holding it across a call Chrome may be
	// slow to answer freezes every other caller and the target-event worker
	// with them.
	b.mu.Lock()
	if index < 0 || index >= len(b.pages) {
		b.mu.Unlock()
		return fmt.Errorf("invalid page index: %d (have %d pages)", index, len(b.pages))
	}
	b.current = index
	page := b.pages[index]
	windowed := b.windowed
	rodBrowser := b.browser
	b.mu.Unlock()

	// Without windows nothing can be taken from anybody, and activating is
	// what makes the page the one that renders.
	if !windowed {
		_, err := page.Activate()
		return err
	}

	// On a desktop, activating a tab activates its window too: Chrome has no
	// way to do one without the other, and it takes the focus from whatever
	// the user is working in. A page that is already the visible tab of its
	// window does not need it — and every page ATR opens is, in a window of
	// its own — so only a tab hidden behind another is activated, and the
	// focus is given back afterwards.
	//
	// Asking costs a round trip to the page, and a page whose main thread is
	// held — an alert() open on it — cannot answer: then it is activated
	// after pageVisibilityTimeout, as every page used to be.
	//
	// A page whose focus is being held cannot be asked at all. Chrome's focus
	// emulation counts as somebody capturing the page, and a captured page is
	// visible to itself even as a hidden tab. So the browser is asked
	// instead, which never waits on the page: a held page alone in its window
	// is the tab it shows — and, held, renders even if the window is
	// minimised — and one sharing its window is activated.
	if b.focusHeld(page) {
		if aloneInWindow(rodBrowser, page.TargetID) {
			return nil
		}
	} else if !needsActivation(pageVisibility(page)) {
		return nil
	}
	return b.keepFocus(page, func() error {
		_, err := page.Activate()
		return err
	})
}

// aloneInWindow reports whether target is the only page in its window, by
// asking the browser rather than the page. False when it cannot be told.
func aloneInWindow(browser *rod.Browser, target proto.TargetTargetID) bool {
	if browser == nil {
		return false
	}
	browser = browser.Timeout(pageVisibilityTimeout)
	defer browser.CancelTimeout()

	own, err := proto.BrowserGetWindowForTarget{TargetID: target}.Call(browser)
	if err != nil {
		return false
	}
	targets, err := proto.TargetGetTargets{}.Call(browser)
	if err != nil {
		return false
	}
	for _, info := range targets.TargetInfos {
		if info.Type != proto.TargetTargetInfoTypePage || info.TargetID == target {
			continue
		}
		other, err := proto.BrowserGetWindowForTarget{TargetID: info.TargetID}.Call(browser)
		if err != nil {
			// Gone since it was listed, or not in a window at all.
			continue
		}
		if other.WindowID == own.WindowID {
			return false
		}
	}
	return true
}

// pageVisibilityTimeout bounds asking a page whether it is shown.
const pageVisibilityTimeout = 2 * time.Second

// pageVisibility is the page's document.visibilityState, or "" when it cannot
// be told.
func pageVisibility(page *rod.Page) string {
	res, err := page.Timeout(pageVisibilityTimeout).Eval(`() => document.visibilityState`)
	if err != nil {
		return ""
	}
	return res.Value.Str()
}

// needsActivation reports whether a page with this visibility has to be
// activated to become the one shown. Only a page known to be visible is left
// alone: one that could not answer is activated, as every page used to be.
func needsActivation(visibility string) bool {
	return visibility != "visible"
}

// newPageTarget is the request that opens a page.
//
// On a desktop, in a window of its own, opened behind whatever the user is
// working in. A foreground tab — what Target.createTarget makes by default —
// activates the browser's window and takes the focus; a background tab does
// not, but it does not render either, so a screenshot of it never returns. A
// background window is both: it takes nothing from the user, and its page is
// the visible tab of its window, so it renders, and selecting it later needs
// no activation.
func newPageTarget(contextID proto.BrowserBrowserContextID, windowed bool) proto.TargetCreateTarget {
	return proto.TargetCreateTarget{
		URL:              "about:blank",
		BrowserContextID: contextID,
		NewWindow:        windowed,
		Background:       windowed,
	}
}

// keepFocus runs fn, a call on page that may make the browser take the focus
// from the user's window, and gives it back if it does. See focus.go.
func (b *Browser) keepFocus(page *rod.Page, fn func() error) error {
	b.mu.RLock()
	k := b.focus
	b.mu.RUnlock()
	return k.around(func() { b.holdFocus(page) }, fn)
}

// focusHoldTime is how long a page's focus is held after ATR last used the
// page.
//
// Long enough to span the gap between one step and the next when an agent is
// thinking between them, which can be most of a minute; short enough that a
// page ATR has finished with goes back to knowing it is not being looked at.
const focusHoldTime = 2 * time.Minute

// focusHoldCallTimeout bounds the wait for each call that puts a hold into
// effect or takes it out. Chrome passes them to the page, and a page whose
// main thread is busy — rendering what a click changed, a confirm() waiting
// for an answer, a wedged renderer — answers late or never. The hold is made
// just before the focus is given back, so the user's window waits as long as
// this. Not waiting longer loses nothing: the call has been sent, and Chrome
// delivers it, in order, once the page can take it.
const focusHoldCallTimeout = 250 * time.Millisecond

// focusHold is one page's held focus.
type focusHold struct {
	// until is when the hold lapses, unless ATR uses the page before then.
	until time.Time
	// inUse counts calls on the page still running — a wait can outlast the
	// hold, and must not have the page blur under it.
	inUse int
	page  *rod.Page
	timer *time.Timer
}

// holdFocus keeps page behaving as focused until ATR has left it alone for
// focusHoldTime.
//
// The browser has just taken the focus for page and is about to be made to
// give it back. To the page that is the user switching away: its focused
// element blurs and a menu open on it closes, which would never happen
// headless or with the focus left where Chrome put it — so the step after a
// click would find a different page from the one the click left. Chrome's
// focus emulation keeps the page focused whatever the desktop does.
//
// Held for a while rather than for good. A page that is always focused tells
// the application someone is reading it — a chat marks its messages read, a
// presence indicator stays green — and the user's own pages in a long-lived
// daemon are not something ATR should be reading on their behalf. So the hold
// lapses once ATR has left the page alone for focusHoldTime — every call on
// the page puts that off; see usePage — and the page learns, as it would
// have, that nobody is looking.
func (b *Browser) holdFocus(page *rod.Page) {
	if page == nil {
		return
	}
	target := page.TargetID

	b.focusHoldMu.Lock()
	if b.focusHolds == nil {
		b.focusHolds = make(map[proto.TargetTargetID]*focusHold)
	}
	holdFor := b.focusHoldDurationLocked()
	if h, held := b.focusHolds[target]; held {
		h.until = time.Now().Add(holdFor)
	} else {
		h := &focusHold{until: time.Now().Add(holdFor), page: page}
		// The lock is held until h.timer is set, so the timer cannot fire
		// and find it unset.
		h.timer = time.AfterFunc(holdFor, func() { b.lapseFocusHold(h) })
		b.focusHolds[target] = h
	}
	b.focusHoldMu.Unlock()

	// Applied even when already held: the call that first put it into effect
	// may have found the page unable to answer.
	b.applyFocusHold(page)
}

// lapseFocusHold ends h if ATR has left its page alone for long enough;
// otherwise it looks again when it next could be.
func (b *Browser) lapseFocusHold(h *focusHold) {
	target := h.page.TargetID

	b.focusHoldMu.Lock()
	if b.focusHolds[target] != h {
		// Released already, by Close.
		b.focusHoldMu.Unlock()
		return
	}
	if h.inUse > 0 {
		h.timer.Reset(b.focusHoldDurationLocked())
		b.focusHoldMu.Unlock()
		return
	}
	if wait := time.Until(h.until); wait > 0 {
		h.timer.Reset(wait)
		b.focusHoldMu.Unlock()
		return
	}
	delete(b.focusHolds, target)
	b.focusHoldMu.Unlock()

	// The page may have closed meanwhile; then there is nothing to release.
	b.applyFocusHold(h.page)
}

// applyFocusHold puts into effect whether page's focus is held now.
//
// A hold and a lapse each decide under focusHoldMu but make their call after
// letting go of it, so a lapse deciding to release and a new hold deciding to
// hold could otherwise reach Chrome in either order — and the page be left
// unheld while recorded as held. One call at a time, each reading the
// decision once it has its turn, means the last call Chrome sees carries the
// latest decision.
func (b *Browser) applyFocusHold(page *rod.Page) {
	b.focusEmulationMu.Lock()
	defer b.focusEmulationMu.Unlock()

	b.focusHoldMu.Lock()
	_, held := b.focusHolds[page.TargetID]
	b.focusHoldMu.Unlock()

	p := page.Timeout(focusHoldCallTimeout)
	defer p.CancelTimeout()
	_ = proto.EmulationSetFocusEmulationEnabled{Enabled: held}.Call(p)
}

// usePage records that ATR is using page: a hold on it lapses no sooner than
// focusHoldTime after the call this begins, and not while it runs. The
// returned function ends the call.
func (b *Browser) usePage(page *rod.Page) (done func()) {
	b.focusHoldMu.Lock()
	defer b.focusHoldMu.Unlock()

	h := b.focusHolds[page.TargetID]
	if h == nil {
		return func() {}
	}
	h.until = time.Now().Add(b.focusHoldDurationLocked())
	h.inUse++
	return func() {
		b.focusHoldMu.Lock()
		defer b.focusHoldMu.Unlock()
		h.inUse--
		h.until = time.Now().Add(b.focusHoldDurationLocked())
	}
}

// touchPage records a call on page that has already finished, or will very
// soon: a hold on it lapses no sooner than focusHoldTime from now.
func (b *Browser) touchPage(page *rod.Page) {
	b.usePage(page)()
}

// focusHeld reports whether page's focus is being held.
func (b *Browser) focusHeld(page *rod.Page) bool {
	b.focusHoldMu.Lock()
	defer b.focusHoldMu.Unlock()
	_, held := b.focusHolds[page.TargetID]
	return held
}

// focusHoldDurationLocked is how long a hold lasts. Called with focusHoldMu
// held.
func (b *Browser) focusHoldDurationLocked() time.Duration {
	if b.focusHoldFor > 0 {
		return b.focusHoldFor
	}
	return focusHoldTime
}

// releaseFocusHolds stops every pending hold release. The browser is closing,
// and its pages with it.
func (b *Browser) releaseFocusHolds() {
	b.focusHoldMu.Lock()
	defer b.focusHoldMu.Unlock()
	for target, h := range b.focusHolds {
		h.timer.Stop()
		delete(b.focusHolds, target)
	}
}

// ClosePage closes the page at the given index.
func (b *Browser) ClosePage(index int) error {
	// As in SelectPage, the lock is dropped before the CDP call. Close waits
	// for Chrome to tear the target down, and the target-destroyed worker
	// needs the lock to record that it did.
	b.mu.Lock()
	if index < 0 || index >= len(b.pages) {
		b.mu.Unlock()
		return fmt.Errorf("invalid page index: %d", index)
	}
	if len(b.pages) == 1 {
		b.mu.Unlock()
		return fmt.Errorf("cannot close the last page")
	}
	page := b.pages[index]
	b.mu.Unlock()

	if err := page.Close(); err != nil {
		return fmt.Errorf("failed to close page: %w", err)
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	// By identity, not by index: the worker may have applied the destroyed
	// event while the close was in flight, which renumbers what follows.
	for i, p := range b.pages {
		if p != page {
			continue
		}
		b.pages = append(b.pages[:i], b.pages[i+1:]...)
		delete(b.targetIDs, page.TargetID)
		delete(b.touchTargets, page.TargetID)
		delete(b.ownedPages, page)
		break
	}
	if b.current >= len(b.pages) {
		b.current = len(b.pages) - 1
	}

	return nil
}

// HasPage returns true if the browser has at least one page/tab.
func (b *Browser) HasPage() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.pages) > 0
}

// normalizeURL supplies a scheme when the caller left one out.
//
// Chrome rejects "example.com" outright with "Cannot navigate to invalid
// URL", which is a poor answer to something every address bar accepts. A
// scheme is only ever added when there is none: anything already carrying one
// — including about:, file:, data: and chrome: — passes through untouched.
//
// Loopback hosts get http rather than https. A dev server on localhost:3000
// is overwhelmingly plain HTTP, and defaulting it to https produces a TLS
// error that reads as if the server itself were broken.
func normalizeURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return raw
	}
	if strings.Contains(trimmed, "://") {
		return trimmed
	}
	// A scheme-like prefix carrying no "//" — about:blank, data:text/html,...
	// The digits check keeps "localhost:3000" a host:port rather than a scheme.
	if i := strings.Index(trimmed, ":"); i > 0 {
		head := trimmed[:i]
		if !strings.ContainsAny(head, "./") && !startsWithPort(trimmed[i+1:]) {
			return trimmed
		}
	}

	host := trimmed
	if i := strings.IndexAny(host, "/:"); i >= 0 {
		host = host[:i]
	}
	switch strings.ToLower(host) {
	case "localhost", "127.0.0.1", "0.0.0.0", "[::1]":
		return "http://" + trimmed
	}

	// A path is not a host, and giving one a scheme turns a local file into a
	// request to a stranger: "login.html" would have fetched https://login.html,
	// a name anyone may register, and "/tmp/x.html" the nonsense
	// "https:///tmp/x.html". Chrome refusing a bare path says something true;
	// both of those say something false and one of them leaves the machine.
	if looksLikePath(trimmed, host) {
		return trimmed
	}

	return "https://" + trimmed
}

// looksLikePath reports whether the input is a filesystem path rather than a
// host name. host is the first segment, already split off by the caller.
//
// Anchored paths are unambiguous. A first segment with no dot in it cannot be
// a public host, and one ending in .html or .htm is a file — neither is a
// delegated top-level domain, so this is exact rather than a guess. It stops
// there deliberately: .zip, .mov, .app and .dev all are real domains, and a
// longer list of "obviously not a TLD" suffixes would start being wrong.
func looksLikePath(trimmed, host string) bool {
	switch {
	case strings.HasPrefix(trimmed, "/"),
		strings.HasPrefix(trimmed, "./"),
		strings.HasPrefix(trimmed, "../"),
		trimmed == "." || trimmed == "..":
		return true
	}
	if !strings.Contains(host, ".") {
		// A port makes it a host after all: "buildbox:8080" is a machine on
		// the network, while "buildbox" on its own is far more likely to name
		// a file in the tree.
		rest := trimmed[len(host):]
		return !strings.HasPrefix(rest, ":") || !startsWithPort(rest[1:])
	}
	switch strings.ToLower(host[strings.LastIndex(host, ".")+1:]) {
	case "html", "htm":
		return true
	}
	return false
}

// startsWithPort reports whether s begins with a bare port number.
func startsWithPort(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r >= '0' && r <= '9' {
			continue
		}
		return r == '/' || r == '?' || r == '#'
	}
	return true
}

// Navigate navigates the current page to the given URL.
func (b *Browser) Navigate(ctx context.Context, url string) error {
	page, err := b.CurrentPage()
	if err != nil {
		return err
	}

	if err := page.Navigate(normalizeURL(url)); err != nil {
		return fmt.Errorf("navigation failed: %w", err)
	}

	return b.waitLoad(page)
}

// GoBack navigates back in history.
func (b *Browser) GoBack() error {
	page, err := b.CurrentPage()
	if err != nil {
		return err
	}
	return page.NavigateBack()
}

// GoForward navigates forward in history.
func (b *Browser) GoForward() error {
	page, err := b.CurrentPage()
	if err != nil {
		return err
	}
	return page.NavigateForward()
}

// Reload reloads the current page.
func (b *Browser) Reload() error {
	page, err := b.CurrentPage()
	if err != nil {
		return err
	}
	return page.Reload()
}

// CurrentURL returns the current page URL.
func (b *Browser) CurrentURL() string {
	page, err := b.CurrentPage()
	if err != nil {
		return ""
	}
	info, err := page.Info()
	if err != nil {
		return ""
	}
	return info.URL
}

// PageTitle returns the current page title.
func (b *Browser) PageTitle() string {
	page, err := b.CurrentPage()
	if err != nil {
		return ""
	}
	info, err := page.Info()
	if err != nil {
		return ""
	}
	return info.Title
}

// Screenshot captures a screenshot of the current page.
func (b *Browser) Screenshot(fullPage bool) ([]byte, error) {
	page, err := b.CurrentPage()
	if err != nil {
		return nil, err
	}

	defer b.hideHud(page)()

	if fullPage {
		return page.Screenshot(true, nil)
	}
	return page.Screenshot(false, nil)
}

// HTML returns the current page HTML.
func (b *Browser) HTML() (string, error) {
	page, err := b.CurrentPage()
	if err != nil {
		return "", err
	}
	return page.HTML()
}

// GetConsoleMessages returns captured console messages.
func (b *Browser) GetConsoleMessages(limit int) []ConsoleMessage {
	b.consoleMu.Lock()
	defer b.consoleMu.Unlock()

	if limit <= 0 || limit > len(b.consoleMessages) {
		limit = len(b.consoleMessages)
	}

	// Return most recent messages
	start := len(b.consoleMessages) - limit
	if start < 0 {
		start = 0
	}

	result := make([]ConsoleMessage, limit)
	copy(result, b.consoleMessages[start:])
	return result
}

// GetNetworkRequests returns captured network requests.
func (b *Browser) GetNetworkRequests(limit int) []NetworkRequest {
	b.networkMu.Lock()
	defer b.networkMu.Unlock()

	if limit <= 0 || limit > len(b.networkRequests) {
		limit = len(b.networkRequests)
	}

	// Return most recent requests
	start := len(b.networkRequests) - limit
	if start < 0 {
		start = 0
	}

	result := make([]NetworkRequest, limit)
	copy(result, b.networkRequests[start:])
	return result
}

// GetFailedRequests returns network requests that failed.
func (b *Browser) GetFailedRequests() []NetworkRequest {
	b.networkMu.Lock()
	defer b.networkMu.Unlock()

	var failed []NetworkRequest
	for _, req := range b.networkRequests {
		if req.Failed || req.Status >= 400 {
			failed = append(failed, req)
		}
	}
	return failed
}

// ClearEvents clears captured console messages and network requests.
func (b *Browser) ClearEvents() {
	b.consoleMu.Lock()
	b.consoleMessages = make([]ConsoleMessage, 0)
	b.consoleMu.Unlock()

	b.networkMu.Lock()
	b.networkRequests = make([]NetworkRequest, 0)
	b.networkMu.Unlock()
}

// SetViewport sets the viewport dimensions.
// ViewportSize represents the browser viewport dimensions.
type ViewportSize struct {
	Width             int     `json:"width"`
	Height            int     `json:"height"`
	DeviceScaleFactor float64 `json:"deviceScaleFactor"`
	// Touch is whether the page sees a touch screen.
	Touch bool `json:"touch"`
}

// GetViewport returns the current viewport dimensions.
func (b *Browser) GetViewport() (*ViewportSize, error) {
	page, err := b.CurrentPage()
	if err != nil {
		return nil, err
	}

	result, err := page.Eval(`() => ({
		width: window.innerWidth,
		height: window.innerHeight,
		deviceScaleFactor: window.devicePixelRatio,
		touch: navigator.maxTouchPoints > 0
	})`)
	if err != nil {
		return nil, fmt.Errorf("failed to get viewport: %w", err)
	}

	raw := result.Value.Map()
	return &ViewportSize{
		Width:             int(raw["width"].Num()),
		Height:            int(raw["height"].Num()),
		DeviceScaleFactor: raw["deviceScaleFactor"].Num(),
		Touch:             raw["touch"].Bool(),
	}, nil
}

// SetViewport resizes the browser viewport and returns previous and new sizes.
func (b *Browser) SetViewport(width, height int, dpr ...float64) (*ViewportSize, *ViewportSize, error) {
	if width < 320 || width > 3840 {
		return nil, nil, fmt.Errorf("width must be between 320 and 3840, got %d", width)
	}
	if height < 480 || height > 2160 {
		return nil, nil, fmt.Errorf("height must be between 480 and 2160, got %d", height)
	}

	scaleFactor := 1.0
	if len(dpr) > 0 && dpr[0] > 0 {
		scaleFactor = dpr[0]
	}

	page, err := b.CurrentPage()
	if err != nil {
		return nil, nil, err
	}

	prev, _ := b.GetViewport()
	if prev == nil {
		prev = &ViewportSize{}
	}

	mobile, err := emulateDevice(page, width, height, scaleFactor)
	if err != nil {
		return nil, nil, err
	}
	b.mu.Lock()
	if mobile {
		b.touchTargets[page.TargetID] = true
	} else {
		delete(b.touchTargets, page.TargetID)
	}
	b.mu.Unlock()

	current := &ViewportSize{
		Width:             width,
		Height:            height,
		DeviceScaleFactor: scaleFactor,
		Touch:             mobile,
	}

	return prev, current, nil
}

// phoneWidth is the viewport width below which a page is a phone.
const phoneWidth = 768

// emulateDevice gives page a width x height viewport and reports whether that
// makes it a phone. A phone-sized viewport is a phone: mobile metrics and a
// touch screen, so pages take their touch paths (pointer: coarse, touch
// events) and Click taps. A wider viewport turns both off again. A
// scaleFactor of 0 leaves the device's own.
//
// The caller records the answer in touchTargets; this makes CDP calls, so it
// must not run under b.mu.
func emulateDevice(page *rod.Page, width, height int, scaleFactor float64) (bool, error) {
	mobile := width < phoneWidth
	err := page.SetViewport(&proto.EmulationSetDeviceMetricsOverride{
		Width:             width,
		Height:            height,
		DeviceScaleFactor: scaleFactor,
		Mobile:            mobile,
	})
	if err != nil {
		return false, fmt.Errorf("failed to set viewport: %w", err)
	}
	touch := proto.EmulationSetTouchEmulationEnabled{Enabled: mobile}
	if mobile {
		maxPoints := 5
		touch.MaxTouchPoints = &maxPoints
	}
	if err := touch.Call(page); err != nil {
		return false, fmt.Errorf("failed to set touch emulation: %w", err)
	}
	return mobile, nil
}

// Evaluate executes JavaScript in the current page.
// Scripts are auto-wrapped so bare expressions (e.g. "document.title") work
// like a browser dev console without needing an explicit function wrapper.
func (b *Browser) Evaluate(script string) (interface{}, error) {
	page, err := b.CurrentPage()
	if err != nil {
		return nil, err
	}

	js := wrapJSExpression(script)
	result, err := page.Eval(js)
	if err != nil {
		// A SyntaxError means the wrapping was wrong, not the script: nothing
		// ran, so trying the other shape is free of side effects. Anything
		// else is the script's own failure and must not be run twice.
		if isSyntaxError(err) {
			if alt := alternateWrapping(script, js); alt != "" {
				if retry, altErr := page.Eval(alt); altErr == nil {
					return retry.Value.Val(), nil
				}
			}
		}
		return nil, fmt.Errorf("script evaluation failed: %w", err)
	}

	return result.Value.Val(), nil
}

// wrapJSExpression turns a caller's script into something rod can evaluate.
//
// rod wraps whatever it is handed as `function() { return (%s).apply(this,
// arguments) }`, so the string given to it must be an *expression that
// evaluates to a function*. Three shapes have to be told apart, and a prefix
// test cannot do it:
//
//   - a function expression is already what rod wants, and is passed through;
//   - any other expression is wrapped as `() => (expr)`;
//   - a statement body is wrapped as `() => { body }`.
//
// The old heuristic passed an IIFE straight through, so rod called .apply on
// whatever the IIFE returned — "(intermediate value)...apply is not a
// function". It also passed through anything containing the substring
// "return ", so a statement body reached rod as a statement, and a bare
// expression that merely mentioned the word did too.
//
// goja parses the script instead. Note the two different probes: a top-level
// `return` is a syntax error in a program, so a statement body has to be
// parsed inside a function or the very case this fixes would look unparseable.
func wrapJSExpression(script string) string {
	s := strings.TrimSpace(script)
	if s == "" {
		return script
	}

	if expr, ok := parseAsExpression(s); ok {
		switch expr.(type) {
		case *ast.FunctionLiteral, *ast.ArrowFunctionLiteral:
			// Already what rod wants; wrapping it would return the function
			// rather than call it.
			return script
		}
		return "() => (" + s + ")"
	}

	if body, ok := parseAsBody(s); ok {
		return "() => {" + withImplicitReturn(s, body) + "\n}"
	}

	// Something goja will not parse but Chrome might. Fall back to the old
	// behaviour so no input is worse off than before.
	return legacyWrapJSExpression(script)
}

// isSyntaxError reports whether the page rejected the script as unparseable,
// which means nothing was executed.
func isSyntaxError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "SyntaxError")
}

// alternateWrapping returns the other shape to try after a SyntaxError, or ""
// when there is nothing else to try. Chrome accepts syntax goja does not, so
// this covers the case where the classifier guessed from a failed parse.
func alternateWrapping(script, tried string) string {
	s := strings.TrimSpace(script)
	if s == "" {
		return ""
	}
	body := "() => {" + s + "\n}"
	if tried != body {
		return body
	}
	expr := "() => (" + s + ")"
	if tried != expr {
		return expr
	}
	return ""
}

// evalBodyPrefix is the wrapper parseAsBody parses inside. Its length converts
// a node's index in the wrapped source back to an offset in the caller's
// script, so it must stay in step with the string built below.
const evalBodyPrefix = "(function(){"

// parseAsExpression reports whether s is a single expression, and returns it.
//
// The parentheses are what make the test meaningful: an anonymous
// `function(){}` is a syntax error at statement position, so parsing s bare
// would reject the commonest pass-through case.
func parseAsExpression(s string) (ast.Expression, bool) {
	prog, err := parser.ParseFile(nil, "", "("+strings.TrimSuffix(s, ";")+")", 0)
	if err != nil || len(prog.Body) != 1 {
		return nil, false
	}
	stmt, ok := prog.Body[0].(*ast.ExpressionStatement)
	if !ok {
		return nil, false
	}
	return stmt.Expression, true
}

// parseAsBody reports whether s parses as the body of a function, returning
// its top-level statements.
func parseAsBody(s string) ([]ast.Statement, bool) {
	prog, err := parser.ParseFile(nil, "", evalBodyPrefix+s+"\n})", 0)
	if err != nil || len(prog.Body) != 1 {
		return nil, false
	}
	stmt, ok := prog.Body[0].(*ast.ExpressionStatement)
	if !ok {
		return nil, false
	}
	fn, ok := stmt.Expression.(*ast.FunctionLiteral)
	if !ok || fn.Body == nil {
		return nil, false
	}
	return fn.Body.List, true
}

// withImplicitReturn gives a body the dev-console behaviour the tool schema
// already promises: a trailing expression is its value.
//
// Without this, `const n = rows.length; n` would evaluate to undefined, and a
// later assertion would fail as KindAssertion — reported as the application
// misbehaving, with no repair offered. A script defect would be laundered into
// a false accusation against the app, which is worse than today's syntax
// error.
func withImplicitReturn(s string, body []ast.Statement) string {
	if len(body) == 0 || containsReturn(body) {
		return s
	}
	last, ok := body[len(body)-1].(*ast.ExpressionStatement)
	if !ok {
		return s
	}

	// Indices are 1-based into the wrapped source; convert back to offsets in s.
	start := int(last.Expression.Idx0()) - 1 - len(evalBodyPrefix)
	end := int(last.Expression.Idx1()) - 1 - len(evalBodyPrefix)
	if start < 0 || end > len(s) || start >= end {
		return s
	}
	return s[:start] + "return (" + s[start:end] + ")" + s[end:]
}

// containsReturn reports whether any top-level statement is a return. Nested
// returns belong to inner functions and say nothing about this body's value.
func containsReturn(body []ast.Statement) bool {
	for _, stmt := range body {
		if _, ok := stmt.(*ast.ReturnStatement); ok {
			return true
		}
	}
	return false
}

// legacyWrapJSExpression is the prefix heuristic wrapJSExpression used before
// it could parse. Kept as the fallback for input goja rejects and Chrome may
// not, so such a script is no worse off than it was.
func legacyWrapJSExpression(script string) string {
	s := strings.TrimSpace(script)

	if strings.HasPrefix(s, "function") || strings.HasPrefix(s, "()") ||
		strings.HasPrefix(s, "(function") || strings.HasPrefix(s, "async") {
		return script
	}
	if strings.Contains(s, "return ") || strings.Contains(s, "return\n") {
		return script
	}
	return "() => (" + script + ")"
}

// WaitForText waits for text to appear on the page, for timeout or until the
// caller's context ends, whichever comes first.
func (b *Browser) WaitForText(ctx context.Context, text string, timeout time.Duration) error {
	page, err := b.CurrentPage()
	if err != nil {
		return err
	}
	defer b.usePage(page)()
	page = bindDeadline(page, ctx)

	// The text has to be on the page: in what the body renders, or in the
	// value a field is showing. This used to ask rod for any element whose
	// text matched, and the text of an element that is not rendered is its
	// source — so a wait for "Order placed" was satisfied, immediately, by the
	// inline script that would one day display it. A wait that returns before
	// the thing it waits for is worse than no wait: the step after it runs
	// against a page that is not ready, and fails somewhere else.
	//
	// The text is matched as written. It was a regular expression once, and
	// every caller passes text a person typed, where ordinary punctuation —
	// "Sign up (free)", "20% off" — is not syntax.
	_, err = page.Timeout(timeout).Sleeper(lookupSleeper).ElementByJS(rod.Eval(visibleTextQuery, text))
	if err != nil {
		return fmt.Errorf("waiting for text %q: %w", text, err)
	}
	return nil
}

// startTargetListener starts listening for target events including:
// - New tabs opened manually
// - Tabs closed
// - Tab switches (when user clicks on a different tab)
// targetEventQueueSize bounds the backlog of target bookkeeping waiting to be
// applied. Deep enough that the overflow path below is unreachable in
// practice.
const targetEventQueueSize = 256

// queueTargetEvent hands work to the single worker started by
// startTargetListener.
//
// Target callbacks must not run on rod's event-dispatch goroutine. They take
// b.mu, and the created-target path additionally makes blocking CDP calls
// (PageFromTarget, EnableDomain, SetViewport). Anything that blocks there
// stops rod from reading further CDP messages — including the responses the
// blocked call is waiting for. That deadlocks against any code holding b.mu
// across a CDP call, which NewPage does: it holds the lock while
// setupEventListeners enables the Runtime and Network domains.
//
// One worker rather than a goroutine per event, so that created/destroyed
// pairs for the same target are still applied in the order they arrived.
func (b *Browser) queueTargetEvent(fn func()) {
	select {
	case b.targetEvents <- fn:
	default:
		// Backlog full. Running it on its own goroutine can reorder events,
		// which is a far smaller problem than blocking the dispatcher.
		go fn()
	}
}

func (b *Browser) startTargetListener() {
	if b.browser == nil {
		return
	}

	// Never closed: sends can come from rod's dispatcher at any time, and a
	// send on a closed channel would panic. The worker parks on an empty
	// channel and costs nothing.
	b.targetEvents = make(chan func(), targetEventQueueSize)
	go func() {
		for fn := range b.targetEvents {
			fn()
		}
	}()

	// Register existing pages in target map. A page that cannot be identified
	// is already gone; tracking it would only produce a panic later.
	for _, page := range b.pages {
		info, err := page.Info()
		if err != nil {
			continue
		}
		b.targetIDs[proto.TargetTargetID(info.TargetID)] = page
	}

	// Listen for target events - EachEvent returns a wait function that must be called
	wait := b.browser.EachEvent(
		func(e *proto.TargetTargetCreated) {
			// Filter: only track actual pages, not iframes or service workers
			if e.TargetInfo.Type != proto.TargetTargetInfoTypePage {
				return
			}

			info := e.TargetInfo
			b.queueTargetEvent(func() {
				b.handleTargetCreated(info)
			})
		},
		func(e *proto.TargetTargetDestroyed) {
			id := e.TargetID
			b.queueTargetEvent(func() {
				b.handleTargetDestroyed(id)
			})
		},
		func(e *proto.TargetTargetInfoChanged) {
			// Track tab switches - when a page becomes the active/focused tab
			if e.TargetInfo.Type != proto.TargetTargetInfoTypePage {
				return
			}

			info := e.TargetInfo
			b.queueTargetEvent(func() {
				b.handleTargetInfoChanged(info)
			})
		},
	)

	// Start the event loop in a background goroutine
	go wait()
}

// handleTargetCreated registers a page opened outside NewPage — a target the
// browser created itself, or a tab the user opened by hand. Runs on the
// target-event worker, never on rod's dispatcher.
func (b *Browser) handleTargetCreated(info *proto.TargetTargetInfo) {
	b.mu.RLock()
	recording := b.recording != nil && b.recording.active
	hud := b.hud
	b.mu.RUnlock()

	page, adopted, err := b.adoptTarget(info.TargetID)
	if err != nil {
		// Could be a transient target, skip silently.
		return
	}
	if !adopted {
		// Already ours: NewPage created it, or this event arrived twice.
		return
	}

	if recording {
		b.injectRecorder(page)
	}

	if hud != nil {
		_ = b.attachHudSession(hud, page)
	}
}

// handleTargetDestroyed drops a closed page from tracking.
func (b *Browser) handleTargetDestroyed(id proto.TargetTargetID) {
	b.mu.Lock()
	defer b.mu.Unlock()

	// Find and remove the destroyed page
	if page, exists := b.targetIDs[id]; exists {
		delete(b.targetIDs, id)
		delete(b.touchTargets, id)

		// Find and remove from pages slice
		for i, p := range b.pages {
			if p == page {
				b.pages = append(b.pages[:i], b.pages[i+1:]...)

				// Adjust current index
				if b.current >= len(b.pages) {
					b.current = len(b.pages) - 1
				}
				break
			}
		}
	}
}

// handleTargetInfoChanged follows tab switches so CurrentPage tracks the tab
// the user is actually looking at.
func (b *Browser) handleTargetInfoChanged(info *proto.TargetTargetInfo) {
	b.mu.Lock()
	defer b.mu.Unlock()

	// Find the page in our tracked pages
	if page, exists := b.targetIDs[info.TargetID]; exists {
		// Update current to this page if it's now attached (focused)
		if info.Attached {
			for i, p := range b.pages {
				if p == page {
					b.current = i
					break
				}
			}
		}
	}
}

// syncExistingPages discovers and tracks all existing pages in a connected browser.
func (b *Browser) syncExistingPages() {
	if b.browser == nil {
		return
	}

	pages, err := b.browser.Pages()
	if err != nil {
		return
	}

	for _, page := range pages {
		info, err := page.Info()
		if err != nil {
			continue
		}

		// Skip non-page targets (though Pages() should only return pages)
		if info.Type != "page" {
			continue
		}

		// Skip if already tracked
		targetID := proto.TargetTargetID(info.TargetID)
		if _, exists := b.targetIDs[targetID]; exists {
			continue
		}

		// Set up event listeners
		b.setupEventListeners(page)

		touch := false
		if b.config.Headless {
			// In headless mode, override viewport since there's no physical window
			if b.config.Viewport.Width > 0 && b.config.Viewport.Height > 0 {
				touch, _ = emulateDevice(page, b.config.Viewport.Width, b.config.Viewport.Height, 0)
			}
		} else {
			// In headed mode, clear any stale viewport override so the page uses the real window size
			b.clearViewportOverride(page)
		}

		// Apply spoofed user agent
		b.applyUserAgent(page)

		// Inject recorder into synced pages if recording is active
		if b.recording != nil && b.recording.active {
			b.injectRecorder(page)
		}

		// Install the agent HUD into synced pages if it is enabled
		if b.hudActive() {
			_ = b.attachHud(page)
		}

		b.pages = append(b.pages, page)
		b.targetIDs[targetID] = page
		if touch {
			b.touchTargets[targetID] = true
		}
	}

	if len(b.pages) > 0 && b.current < 0 {
		b.current = 0
	}
}

// singletonFiles are the markers Chrome uses to enforce one instance per
// profile. SingletonLock is a symlink whose name encodes the owning host and
// pid, e.g. "myhost-12345".
var singletonFiles = []string{"SingletonLock", "SingletonCookie", "SingletonSocket"}

// clearStaleProfileLock removes Chrome's single-instance markers when the
// process that created them is gone.
//
// Deliberately conservative: if the recorded pid is still alive, or the lock
// was created on another host, or it cannot be read at all, the markers are
// left exactly as they are. A real second instance must keep working, and
// deleting a live lock would corrupt the profile of whoever owns it.
func clearStaleProfileLock(userDataDir string) {
	lock := filepath.Join(userDataDir, "SingletonLock")

	target, err := os.Readlink(lock)
	if err != nil {
		// No lock, or not a symlink: nothing that can be reasoned about.
		return
	}

	// "host-pid" — the pid is everything after the final dash.
	dash := strings.LastIndex(target, "-")
	if dash < 0 {
		return
	}
	host, pidText := target[:dash], target[dash+1:]

	pid, err := strconv.Atoi(pidText)
	if err != nil || pid <= 0 {
		return
	}
	if name, err := os.Hostname(); err != nil || name != host {
		// Another machine wrote this lock — a profile on shared storage.
		// Its owner may well still be running.
		return
	}
	if process.Alive(pid) {
		return
	}

	for _, name := range singletonFiles {
		_ = os.Remove(filepath.Join(userDataDir, name))
	}
}

// markProfileCleanExit tells Chrome the profile was closed properly.
//
// Stopping the daemon kills Chrome rather than closing it, so a persisted
// profile is left recorded as "Crashed" every single time. On the next launch
// Chrome goes into crash recovery and session restore, and that machinery
// tears down the target rod has just created — the page is made, its CDP
// session dies underneath it, and the first command comes back as a bare EOF.
// A fresh profile works, which is what makes this look like corruption rather
// than a startup mode.
//
// Rewriting the two exit fields is the same thing every browser-automation
// harness does. Nothing else in Preferences is touched, and any problem
// reading or parsing the file means leaving it exactly as it was: a profile
// that cannot be adjusted is still a profile the user may want to open.
func markProfileCleanExit(userDataDir string) {
	prefs := filepath.Join(userDataDir, "Default", "Preferences")

	raw, err := os.ReadFile(prefs)
	if err != nil {
		return
	}

	// UseNumber, because this round-trips the whole file: Chrome stores
	// microsecond timestamps well above 2^53, and decoding those into float64
	// would quietly round them on every start. json.Number carries the
	// original text through untouched.
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var doc map[string]any
	if err := decoder.Decode(&doc); err != nil {
		return
	}

	profile, ok := doc["profile"].(map[string]any)
	if !ok {
		return
	}
	if profile["exit_type"] == "Normal" && profile["exited_cleanly"] == true {
		return
	}
	profile["exit_type"] = "Normal"
	profile["exited_cleanly"] = true

	updated, err := json.Marshal(doc)
	if err != nil {
		return
	}

	// Write through a temporary file so an interrupted write cannot leave the
	// profile with truncated Preferences, which Chrome treats as a reset.
	tmp := prefs + ".atr-tmp"
	if err := os.WriteFile(tmp, updated, 0600); err != nil {
		return
	}
	if err := os.Rename(tmp, prefs); err != nil {
		_ = os.Remove(tmp)
	}
}

// clearSessionRestore drops Chrome's saved open-tab state from a persisted
// profile before launching.
//
// Chrome writes Sessions/ and Tabs/ on every run and replays them on the
// next. In a normal browser that restores your tabs; under automation it
// races the target rod has just created, and the created page's CDP session
// is torn down underneath it — the caller gets a bare EOF from what looks
// like a perfectly ordinary navigate, and it recurs on every start because
// each successful run writes the state again.
//
// Only the open-tab bookkeeping is removed. Cookies, localStorage, saved
// logins and every other reason to run --persist-session live elsewhere in
// the profile and are left untouched, so the session the user actually cares
// about survives.
func clearSessionRestore(userDataDir string) {
	for _, dir := range []string{"Sessions", "Tabs"} {
		_ = os.RemoveAll(filepath.Join(userDataDir, "Default", dir))
	}
}

// exceptionMessage reports an uncaught exception the way DevTools prints it:
// "Uncaught TypeError: …", at error level, with the script and line it was
// thrown from. Chrome numbers lines from zero.
func exceptionMessage(d *proto.RuntimeExceptionDetails) ConsoleMessage {
	msg := ConsoleMessage{Level: "error", Timestamp: time.Now()}
	if d == nil {
		msg.Text = "Uncaught exception"
		return msg
	}
	text := d.Text
	if d.Exception != nil {
		detail := d.Exception.Description
		if detail == "" && d.Exception.Value.Val() != nil {
			detail = fmt.Sprintf("%v", d.Exception.Value.Val())
		}
		if detail != "" {
			if text == "" || text == "Uncaught" {
				text = "Uncaught " + detail
			} else {
				text += " " + detail
			}
		}
	}
	if text == "" {
		text = "Uncaught exception"
	}
	msg.Text = text
	msg.URL = d.URL
	if d.URL != "" || d.LineNumber > 0 {
		msg.Line = d.LineNumber + 1
	}
	return msg
}
