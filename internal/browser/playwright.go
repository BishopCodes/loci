// Package browser wraps Playwright (playwright-go) as the escalation layer for
// bot walls and captchas. Of the loci packages it imports only config and
// netguard.
package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	playwright "github.com/mxschmitt/playwright-go"
	"golang.org/x/net/html"

	"loci/internal/config"
	"loci/internal/netguard"
)

// Result is a rendered page.
type Result struct {
	FinalURL string
	HTML     string
}

// Backend renders pages with a real browser.
type Backend interface {
	// Available reports whether a browser can currently be launched.
	Available() bool
	// Render loads url and returns its post-JS HTML. When headed is true the
	// browser opens visibly so a human can solve a captcha.
	Render(ctx context.Context, url string, headed bool) (*Result, error)
}

// ErrUnavailable is returned when the browser layer cannot run.
var ErrUnavailable = errors.New("browser backend unavailable (run `loci browser install`)")

// challengeMarkers only appear on interstitial verification pages.
var challengeMarkers = []string{
	"cf_chl_", "cf-challenge", `id="challenge-form"`, "anomaly-modal", "px-captcha",
	"captcha-delivery", "<title>just a moment", "attention required! | cloudflare",
	"enable javascript and cookies to continue",
}

// weakChallengeMarkers also show up on ordinary pages (a reCAPTCHA on a comment
// form, Cloudflare's bot-management script, a DataDome tag), so they only count
// when the page has almost no readable text.
var weakChallengeMarkers = []string{
	"g-recaptcha", "grecaptcha", "hcaptcha", "cf-turnstile", "challenge-platform",
	"datadome", "perimeterx", "verify you are human", "just a moment",
}

// thinPageText is the visible-text size below which a page with a weak marker
// is treated as a verification wall.
const thinPageText = 1500

// LooksLikeChallenge identifies common bot verification pages.
func LooksLikeChallenge(body string) bool {
	low := strings.ToLower(body)
	for _, marker := range challengeMarkers {
		if strings.Contains(low, marker) {
			return true
		}
	}
	for _, marker := range weakChallengeMarkers {
		if strings.Contains(low, marker) {
			return visibleTextLen(body, thinPageText) < thinPageText
		}
	}
	return false
}

// visibleTextLen counts non-space bytes of text outside script/style blocks,
// stopping once limit is reached.
func visibleTextLen(body string, limit int) int {
	z := html.NewTokenizer(strings.NewReader(body))
	n, hidden := 0, 0
	for {
		switch tt := z.Next(); tt {
		case html.ErrorToken:
			return n
		case html.StartTagToken, html.EndTagToken:
			name, _ := z.TagName()
			switch string(name) {
			case "script", "style", "noscript", "template":
				if tt == html.StartTagToken {
					hidden++
				} else if hidden > 0 {
					hidden--
				}
			}
		case html.TextToken:
			if hidden > 0 {
				continue
			}
			for _, b := range z.Text() {
				if b != ' ' && b != '\n' && b != '\t' && b != '\r' {
					n++
				}
			}
			if n >= limit {
				return n
			}
		}
	}
}

// Playwright implements Backend via playwright-go.
type Playwright struct {
	cfg *config.Config
	log *slog.Logger

	mu     sync.Mutex // guards pw and shared; never held across a page load
	pw     *playwright.Playwright
	shared playwright.Browser // headless browser reused across renders

	// solveMu allows one headed session at a time: Chromium locks the
	// persistent profile directory.
	solveMu sync.Mutex
}

// NewPlaywright constructs the backend. Launch is lazy; constructor never fails.
func NewPlaywright(cfg *config.Config, log *slog.Logger) *Playwright {
	return &Playwright{cfg: cfg, log: log}
}

// Available reports whether the playwright runtime started at least once.
func (p *Playwright) Available() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pw != nil {
		return true
	}
	// cheap probe: driver or cached browsers present
	if dir, err := os.UserCacheDir(); err == nil {
		if _, err := os.Stat(filepath.Join(dir, "ms-playwright")); err == nil {
			return true
		}
	}
	return false
}

