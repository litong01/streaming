package avcontrol

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// These tests pin the three rules the AV control must always follow:
//
//  1. The configuration screen reaches the Tuya cloud only to scan for devices.
//  2. Turning switches on or off, and reading their state, never reaches it.
//  3. An offline or unreachable switch never stops a sequence. The error shows,
//     the opposite button is available after the wait, and the same button is
//     available at any time.

// mondayMorning is a time with nothing scheduled. The fixture turns the system
// on during Sunday service, and a background pass at that hour would start a
// sequence of its own and race with the button press under test.
func mondayMorning(t *testing.T) time.Time {
	t.Helper()
	at := time.Date(2026, 10, 12, 10, 0, 0, 0, mustZone(t))
	if at.Weekday() != time.Monday {
		t.Fatalf("%s is not a Monday", at)
	}
	return at
}

// lanFake is a set of switches on the LAN. A switch in down does not answer.
type lanFake struct {
	mu   sync.Mutex
	on   map[string]bool
	down map[string]bool
	sets []string
}

func (l *lanFake) set(_ context.Context, sw Switch, _ string, on bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.down[sw.DeviceID] {
		return errNoReply
	}
	l.on[sw.DeviceID] = on
	l.sets = append(l.sets, sw.ID)
	return nil
}

func (l *lanFake) read(_ context.Context, sw Switch, _ string) (bool, string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.down[sw.DeviceID] {
		return false, "", errNoReply
	}
	return l.on[sw.DeviceID], "1", nil
}

func (l *lanFake) commanded() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.sets...)
}

// realClientController is a controller wired to the real device client, so the
// whole path from a button press to the network is exercised. The LAN is fake,
// and the Tuya cloud is a fake that counts every request it receives.
func realClientController(t *testing.T, now *time.Time) (*Controller, *lanFake, *tuyaFake) {
	t.Helper()
	fake, d := newTuyaFake(t)
	lan := &lanFake{on: map[string]bool{}, down: map[string]bool{"dev-a": true}}
	d.setLocal, d.readLocal = lan.set, lan.read

	// Both switches have an address and a key. The project points at the fake
	// cloud, so any cloud call from anywhere would be counted.
	yaml := fixtureYAML
	for _, id := range []string{"a", "b"} {
		last := "10"
		if id == "b" {
			last = "11"
		}
		yaml = strings.Replace(yaml, "    device_id: dev-"+id+"\n",
			"    device_id: dev-"+id+"\n    ip: 192.0.2."+last+"\n    local_key: 0123456789abcdef\n", 1)
	}
	yaml = strings.Replace(yaml, "  access_secret: test-secret\n",
		"  access_secret: test-secret\n  endpoint: "+fake.url+"\n", 1)

	c := New(writeFixture(t, yaml), Options{
		Commands: d,
		Now:      func() time.Time { return *now },
		Sleep:    func(context.Context, time.Duration) error { return nil },
	})
	return c, lan, fake
}

// Rule 2, and rule 3's "the sequence is not stopped", through the real client:
// one switch is offline, every button press and status check runs, and the cloud
// is never asked anything.
func TestWholePowerCycleNeverContactsTheCloud(t *testing.T) {
	now := mondayMorning(t)
	c, lan, cloud := realClientController(t, &now)

	c.pass(context.Background(), true) // startup status read
	if err := c.TurnOn(); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, c)
	if got := lan.commanded(); len(got) != 1 || got[0] != "b" {
		t.Fatalf("on: switches commanded %v, want only b (a is offline)", got)
	}
	if !hasError(c.Status().Errors, "Alpha") {
		t.Fatalf("no error shown for the offline switch %#v", c.Status().Errors)
	}
	c.pass(context.Background(), false) // a background status read

	now = now.Add(manualPause)
	if err := c.TurnOff(); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, c)
	c.pass(context.Background(), false)
	_ = c.Status()

	if got := cloud.contacted(); got != 0 {
		t.Fatalf("a power cycle contacted the Tuya cloud %d times", got)
	}
}

