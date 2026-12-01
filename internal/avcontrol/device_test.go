package avcontrol

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// tuyaFake stands in for the Tuya cloud and counts every request it receives.
// It can report a lapsed project, or hang the way an unreachable service does.
type tuyaFake struct {
	url      string
	mu       sync.Mutex
	requests int
	lapsed   bool
	hang     bool
}

func newTuyaFake(t *testing.T) (*tuyaFake, *deviceClient) {
	t.Helper()
	fake := &tuyaFake{}
	server := httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(server.Close)
	fake.url = server.URL
	d := newDeviceClient()
	d.cloud.http = server.Client()
	d.Use(&File{
		Developer: Developer{AccessID: "id", AccessSecret: "secret", Endpoint: server.URL},
	})
	return fake, d
}

func (f *tuyaFake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests++
	hang, lapsed := f.hang, f.lapsed
	f.mu.Unlock()
	if hang {
		// Wait until the caller gives up, like a service that never answers.
		<-r.Context().Done()
		return
	}
	if lapsed {
		_, _ = io.WriteString(w, `{"success":false,"code":28841002,"msg":"No permissions. Your subscription to cloud development plan has expired."}`)
		return
	}
	switch {
	case r.URL.Path == "/v1.0/token":
		_, _ = io.WriteString(w, `{"success":true,"result":{"access_token":"tok","expire_time":7200}}`)
	case strings.HasSuffix(r.URL.Path, "/functions"):
		_, _ = io.WriteString(w, `{"success":true,"result":{"functions":[{"code":"switch_1","type":"Boolean"}]}}`)
	case strings.HasSuffix(r.URL.Path, "/status"):
		_, _ = io.WriteString(w, `{"success":true,"result":[{"code":"switch_1","value":true}]}`)
	default:
		http.NotFound(w, r)
	}
}

// contacted is how many requests the cloud has received at all.
func (f *tuyaFake) contacted() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

var lanSwitch = Switch{
	ID: "a", Label: "Alpha", DeviceID: "dev-a", IP: "192.0.2.10", LocalKey: "0123456789abcdef",
}

// hangLAN is a switch that takes the connection and never answers.
func hangLAN(ctx context.Context, _ Switch, _ string) (bool, string, error) {
	<-ctx.Done()
	return false, "", ctx.Err()
}

func hangLANSet(ctx context.Context, _ Switch, _ string, _ bool) error {
	<-ctx.Done()
	return ctx.Err()
}

func shortBudgets(t *testing.T) {
	t.Helper()
	read, local := readBudget, localSetBudget
	readBudget, localSetBudget = 150*time.Millisecond, 150*time.Millisecond
	t.Cleanup(func() { readBudget, localSetBudget = read, local })
}

// Turning a switch on or off, and reading its state, only ever uses the LAN.
// The Tuya service may have lapsed, so the cloud is not even tried after the
// LAN fails. The fake has credentials and would answer; it must never be asked.
func TestPowerCommandsAndStatusReadsNeverContactTheCloud(t *testing.T) {
	shortBudgets(t)
	noKey := lanSwitch
	noKey.LocalKey = "REPLACE_LOCAL_KEY"
	cases := []struct {
		name string
		run  func(d *deviceClient) error
	}{
		{"command works", func(d *deviceClient) error {
			d.setLocal = func(context.Context, Switch, string, bool) error { return nil }
			return d.Set(context.Background(), lanSwitch, true)
		}},
		{"command fails", func(d *deviceClient) error {
			d.setLocal = func(context.Context, Switch, string, bool) error { return errNoReply }
			return d.Set(context.Background(), lanSwitch, true)
		}},
		{"command never answers", func(d *deviceClient) error {
			d.setLocal = hangLANSet
			return d.Set(context.Background(), lanSwitch, true)
		}},
		{"command with no usable key", func(d *deviceClient) error {
			return d.Set(context.Background(), noKey, true)
		}},
		{"status works", func(d *deviceClient) error {
			d.readLocal = func(context.Context, Switch, string) (bool, string, error) { return true, "1", nil }
			_, err := d.reach(context.Background(), lanSwitch)
			return err
		}},
		{"status fails", func(d *deviceClient) error {
			d.readLocal = func(context.Context, Switch, string) (bool, string, error) { return false, "", errNoReply }
			_, err := d.reach(context.Background(), lanSwitch)
			return err
		}},
		{"status never answers", func(d *deviceClient) error {
			d.readLocal = hangLAN
			_, err := d.reach(context.Background(), lanSwitch)
			return err
		}},
		{"status with no usable key", func(d *deviceClient) error {
			_, err := d.reach(context.Background(), noKey)
			return err
		}},
		{"status of every switch", func(d *deviceClient) error {
			d.readLocal = func(context.Context, Switch, string) (bool, string, error) { return false, "", errNoReply }
			got := d.States(context.Background(), []Switch{lanSwitch, noKey})
			if len(got) != 2 || got["a"].Err == nil {
				return fmt.Errorf("states %#v", got)
			}
			return nil
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake, d := newTuyaFake(t)
			_ = tc.run(d)
			if fake.contacted() != 0 {
				t.Fatalf("the cloud was contacted %d times", fake.contacted())
			}
		})
	}
}