// Close shuts down the shared browser and the playwright driver.
func (p *Playwright) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	var errs []error
	if p.shared != nil {
		errs = append(errs, p.shared.Close())
		p.shared = nil
	}
	if p.pw != nil {
		errs = append(errs, p.pw.Stop())
		p.pw = nil
	}
	return errors.Join(errs...)
}

// ensure starts the playwright driver; callers hold p.mu.
func (p *Playwright) ensure() error {
	if p.pw != nil {
		return nil
	}
	if v, ok := os.LookupEnv("PLAYWRIGHT_BROWSERS_PATH"); !ok || v == "" {
		if dir, err := os.UserCacheDir(); err == nil {
			os.Setenv("PLAYWRIGHT_BROWSERS_PATH", filepath.Join(dir, "ms-playwright"))
		}
	}
	pw, err := playwright.Run()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	p.pw = pw
	return nil
}

func (p *Playwright) driver() (*playwright.Playwright, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.ensure(); err != nil {
		return nil, err
	}
	return p.pw, nil
}

// headless returns the shared headless browser, relaunching it if it died.
func (p *Playwright) headless() (playwright.Browser, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.ensure(); err != nil {
		return nil, err
	}
	if p.shared != nil && p.shared.IsConnected() {
		return p.shared, nil
	}
	b, err := p.pw.Chromium.Launch(playwright.BrowserTypeLaunchOptions{
		Headless: playwright.Bool(true),
		Args:     launchArgs(),
	})
	if err != nil {
		return nil, fmt.Errorf("launch chromium: %w", err)
	}
	p.shared = b
	return b, nil
}

// launchArgs keeps Chromium's sandbox on: rendered pages are hostile by
// assumption. Chromium refuses to start sandboxed as root, the one case where
// it is turned off.
func launchArgs() []string {
	args := []string{"--disable-blink-features=AutomationControlled", "--disable-dev-shm-usage"}
	if os.Geteuid() == 0 {
		args = append(args, "--no-sandbox")
	}
	return args
}

// Render loads url in Chromium and returns its HTML. Headless renders block
// asset routes; headed renders wait for a human to clear any verification.
func (p *Playwright) Render(ctx context.Context, rawurl string, headed bool) (*Result, error) {
	u, err := url.Parse(rawurl)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("browser only renders http(s) urls, got %q", rawurl)
	}
	if err := p.checkHost(ctx, u.Hostname()); err != nil {
		return nil, err
	}
	if headed {
		return p.renderHeaded(ctx, rawurl)
	}
	return p.renderHeadless(ctx, rawurl)
}

func (p *Playwright) renderHeadless(ctx context.Context, rawurl string) (*Result, error) {
	b, err := p.headless()
	if err != nil {
		return nil, err
	}
	opts := playwright.BrowserNewContextOptions{
		UserAgent: playwright.String(p.cfg.HTTP.UserAgent),
		Viewport:  &playwright.Size{Width: 1366, Height: 900},
	}
	// Reuse cookies from the last solved verification (cf_clearance and the like).
	if _, err := os.Stat(p.cfg.BrowserStatePath()); err == nil {
		opts.StorageStatePath = playwright.String(p.cfg.BrowserStatePath())
	}
	bctx, err := b.NewContext(opts)
	if err != nil && opts.StorageStatePath != nil {
		p.log.Warn("ignoring unreadable browser state", "path", p.cfg.BrowserStatePath(), "err", err)
		opts.StorageStatePath = nil
		bctx, err = b.NewContext(opts)
	}
	if err != nil {
		return nil, fmt.Errorf("new context: %w", err)
	}
	defer bctx.Close()

	block := p.cfg.Browser.BlockAssets == nil || *p.cfg.Browser.BlockAssets
	if err := p.guardRoutes(ctx, bctx, block); err != nil {
		return nil, err
	}
	page, err := bctx.NewPage()
	if err != nil {
		return nil, fmt.Errorf("new page: %w", err)
	}
	if err := p.navigate(page, rawurl); err != nil {
		return nil, err
	}
	_ = page.WaitForLoadState(playwright.PageWaitForLoadStateOptions{
		State:   playwright.LoadStateNetworkidle,
		Timeout: playwright.Float(8000),
	})
	return p.result(ctx, page)
}

