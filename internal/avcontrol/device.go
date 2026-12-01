package avcontrol

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"
)

// Reading is one switch, as that switch reported it. Err is set when the
// switch could not be read; On is then meaningless.
type Reading struct {
	On  bool
	Err error
}

// Commander talks to the switches. Tests substitute a fake; the server uses
// the LAN client and falls back to the Tuya cloud.
type Commander interface {
	Set(ctx context.Context, sw Switch, on bool) error
	States(ctx context.Context, switches []Switch) map[string]Reading
	Use(*File)
}

type deviceClient struct {
	cloud *cloudClient
	mu    sync.Mutex
	file  *File
	dps   map[string]string
}

func newDeviceClient() *deviceClient {
	return &deviceClient{
		cloud: newCloudClient(),
		dps:   map[string]string{},
	}
}

func (d *deviceClient) Use(file *File) {
	d.mu.Lock()
	d.file = file
	d.mu.Unlock()
	if file != nil {
		d.cloud.configure(file.Developer)
	}
}

func (d *deviceClient) preferLocal() (bool, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.file == nil {
		return false, true
	}
	return d.file.Control.PreferLocal, d.file.Control.CloudFallback
}

func (d *deviceClient) Set(ctx context.Context, sw Switch, on bool) error {
	preferLocal, cloudFallback := d.preferLocal()
	if preferLocal && localReady(sw) {
		err := localSet(ctx, sw, d.dp(ctx, sw), on)
		if err == nil {
			log.Printf("av control: %s %s via local", sw.ID, onOff(on))
			return nil
		}
		if !cloudFallback {
			return err
		}
		log.Printf("av control: %s local failed (%v); trying cloud", sw.ID, err)
	} else if preferLocal && !cloudFallback {
		return fmt.Errorf("%s has no usable local key", sw.ID)
	}
	if err := d.cloud.Set(ctx, sw.DeviceID, on); err != nil {
		return err
	}
	log.Printf("av control: %s %s via cloud", sw.ID, onOff(on))
	return nil
}

func (d *deviceClient) States(ctx context.Context, switches []Switch) map[string]Reading {
	out := make(map[string]Reading, len(switches))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, sw := range switches {
		wg.Add(1)
		go func(sw Switch) {
			defer wg.Done()
			defer func() {
				if recovered := recover(); recovered != nil {
					log.Printf("av control: %s status read recovered: %v", sw.ID, recovered)
					mu.Lock()
					out[sw.ID] = Reading{Err: fmt.Errorf("internal error")}
					mu.Unlock()
				}
			}()
			on, err := d.readOne(ctx, sw)
			mu.Lock()
			out[sw.ID] = Reading{On: on, Err: err}
			mu.Unlock()
		}(sw)
	}
	wg.Wait()
	return out
}

func (d *deviceClient) readOne(ctx context.Context, sw Switch) (bool, error) {
	on, _, err := d.reach(ctx, sw)
	return on, err
}

// Attempt is one path to a switch, the LAN or the Tuya cloud, as the connection
// check saw it. Skip says why the path was not tried. Err is set when the path
// was tried and did not answer. Neither set means the path answered.
type Attempt struct {
	Skip string
	Err  error
}

// Answered reports whether this path was tried and answered.
func (a Attempt) Answered() bool {
	return a.Skip == "" && a.Err == nil
}

// describe says what happened on this path, in words for the page.
func (a Attempt) describe() string {
	switch {
	case a.Skip != "":
		return "skipped (" + a.Skip + ")"
	case a.Err != nil:
		return "not reachable (" + shortErr(a.Err) + ")"
	default:
		return "reachable"
	}
}

// Reach is one switch as a connection check saw it, with the LAN and the Tuya
// cloud reported separately. Unsplit is set when the reader could not say which
// path answered; Err then holds the failure, if any.
type Reach struct {
	On      bool
	Local   Attempt
	Cloud   Attempt
	Unsplit bool
	Err     error
}