func TestCommandFailureReturnsTheLANReasonSoTheSequenceCanSkip(t *testing.T) {
	_, d := newTuyaFake(t)
	d.setLocal = func(context.Context, Switch, string, bool) error { return errNoReply }
	err := d.Set(context.Background(), lanSwitch, true)
	if err == nil || !strings.Contains(err.Error(), "no reply") {
		t.Fatalf("err %v", err)
	}
}

func TestCommandRefusesASwitchWithNoUsableKey(t *testing.T) {
	_, d := newTuyaFake(t)
	d.setLocal = func(context.Context, Switch, string, bool) error {
		t.Error("sent a command with no usable key")
		return nil
	}
	sw := lanSwitch
	sw.IP = ""
	err := d.Set(context.Background(), sw, true)
	if err == nil || !strings.Contains(err.Error(), "local key or address") {
		t.Fatalf("err %v", err)
	}
}

// A switch that takes the connection and never answers is cut off at its budget
// instead of holding the sequence.
func TestSwitchThatNeverAnswersIsCutOffAtItsBudget(t *testing.T) {
	shortBudgets(t)
	_, d := newTuyaFake(t)
	d.setLocal = hangLANSet
	d.readLocal = hangLAN
	start := time.Now()
	if err := d.Set(context.Background(), lanSwitch, true); err == nil {
		t.Fatal("command to a silent switch succeeded")
	}
	if _, err := d.reach(context.Background(), lanSwitch); err == nil {
		t.Fatal("read of a silent switch succeeded")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("took %v", took)
	}
}

func TestCommandGoesOverTheLANWithTheDefaultDataPoint(t *testing.T) {
	_, d := newTuyaFake(t)
	var local []string
	d.setLocal = func(_ context.Context, _ Switch, dp string, on bool) error {
		local = append(local, fmt.Sprintf("dp%s=%v", dp, on))
		return nil
	}
	if err := d.Set(context.Background(), lanSwitch, false); err != nil {
		t.Fatal(err)
	}
	// No data point is known yet, so none is passed and localSet defaults to 1.
	if len(local) != 1 || local[0] != "dp=false" {
		t.Fatalf("local commands %v", local)
	}
}

// The data point comes from the LAN reads, not from the cloud.
func TestCommandUsesTheDataPointTheLANReadLearned(t *testing.T) {
	_, d := newTuyaFake(t)
	var got []string
	d.setLocal = func(_ context.Context, _ Switch, dp string, _ bool) error {
		got = append(got, dp)
		return nil
	}
	if err := d.Set(context.Background(), lanSwitch, true); err != nil {
		t.Fatal(err)
	}
	var hints []string
	d.readLocal = func(_ context.Context, _ Switch, hint string) (bool, string, error) {
		hints = append(hints, hint)
		return true, "20", nil
	}
	if _, err := d.reach(context.Background(), lanSwitch); err != nil {
		t.Fatal(err)
	}
	if err := d.Set(context.Background(), lanSwitch, false); err != nil {
		t.Fatal(err)
	}
	// The next read starts from the data point it learned.
	if _, err := d.reach(context.Background(), lanSwitch); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "" || got[1] != "20" {
		t.Fatalf("data points sent %q", got)
	}
	if len(hints) != 2 || hints[0] != "" || hints[1] != "20" {
		t.Fatalf("read hints %q", hints)
	}
	// A different device does not inherit it.
	if d.cachedDP("other-device") != "" {
		t.Fatal("data point leaked to another device")
	}
}

// The configuration page's connection check is the one place the cloud is read.
// It tries the LAN, then the cloud, and reports each on its own.
func TestConnectionCheckTriesTheLANThenTheCloud(t *testing.T) {
	fake, d := newTuyaFake(t)
	d.readLocal = func(context.Context, Switch, string) (bool, string, error) { return true, "1", nil }
	got := d.checkPaths(context.Background(), lanSwitch)
	if !got.Local.Answered() || !got.Cloud.Answered() {
		t.Fatalf("local %+v cloud %+v", got.Local, got.Cloud)
	}
	if fake.contacted() == 0 {
		t.Fatal("the cloud was not tried")
	}
}

func TestConnectionCheckGivesTheCloudItsOwnTime(t *testing.T) {
	shortBudgets(t)
	_, d := newTuyaFake(t)
	d.readLocal = hangLAN
	got := d.checkPaths(context.Background(), lanSwitch)
	if got.Local.Err == nil || got.Local.Answered() {
		t.Fatalf("local %+v", got.Local)
	}
	if !got.Cloud.Answered() {
		t.Fatalf("cloud %+v", got.Cloud)
	}
}

// A lapsed Tuya project must not make a switch that works on the LAN look broken.
func TestConnectionCheckStillPassesOnTheLANWhenTheProjectHasLapsed(t *testing.T) {
	fake, d := newTuyaFake(t)
	fake.lapsed = true
	d.readLocal = func(context.Context, Switch, string) (bool, string, error) { return true, "1", nil }
	got := d.checkPaths(context.Background(), lanSwitch)
	if !got.Local.Answered() || got.Cloud.Err == nil || !strings.Contains(got.Cloud.Err.Error(), "expired") {
		t.Fatalf("local %+v cloud %+v", got.Local, got.Cloud)
	}
	ok, text := describeReach(got)
	if !ok || !strings.HasPrefix(text, "Reachable on the local network") {
		t.Fatalf("describe %v %q", ok, text)
	}
}