func (p *Playwright) renderHeaded(ctx context.Context, rawurl string) (*Result, error) {
	p.solveMu.Lock()
	defer p.solveMu.Unlock()
	pw, err := p.driver()
	if err != nil {
		return nil, err
	}

	// Prefer the persistent profile so trust cookies accumulate across solves.
	var bctx playwright.BrowserContext
	if err := os.MkdirAll(p.cfg.ProfileDir(), 0o700); err == nil {
		bctx, err = pw.Chromium.LaunchPersistentContext(p.cfg.ProfileDir(),
			playwright.BrowserTypeLaunchPersistentContextOptions{
				Headless:  playwright.Bool(false),
				Args:      launchArgs(),
				UserAgent: playwright.String(p.cfg.HTTP.UserAgent),
				Viewport:  &playwright.Size{Width: 1366, Height: 900},
			})
		if err != nil {
			p.log.Warn("persistent browser profile unavailable, using a temporary one", "profile", p.cfg.ProfileDir(), "err", err)
			bctx = nil
		}
	}
	if bctx == nil {
		b, err := pw.Chromium.Launch(playwright.BrowserTypeLaunchOptions{
			Headless: playwright.Bool(false),
			Args:     launchArgs(),
		})
		if err != nil {
			return nil, fmt.Errorf("launch headed chromium (is a display available?): %w", err)
		}
		defer b.Close()
		bctx, err = b.NewContext(playwright.BrowserNewContextOptions{
			UserAgent: playwright.String(p.cfg.HTTP.UserAgent),
			Viewport:  &playwright.Size{Width: 1366, Height: 900},
		})
		if err != nil {
			return nil, fmt.Errorf("new context: %w", err)
		}
	}
	defer bctx.Close()

	// The human needs scripts and images to complete a challenge.
	if err := p.guardRoutes(ctx, bctx, false); err != nil {
		return nil, err
	}
	var page playwright.Page
	if pages := bctx.Pages(); len(pages) > 0 {
		page = pages[0] // the persistent context opens with a blank tab
	} else if page, err = bctx.NewPage(); err != nil {
		return nil, fmt.Errorf("new page: %w", err)
	}
	if err := p.navigate(page, rawurl); err != nil {
		return nil, err
	}

	timeout := time.Duration(p.cfg.Browser.SolveTimeout) * time.Second
	settle := func() {
		_ = page.WaitForLoadState(playwright.PageWaitForLoadStateOptions{
			State:   playwright.LoadStateNetworkidle,
			Timeout: playwright.Float(5000),
		})
	}
	notify := func() {
		p.log.Info("bot verification detected: complete it in the opened browser window",
			"url", rawurl, "timeout", timeout)
	}
	if err := waitForVerification(ctx, timeout, page, settle, notify); err != nil {
		return nil, err
	}
	res, err := p.result(ctx, page)
	if err != nil {
		return nil, err
	}
	p.saveState(bctx)
	return res, nil
}

func (p *Playwright) navigate(page playwright.Page, rawurl string) error {
	navTimeout := float64((p.cfg.HTTP.TimeoutSeconds + 15) * 1000)
	if _, err := page.Goto(rawurl, playwright.PageGotoOptions{
		WaitUntil: playwright.WaitUntilStateDomcontentloaded,
		Timeout:   playwright.Float(navTimeout),
	}); err != nil {
		return fmt.Errorf("navigate %s: %w", rawurl, err)
	}
	return nil
}

// result reads the page, re-checking the final URL: Playwright routes do not
// see redirect hops, so a redirect into a private network is caught here.
func (p *Playwright) result(ctx context.Context, page playwright.Page) (*Result, error) {
	final := page.URL()
	fu, err := url.Parse(final)
	if err != nil || (fu.Scheme != "http" && fu.Scheme != "https") {
		return nil, fmt.Errorf("browser ended on non-http page %q", final)
	}
	if err := p.checkHost(ctx, fu.Hostname()); err != nil {
		return nil, fmt.Errorf("redirected to a blocked destination: %w", err)
	}
	content, err := page.Content()
	if err != nil {
		return nil, fmt.Errorf("read content: %w", err)
	}
	if max := p.cfg.HTTP.MaxBytes; max > 0 && int64(len(content)) > max {
		return nil, fmt.Errorf("rendered page exceeds %d byte cap", max)
	}
	return &Result{FinalURL: final, HTML: content}, nil
}

