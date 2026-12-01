package avcontrol

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAsBoolReadsTheShapesTuyaUses(t *testing.T) {
	for _, tc := range []struct {
		in       any
		on, good bool
	}{
		{true, true, true}, {false, false, true},
		{float64(1), true, true}, {float64(0), false, true},
		{"true", true, true}, {" ON ", true, true}, {"1", true, true},
		{"false", false, true}, {"off", false, true}, {"0", false, true},
		{"maybe", false, false}, {nil, false, false}, {[]int{1}, false, false},
	} {
		on, good := asBool(tc.in)
		if on != tc.on || good != tc.good {
			t.Errorf("asBool(%#v) = %v,%v want %v,%v", tc.in, on, good, tc.on, tc.good)
		}
	}
}

func TestChooseSwitchPrefersTheUsualCodes(t *testing.T) {
	type fn = struct {
		Code string `json:"code"`
		Type string `json:"type"`
	}
	for _, tc := range []struct {
		name string
		in   []fn
		want string
	}{
		{"none", nil, ""},
		{"nothing switch-like", []fn{{"countdown_1", "Integer"}}, ""},
		{"usual code", []fn{{"countdown_1", "Integer"}, {"switch_1", "Boolean"}}, "switch_1"},
		{"preferred over another switch", []fn{{"switch_usb1", "Boolean"}, {"switch", "Boolean"}}, "switch"},
		{"another boolean switch", []fn{{"switch_usb1", "Boolean"}}, "switch_usb1"},
		{"blank code ignored", []fn{{"  ", "Boolean"}, {"switch_led", "Boolean"}}, "switch_led"},
	} {
		if got := chooseSwitch(tc.in); got != tc.want {
			t.Errorf("%s: %q want %q", tc.name, got, tc.want)
		}
	}
}

func TestDevicePagesParseEachShapeTheCloudReturns(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		count     int
		more      bool
		last      string
	}{
		{"empty", ``, 0, false, ""},
		{"null", `null`, 0, false, ""},
		{"bare list", `[{"id":"a"},{"id":"b"}]`, 2, false, ""},
		{"devices", `{"devices":[{"id":"a"}],"has_more":true,"last_row_key":"k"}`, 1, true, "k"},
		{"list", `{"list":[{"id":"a"},{"id":"b"}]}`, 2, false, ""},
		{"single device", `{"device":{"id":"a"}}`, 1, false, ""},
		{"nothing in it", `{}`, 0, false, ""},
	} {
		list, info, err := parseDevicePage(json.RawMessage(tc.raw))
		if err != nil || len(list) != tc.count || info.HasMore != tc.more || info.LastRowKey != tc.last {
			t.Errorf("%s: %d devices more=%v last=%q err=%v", tc.name, len(list), info.HasMore, info.LastRowKey, err)
		}
	}
	if _, _, err := parseDevicePage(json.RawMessage(`[1,2`)); err == nil {
		t.Error("broken list accepted")
	}
	if _, _, err := parseDevicePage(json.RawMessage(`{"devices":5}`)); err == nil {
		t.Error("wrong shape accepted")
	}
	if dev, err := parseOneDevice(json.RawMessage(`{"id":"x","local_key":"k"}`)); err != nil || dev.identity() != "x" || dev.LocalKey != "k" {
		t.Errorf("one bare device: %+v %v", dev, err)
	}
	if dev, err := parseOneDevice(json.RawMessage(`{"devices":[{"device_id":"y"}]}`)); err != nil || dev.identity() != "y" {
		t.Errorf("one wrapped device: %+v %v", dev, err)
	}
	if _, err := parseOneDevice(json.RawMessage(`"text"`)); err == nil {
		t.Error("a string parsed as a device")
	}
}

// listingCloud answers the device-listing endpoints from a table of path to
// reply, and records every GET it was asked for.
type listingCloud struct {
	mu      sync.Mutex
	replies map[string]string
	seen    []string
	server  *httptest.Server
}

func newListingCloud(t *testing.T, replies map[string]string) (*listingCloud, *cloudClient) {
	t.Helper()
	l := &listingCloud{replies: replies}
	l.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l.mu.Lock()
		l.seen = append(l.seen, r.URL.RequestURI())
		reply, ok := l.replies[r.URL.Path]
		l.mu.Unlock()
		if r.Method != http.MethodGet {
			t.Errorf("cloud client sent %s %s", r.Method, r.URL.Path)
		}
		if r.URL.Path == "/v1.0/token" {
			_, _ = io.WriteString(w, `{"success":true,"result":{"access_token":"tok","expire_time":7200}}`)
			return
		}
		if !ok {
			_, _ = io.WriteString(w, `{"success":false,"code":1108,"msg":"uri path invalid"}`)
			return
		}
		_, _ = io.WriteString(w, `{"success":true,"result":`+reply+`}`)
	}))
	t.Cleanup(l.server.Close)
	client := newCloudClient()
	client.http = l.server.Client()
	client.now = func() time.Time { return time.UnixMilli(1000) }
	client.configure(Developer{AccessID: "id", AccessSecret: "secret", Endpoint: l.server.URL})
	return l, client
}

