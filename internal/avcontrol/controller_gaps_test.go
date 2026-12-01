package avcontrol

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })
	return &buf
}

func TestSleepForWaitsAndStopsWhenCancelled(t *testing.T) {
	if err := sleepFor(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if err := sleepFor(context.Background(), -time.Second); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := sleepFor(context.Background(), 30*time.Millisecond); err != nil || time.Since(start) < 25*time.Millisecond {
		t.Fatalf("err=%v after %v", err, time.Since(start))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start = time.Now()
	if err := sleepFor(ctx, time.Minute); !errors.Is(err, context.Canceled) || time.Since(start) > time.Second {
		t.Fatalf("err=%v after %v", err, time.Since(start))
	}
}

func TestButtonLockSaysWhenItOpensAndCanBeRecognised(t *testing.T) {
	until := time.Date(2026, 10, 11, 14, 5, 0, 0, time.UTC)
	err := error(buttonLock{action: "On", until: until})
	if err.Error() != "On waits until 2:05 PM" {
		t.Fatalf("text %q", err)
	}
	if !errors.Is(err, ErrButtonLocked) {
		t.Fatal("a locked button is not recognised as ErrButtonLocked")
	}
}

func TestProblemTextNamesTheFileWhenThereIsNoOtherReason(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.yaml")
	c := New(path, Options{})
	c.reload()
	if got := c.problemText(); !strings.Contains(got, path) {
		t.Fatalf("problem %q", got)
	}
	bad := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(bad, []byte("switches: [unterminated"), 0o600); err != nil {
		t.Fatal(err)
	}
	c = New(bad, Options{})
	c.reload()
	if c.configured() || c.problemText() == "" {
		t.Fatalf("configured %t problem %q", c.configured(), c.problemText())
	}
}

// The first pass says where the settings came from, so a log tells whether the
// rack file or the built-in seed is in use.
func TestFirstPassLogsWhereTheSettingsCameFrom(t *testing.T) {
	cases := []struct {
		name string
		make func(t *testing.T) *Controller
		want string
	}{
		{"seed", func(t *testing.T) *Controller {
			return New(filepath.Join(t.TempDir(), "avcontrol.yaml"), Options{Seed: []byte(fixtureYAML), Commands: &fakeCmd{}})
		}, "using avcontrol-seed.yaml"},
		{"file", func(t *testing.T) *Controller {
			return New(writeFixture(t, fixtureYAML), Options{Commands: &fakeCmd{}})
		}, "config "},
		{"nothing", func(t *testing.T) *Controller {
			return New(filepath.Join(t.TempDir(), "missing.yaml"), Options{Commands: &fakeCmd{}})
		}, "config file not found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := captureLog(t)
			c := tc.make(t)
			c.pass(context.Background(), true)
			if !strings.Contains(buf.String(), tc.want) {
				t.Fatalf("log %q lacks %q", buf.String(), tc.want)
			}
		})
	}
}

// The streaming server tells the controller later whether a stream is running.
// The hold on a scheduled shutdown must follow that.
func TestScheduledOffFollowsTheStreamStatusSetLater(t *testing.T) {
	loc := mustZone(t)
	now := time.Date(2026, 10, 11, 14, 0, 0, 0, loc)
	cmd := &fakeCmd{}
	c := New(writeFixture(t, fixtureYAML), Options{
		Commands: cmd,
		Now:      func() time.Time { return now },
		Sleep:    func(context.Context, time.Duration) error { return nil },
	})
	c.SetStreamActive(func() bool { return true })
	c.booted = time.Date(2026, 10, 11, 13, 0, 0, 0, loc)
	c.phase = phaseOn
	c.reload()
	c.tick()
	if len(cmd.calls()) != 0 || !c.Status().Held {
		t.Fatalf("not held while streaming: calls %#v status %#v", cmd.calls(), c.Status())
	}
}

// Asking again for the same hold must not keep pushing the recheck time out,
// or a long stream would hold the shutdown forever after it ended.
func TestHoldIsNotExtendedByRepeatedChecks(t *testing.T) {
	loc := mustZone(t)
	now := time.Date(2026, 10, 11, 14, 0, 0, 0, loc)
	c := New(writeFixture(t, fixtureYAML), Options{
		Commands: &fakeCmd{},
		Now:      func() time.Time { return now },
	})
	c.reload()
	c.noteHold("a stream is running")
	first := c.holdTill
	if !c.held || c.holdWhy != "a stream is running" || !first.After(now) {
		t.Fatalf("held=%t why=%q till=%v", c.held, c.holdWhy, first)
	}
	now = now.Add(time.Minute)
	c.noteHold("a stream is running")
	if !c.holdTill.Equal(first) {
		t.Fatalf("hold moved from %v to %v", first, c.holdTill)
	}
	now = first.Add(time.Second)
	c.noteHold("recording")
	if !c.holdTill.After(first) || c.holdWhy != "recording" {
		t.Fatalf("hold after expiry till=%v why=%q", c.holdTill, c.holdWhy)
	}
}

func TestWindowOpenFollowsTheSchedule(t *testing.T) {
	loc := mustZone(t)
	c := New(writeFixture(t, fixtureYAML), Options{Commands: &fakeCmd{}})
	c.reload()
	sunday := time.Date(2026, 10, 11, 0, 0, 0, 0, loc)
	monday := sunday.AddDate(0, 0, 1)
	for _, tc := range []struct {
		name string
		at   time.Time
		open bool
	}{
		{"before service", sunday.Add(7 * time.Hour), false},
		{"during service", sunday.Add(10 * time.Hour), true},
		{"after service", sunday.Add(15 * time.Hour), false},
		{"a day with nothing scheduled", monday.Add(10 * time.Hour), false},
	} {
		if got := windowOpen(tc.at, c.file); got != tc.open {
			t.Errorf("%s: windowOpen=%t want %t", tc.name, got, tc.open)
		}
	}
}
