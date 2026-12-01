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
// the LAN client. Power commands and status reads never go through the Tuya
// cloud, which may have lapsed. Only the configuration page uses the cloud.
type Commander interface {
	Set(ctx context.Context, sw Switch, on bool) error
	States(ctx context.Context, switches []Switch) map[string]Reading
	Use(*File)
}

// Each path the configuration page checks, the LAN and the Tuya cloud, gets its
// own time budget. They must not share one: an unplugged switch can use all of
// a shared budget on the LAN and leave the cloud no time.
var (
	readBudget     = 8 * time.Second
	localSetBudget = 10 * time.Second
)

type deviceClient struct {
	cloud *cloudClient
	mu    sync.Mutex
	dps   map[string]string

	// The LAN calls are fields so tests can stand in for a switch.
	readLocal func(ctx context.Context, sw Switch, hint string) (bool, string, error)
	setLocal  func(ctx context.Context, sw Switch, dp string, on bool) error
}

func newDeviceClient() *deviceClient {
	return &deviceClient{
		cloud:     newCloudClient(),
		dps:       map[string]string{},
		readLocal: localRead,
		setLocal:  localSet,
	}
}

func (d *deviceClient) Use(file *File) {
	if file != nil {
		d.cloud.configure(file.Developer)
	}
}

// Set switches one switch over the LAN. It never contacts the Tuya cloud: that
// service may have lapsed, and a failed call would only cost time. A switch
// that cannot be reached returns an error and the sequence skips it.
func (d *deviceClient) Set(ctx context.Context, sw Switch, on bool) error {
	if !localReady(sw) {
		return fmt.Errorf("%s has no usable local key or address", sw.ID)
	}
	// The data point comes from earlier LAN reads, and point 1 is the default.
	localCtx, cancel := context.WithTimeout(ctx, localSetBudget)
	defer cancel()
	if err := d.setLocal(localCtx, sw, d.cachedDP(sw.DeviceID), on); err != nil {
		return err
	}
	log.Printf("av control: %s %s via local", sw.ID, onOff(on))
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
	return d.reach(ctx, sw)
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

// checkPaths tries the LAN first and then the Tuya cloud, so the report can say
// which one answered. It does not stop after the LAN answers. prefer_local and
// cloud_fallback decide how a power command is sent, not what this check
// reports, so it ignores both. It skips a path only when that path cannot be
// tried at all (no usable local key or address, or no cloud credentials). It
// only reads; it never sends a power command. This is the one place the cloud
// is read, and it runs from the configuration page, not from the on/off path.
func (d *deviceClient) checkPaths(ctx context.Context, sw Switch) Reach {
	var out Reach
	if localReady(sw) {
		localCtx, cancel := context.WithTimeout(ctx, readBudget)
		on, _, err := d.readLocal(localCtx, sw, d.cachedDP(sw.DeviceID))
		cancel()
		out.Local = Attempt{Err: err}
		if err == nil {
			out.On = on
		}
	} else {
		out.Local = Attempt{Skip: "no usable local key or address"}
	}
	if !d.cloud.ready() {
		out.Cloud = Attempt{Skip: "Tuya cloud is not configured"}
		return out
	}
	cloudCtx, cancel := context.WithTimeout(ctx, readBudget)
	on, err := d.cloud.readSwitch(cloudCtx, sw.DeviceID)
	cancel()
	out.Cloud = Attempt{Err: err}
	if err == nil && !out.Local.Answered() {
		out.On = on
	}
	return out
}

// reach reads one switch's state over the LAN, and only the LAN.
func (d *deviceClient) reach(ctx context.Context, sw Switch) (bool, error) {
	if !localReady(sw) {
		return false, fmt.Errorf("no usable local key or address")
	}
	localCtx, cancel := context.WithTimeout(ctx, readBudget)
	defer cancel()
	on, dp, err := d.readLocal(localCtx, sw, d.cachedDP(sw.DeviceID))
	if err != nil {
		return false, err
	}
	d.rememberDP(sw.DeviceID, dp)
	return on, nil
}

// cachedDP is the data point a switch's LAN reads last answered on, or "" when
// none has been seen yet. It is keyed by the Tuya device id, so replacing the
// hardware behind a switch name starts fresh.
func (d *deviceClient) cachedDP(deviceID string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dps[deviceID]
}

func (d *deviceClient) rememberDP(deviceID, dp string) {
	if deviceID == "" || dp == "" {
		return
	}
	d.mu.Lock()
	d.dps[deviceID] = dp
	d.mu.Unlock()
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