// Rule 1: opening, reading and saving the configuration, and the power page's
// status, never reach the cloud. Only a scan does, and the discovery tests
// already show that it does.
func TestConfigurationScreenDoesNotContactTheCloudUnlessScanning(t *testing.T) {
	now := mondayMorning(t)
	c, _, cloud := realClientController(t, &now)

	view, err := c.Configuration()
	if err != nil {
		t.Fatal(err)
	}
	edit := ConfigEdit{ProjectCode: view.ProjectCode, AccessID: view.AccessID}
	for _, item := range view.Items {
		edit.Items = append(edit.Items, ItemEdit{
			ID: item.ID, Label: item.Label, DeviceID: item.DeviceID, IP: item.IP, Protocol: item.Protocol, DelaySec: item.DelaySec,
		})
	}
	if _, err := c.SaveConfiguration(edit); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Configuration(); err != nil {
		t.Fatal(err)
	}
	_ = c.Status()
	if got := cloud.contacted(); got != 0 {
		t.Fatalf("the configuration screen contacted the Tuya cloud %d times", got)
	}
}

// Rule 3: an offline switch is reported, and the buttons follow the wait rules.
// The opposite button waits five minutes from the press. The same button never
// waits.
func TestOfflineSwitchLeavesTheButtonsFollowingTheWaitRules(t *testing.T) {
	now := mondayMorning(t)
	cmd := &fakeCmd{
		states: map[string]bool{"a": false, "b": false},
		down:   map[string]bool{"a": true},
	}
	c := New(writeFixture(t, fixtureYAML), Options{
		Commands: cmd,
		Now:      func() time.Time { return now },
		Sleep:    func(context.Context, time.Duration) error { return nil },
	})
	press := func(name string, fn func() error, wantLocked bool) {
		t.Helper()
		err := fn()
		if wantLocked {
			if !errors.Is(err, ErrButtonLocked) {
				t.Fatalf("%s at %s: want the wait, got %v", name, now.Format("15:04:05"), err)
			}
			return
		}
		if err != nil {
			t.Fatalf("%s at %s: %v", name, now.Format("15:04:05"), err)
		}
		waitIdle(t, c)
	}

	press("On", c.TurnOn, false)
	if got := cmd.calls(); len(got) != 1 || got[0].id != "b" {
		t.Fatalf("the sequence stopped at the offline switch: %#v", got)
	}
	if !hasError(c.Status().Errors, "Alpha: command failed") {
		t.Fatalf("no error shown %#v", c.Status().Errors)
	}

	// The same button, at once.
	press("On again", c.TurnOn, false)
	// The opposite button waits, until five minutes after the On press.
	press("Off", c.TurnOff, true)
	if st := c.Status(); st.OffLockedUntil == "" || st.OnLockedUntil != "" {
		t.Fatalf("lock flags on=%q off=%q", st.OnLockedUntil, st.OffLockedUntil)
	}
	now = now.Add(manualPause - time.Second)
	press("Off just before the wait ends", c.TurnOff, true)

	now = now.Add(time.Second)
	press("Off after the wait", c.TurnOff, false)
	if !hasError(c.Status().Errors, "Alpha: command failed") {
		t.Fatalf("no error shown after Off %#v", c.Status().Errors)
	}

	// Now On waits, and Off, the same button, does not.
	press("On right after Off", c.TurnOn, true)
	press("Off again", c.TurnOff, false)
	now = now.Add(manualPause)
	press("On after the wait", c.TurnOn, false)
}

// The cloud client is only reachable from the device scan, the connection check
// and the device client that owns it. A power command, a status read or a page
// action that gains a path to the cloud will fail here.
func TestOnlyTheScanAndTheConnectionCheckReachTheCloudClient(t *testing.T) {
	allowed := map[string]bool{
		"device.go:newDeviceClient": true, // builds the client, no network
		"device.go:Use":             true, // hands it the credentials, no network
		"device.go:checkPaths":      true, // connection check
		"discover.go:Discover":      true, // scan devices
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") || name == "cloud.go" {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			uses := false
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch v := n.(type) {
				case *ast.SelectorExpr:
					if v.Sel.Name == "cloud" {
						uses = true
					}
				case *ast.Ident:
					if v.Name == "newCloudClient" || v.Name == "cloudClient" {
						uses = true
					}
				}
				return true
			})
			if uses && !allowed[name+":"+fn.Name.Name] {
				found = append(found, name+":"+fn.Name.Name)
			}
		}
	}
	sort.Strings(found)
	if len(found) > 0 {
		t.Fatalf("these functions reach the Tuya cloud client and are not on the list: %v", found)
	}
}