func (l *listingCloud) requests() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.seen...)
}

func TestListingFillsAMissingKeyFromTheDeviceRecord(t *testing.T) {
	_, client := newListingCloud(t, map[string]string{
		"/v1.0/iot-01/associated-users/devices": `{"devices":[{"id":"a","name":"Alpha"},{"id":"b","name":"Beta","local_key":"bkey"}]}`,
		"/v1.0/devices/a":                       `{"id":"a","local_key":"akey","product_name":"Plug"}`,
	})
	got, err := client.devices(context.Background())
	if err != nil || len(got) != 2 {
		t.Fatalf("devices %+v err %v", got, err)
	}
	if got[0].LocalKey != "akey" || got[0].Product != "Plug" || got[0].Name != "Alpha" {
		t.Fatalf("first %+v", got[0])
	}
	if got[1].LocalKey != "bkey" {
		t.Fatalf("second %+v", got[1])
	}
}

func TestListingFallsBackToTheOtherDetailEndpointAndTheOwnersList(t *testing.T) {
	l, client := newListingCloud(t, map[string]string{
		"/v1.0/iot-01/associated-users/devices": `[{"id":"a","uid":"u1"}]`,
		// /v1.0/devices/a is unknown, so detail fails; the owner's list has the key.
		"/v1.0/users/u1/devices": `[{"id":"a","name":"From owner","local_key":"okey"}]`,
	})
	got, err := client.devices(context.Background())
	if err != nil || len(got) != 1 || got[0].LocalKey != "okey" || got[0].Name != "From owner" {
		t.Fatalf("devices %+v err %v", got, err)
	}
	var triedNewDetail bool
	for _, r := range l.requests() {
		if strings.HasPrefix(r, "/v1.1/iot-03/devices/a") {
			triedNewDetail = true
		}
	}
	if !triedNewDetail {
		t.Fatalf("second detail endpoint never tried: %v", l.requests())
	}
}

func TestListingUsesThePagedListWhenTheAssociatedListIsEmpty(t *testing.T) {
	_, client := newListingCloud(t, map[string]string{
		"/v1.0/iot-01/associated-users/devices": `{"devices":[]}`,
		"/v1.0/devices":                         `[{"id":"p","local_key":"pkey"}]`,
	})
	got, err := client.devices(context.Background())
	if err != nil || len(got) != 1 || got[0].identity() != "p" {
		t.Fatalf("devices %+v err %v", got, err)
	}
}

func TestListingFailsWhenNeitherListWorks(t *testing.T) {
	_, client := newListingCloud(t, map[string]string{})
	if got, err := client.devices(context.Background()); err == nil {
		t.Fatalf("listed %+v from a cloud that rejects everything", got)
	}
}

func TestListingFollowsPagesAndStopsOnARepeatedKey(t *testing.T) {
	var mu sync.Mutex
	pages := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1.0/token" {
			_, _ = io.WriteString(w, `{"success":true,"result":{"access_token":"tok","expire_time":7200}}`)
			return
		}
		mu.Lock()
		pages++
		n := pages
		mu.Unlock()
		// Every page claims there is more, always with the same key: a broken
		// cloud must not make the scan loop forever.
		_, _ = io.WriteString(w, `{"success":true,"result":{"devices":[{"id":"d`+string(rune('0'+n))+`","local_key":"k"}],"has_more":true,"last_row_key":"same"}}`)
	}))
	defer server.Close()
	client := newCloudClient()
	client.http = server.Client()
	client.configure(Developer{AccessID: "id", AccessSecret: "secret", Endpoint: server.URL})
	got, err := client.devices(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if pages > 3 || len(got) != pages {
		t.Fatalf("pages %d devices %d", pages, len(got))
	}
}

func TestStatusAcceptsBothCloudShapes(t *testing.T) {
	_, client := newListingCloud(t, map[string]string{
		"/v1.0/devices/a/status": `[{"code":"switch_1","value":true}]`,
		"/v1.0/devices/b/status": `{"status":[{"code":"switch_1","value":false}]}`,
		"/v1.0/devices/c/status": `"nonsense"`,
	})
	for id, want := range map[string]int{"a": 1, "b": 1} {
		items, err := client.status(context.Background(), id)
		if err != nil || len(items) != want {
			t.Fatalf("%s: %+v %v", id, items, err)
		}
	}
	if _, err := client.status(context.Background(), "c"); err == nil {
		t.Fatal("a nonsense status was accepted")
	}
}