// Probe reads switches with the given file and reports each path separately.
// It uses a separate client, so the controller's saved credentials stay put,
// and it never sends a power command.
func (d *deviceClient) Probe(ctx context.Context, file *File, switches []Switch) map[string]Reach {
	fresh := newDeviceClient()
	fresh.Use(file)
	out := make(map[string]Reach, len(switches))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, sw := range switches {
		wg.Add(1)
		go func(sw Switch) {
			defer wg.Done()
			defer func() {
				if recovered := recover(); recovered != nil {
					log.Printf("av control: %s probe recovered: %v", sw.ID, recovered)
					mu.Lock()
					out[sw.ID] = Reach{Unsplit: true, Err: fmt.Errorf("internal error")}
					mu.Unlock()
				}
			}()
			reach := fresh.checkPaths(ctx, sw)
			mu.Lock()
			out[sw.ID] = reach
			mu.Unlock()
		}(sw)
	}
	wg.Wait()
	return out
}

// checkPaths tries the LAN and the Tuya cloud separately, so the report can say
// which one answered. It does not stop after the LAN answers, and it skips the
// cloud only when the saved settings would never use it (prefer_local on and
// cloud_fallback off). It only reads; it never sends a power command.
func (d *deviceClient) checkPaths(ctx context.Context, sw Switch) Reach {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	preferLocal, cloudFallback := d.preferLocal()
	var out Reach
	if localReady(sw) {
		on, err := localRead(ctx, sw, d.cachedDP(sw.ID))
		out.Local = Attempt{Err: err}
		if err == nil {
			out.On = on
		}
	} else {
		out.Local = Attempt{Skip: "no usable local key or address"}
	}
	switch {
	case preferLocal && !cloudFallback:
		out.Cloud = Attempt{Skip: "cloud fallback is off"}
	case !d.cloud.ready():
		out.Cloud = Attempt{Skip: "Tuya cloud is not configured"}
	default:
		on, err := d.cloud.readSwitch(ctx, sw.DeviceID)
		out.Cloud = Attempt{Err: err}
		if err == nil && !out.Local.Answered() {
			out.On = on
		}
	}
	return out
}

func (d *deviceClient) reach(ctx context.Context, sw Switch) (bool, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	preferLocal, cloudFallback := d.preferLocal()
	dp := d.cachedDP(sw.ID)
	var localErr error
	if preferLocal && localReady(sw) {
		on, err := localRead(ctx, sw, dp)
		if err == nil {
			return on, "local", nil
		}
		localErr = err
		if !cloudFallback {
			return false, "", err
		}
	} else if preferLocal && !cloudFallback {
		return false, "", fmt.Errorf("no usable local key")
	} else if preferLocal {
		localErr = fmt.Errorf("no usable local key")
	}
	on, err := d.cloud.readSwitch(ctx, sw.DeviceID)
	if err != nil && localErr != nil {
		return false, "", fmt.Errorf("local: %s; cloud: %s", shortErr(localErr), cloudReason(err))
	}
	if err != nil {
		return false, "", err
	}
	return on, "cloud", nil
}

func (d *deviceClient) dp(ctx context.Context, sw Switch) string {
	if dp := d.cachedDP(sw.ID); dp != "" {
		return dp
	}
	code := ""
	if d.cloud.ready() {
		if discovered, err := d.cloud.switchCode(ctx, sw.DeviceID); err == nil {
			code = discovered
		}
	}
	dp := dpForCode(code)
	d.mu.Lock()
	d.dps[sw.ID] = dp
	d.mu.Unlock()
	return dp
}

func (d *deviceClient) cachedDP(id string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dps[id]
}

func dpForCode(code string) string {
	switch code {
	case "switch_led", "led_switch":
		return "20"
	case "switch_2":
		return "2"
	case "switch_3":
		return "3"
	case "switch_4":
		return "4"
	default:
		return "1"
	}
}

func cloudReason(err error) string {
	msg := shortErr(err)
	if msg == "tuya cloud is not configured" {
		return "not configured"
	}
	return strings.TrimPrefix(msg, "tuya cloud: ")
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}
