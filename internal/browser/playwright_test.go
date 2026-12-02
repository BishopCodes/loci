package browser

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

type fakePage struct {
	pages  []string // served in order; the last one repeats
	calls  int
	closed bool
}

func (f *fakePage) Content() (string, error) {
	i := min(f.calls, len(f.pages)-1)
	f.calls++
	return f.pages[i], nil
}

func (f *fakePage) IsClosed() bool { return f.closed }

func TestWaitForVerification(t *testing.T) {
	page := &fakePage{pages: []string{"<title>Just a moment...</title>", "<title>Warlock leveling guide</title>"}}
	notified, settled := 0, 0
	err := waitForVerification(context.Background(), 3*time.Second, page,
		func() { settled++ }, func() { notified++ })
	if err != nil || notified != 1 || settled != 1 {
		t.Fatalf("err %v, notified %d, settled %d", err, notified, settled)
	}
}

func TestWaitForVerificationLateChallenge(t *testing.T) {
	// clean at first look, challenged after settling, then solved
	page := &fakePage{pages: []string{"<p>loading</p>", `<div id="challenge-form"></div>`, `<div id="challenge-form"></div>`, "<p>guide</p>"}}
	notified := 0
	err := waitForVerification(context.Background(), 5*time.Second, page, nil, func() { notified++ })
	if err != nil || notified != 1 {
		t.Fatalf("err %v, notified %d", err, notified)
	}
}

func TestWaitForVerificationTimeout(t *testing.T) {
	page := &fakePage{pages: []string{"verify you are human"}}
	err := waitForVerification(context.Background(), 10*time.Millisecond, page, nil, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected timeout, got %v", err)
	}
}

func TestWaitForVerificationWindowClosed(t *testing.T) {
	page := &fakePage{pages: []string{"verify you are human"}, closed: true}
	err := waitForVerification(context.Background(), time.Minute, page, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("expected closed-window error, got %v", err)
	}
}

func TestLooksLikeChallenge(t *testing.T) {
	article := "<p>" + strings.Repeat("Warlocks level fastest with affliction. ", 80) + "</p>"
	cases := map[string]bool{
		"<title>Just a moment...</title>":                             true,
		`<script>window._cf_chl_opt={}</script>`:                      true,
		`<html><div class="g-recaptcha"></div></html>`:                true,
		`<div class="cf-turnstile"></div><p>Verify you are human</p>`: true,
		// ordinary pages that merely load a captcha or bot-management script
		`<script src="/cdn-cgi/challenge-platform/scripts/jsd/main.js"></script>` + article: false,
		`<form><div class="g-recaptcha"></div></form>` + article:                            false,
		article: false,
	}
	for body, want := range cases {
		if got := LooksLikeChallenge(body); got != want {
			t.Errorf("LooksLikeChallenge(%.60q) = %v, want %v", body, got, want)
		}
	}
}