func (p *Playwright) checkHost(ctx context.Context, host string) error {
	if p.cfg.HTTP.AllowPrivateHost {
		return nil
	}
	return netguard.CheckHost(ctx, host)
}

// guardRoutes aborts requests to private/reserved hosts (the same policy as
// the HTTP fetcher's dial guard) and, when block is set, asset requests.
func (p *Playwright) guardRoutes(ctx context.Context, bctx playwright.BrowserContext, block bool) error {
	if !block && p.cfg.HTTP.AllowPrivateHost {
		return nil
	}
	var mu sync.Mutex
	verdicts := map[string]error{}
	err := bctx.Route("**/*", func(route playwright.Route) {
		req := route.Request()
		if block {
			switch req.ResourceType() {
			case "script", "stylesheet", "image", "font", "media", "beacon":
				_ = route.Abort()
				return
			}
		}
		if u, err := url.Parse(req.URL()); err == nil && (u.Scheme == "http" || u.Scheme == "https") {
			host := u.Hostname()
			mu.Lock()
			verdict, seen := verdicts[host]
			mu.Unlock()
			if !seen {
				verdict = p.checkHost(ctx, host)
				mu.Lock()
				verdicts[host] = verdict
				mu.Unlock()
			}
			if verdict != nil {
				p.log.Debug("browser request blocked", "url", req.URL(), "err", verdict)
				_ = route.Abort()
				return
			}
		}
		_ = route.Continue()
	})
	if err != nil {
		return fmt.Errorf("route setup: %w", err)
	}
	return nil
}

// saveState stores the solved session's cookies so later headless renders
// present them. The file can hold session cookies, so it is owner-only.
func (p *Playwright) saveState(bctx playwright.BrowserContext) {
	state, err := bctx.StorageState()
	if err == nil {
		var b []byte
		if b, err = json.Marshal(state); err == nil {
			path := p.cfg.BrowserStatePath()
			tmp := path + ".tmp"
			if err = os.WriteFile(tmp, b, 0o600); err == nil {
				err = os.Rename(tmp, path)
			}
		}
	}
	if err != nil {
		p.log.Warn("could not save browser state", "err", err)
	}
}

// verifiable is the part of playwright.Page the solve loop needs.
type verifiable interface {
	Content() (string, error)
	IsClosed() bool
}

// waitForVerification polls page until it no longer looks like a bot wall.
// A clean page can be mid-navigation or inject its challenge late, so it must
// still be clean after settle. notify runs once, when a challenge is first seen.
func waitForVerification(ctx context.Context, timeout time.Duration, page verifiable, settle, notify func()) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	notified := false
	for {
		if page.IsClosed() {
			return errors.New("browser window closed before the verification was completed")
		}
		content, err := page.Content()
		if err == nil && !LooksLikeChallenge(content) {
			if settle != nil {
				settle()
			}
			if content, err = page.Content(); err == nil && !LooksLikeChallenge(content) {
				return nil
			}
		}
		if err == nil && !notified {
			notified = true
			if notify != nil {
				notify()
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for human verification (browser.solve_timeout=%s): %w", timeout, ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

// Install drives `playwright install` (driver + browsers) for setup/doctor.
func Install(progress func(msg string)) error {
	if progress != nil {
		progress("installing playwright driver and browsers (downloads ~350MB)…")
	}
	opts := &playwright.RunOptions{}
	if progress != nil {
		opts.Stdout = &printer{fn: progress}
		opts.Stderr = &printer{fn: progress}
	}
	return playwright.Install(opts)
}

type printer struct{ fn func(string) }

func (p *printer) Write(b []byte) (int, error) {
	if s := strings.TrimSpace(string(b)); s != "" {
		p.fn(s)
	}
	return len(b), nil
}
