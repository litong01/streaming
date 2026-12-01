package avcontrol

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeLAN is a Tuya switch on the LAN, speaking protocol 3.3 or 3.4 as the
// client's own code understands them. It checks what the client sends (the key,
// the framing, the integrity field) and answers like a switch would. It proves
// the client is self-consistent and stays that way; it cannot prove a real
// switch accepts the same bytes.
type fakeLAN struct {
	t       *testing.T
	ln      net.Listener
	version string
	key     []byte
	done    chan struct{}

	mu            sync.Mutex
	dps           map[string]any
	applied       []map[string]any
	connections   int
	hang          bool // accept and never answer
	rejectControl bool // answer every command with "json obj data unvalid"
	rejectQuery   bool // 3.4 only: refuse the new query so the old one is used
	oldQuerySeen  bool
}

const lanKey = "0123456789abcdef"

// startFakeLAN starts a switch and returns it with a Switch entry that points
// the real client at it.
func startFakeLAN(t *testing.T, version string, dps map[string]any) (*fakeLAN, Switch) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeLAN{t: t, ln: ln, version: version, key: []byte(lanKey), dps: dps, done: make(chan struct{})}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	oldPort := tuyaPort
	tuyaPort = port
	learnedProtocol.Delete("127.0.0.1")
	t.Cleanup(func() {
		close(f.done)
		_ = ln.Close()
		tuyaPort = oldPort
		learnedProtocol.Delete("127.0.0.1")
	})
	go f.accept()
	return f, Switch{ID: "a", Label: "Alpha", DeviceID: "dev-a", IP: "127.0.0.1", LocalKey: lanKey, Protocol: version}
}

func (f *fakeLAN) accept() {
	for {
		conn, err := f.ln.Accept()
		if err != nil {
			return
		}
		f.mu.Lock()
		f.connections++
		hang := f.hang
		f.mu.Unlock()
		go func() {
			defer conn.Close()
			if hang {
				<-f.done
				return
			}
			switch f.version {
			case "3.4":
				f.serve34(conn)
			default:
				f.serve33(conn)
			}
		}()
	}
}

func (f *fakeLAN) state() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]any{}
	for k, v := range f.dps {
		out[k] = v
	}
	return out
}

func (f *fakeLAN) appliedCommands() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.applied...)
}

func (f *fakeLAN) connectionCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connections
}

func (f *fakeLAN) apply(dps map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	copyOf := map[string]any{}
	for k, v := range dps {
		f.dps[k] = v
		copyOf[k] = v
	}
	f.applied = append(f.applied, copyOf)
}

// answer decides the JSON reply to one command. ok is false for a command this
// switch does not understand, and the connection is then dropped.
func (f *fakeLAN) answer(cmd uint32, plain []byte) ([]byte, bool) {
	f.mu.Lock()
	reject := f.rejectControl
	rejectQuery := f.rejectQuery
	f.mu.Unlock()
	body := jsonObject(plain)
	switch cmd {
	case cmdQuery, cmdQueryNew:
		if cmd == cmdQueryNew && rejectQuery {
			return []byte(`{"Error":"json obj data unvalid"}`), true
		}
		out, _ := json.Marshal(map[string]any{"dps": f.state()})
		return out, true
	case cmdControl, cmdControlNew:
		if reject {
			return []byte(`{"Error":"json obj data unvalid"}`), true
		}
		var sent struct {
			DPS  map[string]any `json:"dps"`
			Data struct {
				DPS map[string]any `json:"dps"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &sent); err != nil {
			return nil, false
		}
		if len(sent.Data.DPS) > 0 {
			f.apply(sent.Data.DPS)
		} else if len(sent.DPS) > 0 {
			// The older query asks for a data point with a null value, which
			// reads it and changes nothing.
			asked := map[string]any{}
			for k, v := range sent.DPS {
				if v != nil {
					asked[k] = v
				}
			}
			if len(asked) == 0 {
				f.mu.Lock()
				f.oldQuerySeen = true
				f.mu.Unlock()
				out, _ := json.Marshal(map[string]any{"dps": f.state()})
				return out, true
			}
			f.apply(asked)
		}
		out, _ := json.Marshal(map[string]any{"dps": f.state()})
		return out, true
	}
	return nil, false
}

func readClientFrame(conn net.Conn) (header, rest []byte, err error) {
	header = make([]byte, 16)
	if _, err = io.ReadFull(conn, header); err != nil {
		return nil, nil, err
	}
	if binary.BigEndian.Uint32(header[0:4]) != tuyaPrefix {
		return nil, nil, io.ErrUnexpectedEOF
	}
	length := int(binary.BigEndian.Uint32(header[12:16]))
	if length < 8 || length > 8192 {
		return nil, nil, io.ErrUnexpectedEOF
	}
	rest = make([]byte, length)
	_, err = io.ReadFull(conn, rest)
	return header, rest, err
}

// serve33 speaks protocol 3.3: no handshake, one AES key, a CRC footer.
func (f *fakeLAN) serve33(conn net.Conn) {
	for {
		header, rest, err := readClientFrame(conn)
		if err != nil || len(rest) < 8 {
			return
		}
		seq := binary.BigEndian.Uint32(header[4:8])
		cmd := binary.BigEndian.Uint32(header[8:12])
		payload := rest[:len(rest)-8]
		// A control frame carries the version text in the clear ahead of the
		// ciphertext. A query frame does not.
		if cmd == cmdControl && bytes.HasPrefix(payload, []byte("3.3")) && len(payload) > 15 {
			payload = payload[15:]
		}
		plain, err := decryptECB(f.key, payload)
		if err != nil {
			return // a wrong key or another protocol: hang up
		}
		reply, ok := f.answer(cmd, plain)
		if !ok {
			return
		}
		enc, err := encryptECB(f.key, reply)
		if err != nil {
			return
		}
		body := append(make([]byte, 4), enc...) // 4-byte return code
		if _, err := conn.Write(packFrame(seq, cmd, f.key, body, false)); err != nil {
			return
		}
	}
}

// serve34 speaks protocol 3.4: a key handshake first, then a per-connection
// session key, with an HMAC on every frame.
func (f *fakeLAN) serve34(conn net.Conn) {
	var session []byte
	remote := []byte("abcdefghijklmnop") // must not start with "3.", see stripVersion
	for {
		header, rest, err := readClientFrame(conn)
		if err != nil || len(rest) < 36 {
			return
		}
		seq := binary.BigEndian.Uint32(header[4:8])
		cmd := binary.BigEndian.Uint32(header[8:12])
		payload := rest[:len(rest)-36]
		key := f.key
		if session != nil {
			key = session
		}
		// The integrity field covers the header and the encrypted payload.
		want := hmacSHA256(key, append(append([]byte(nil), header...), payload...))
		if !bytes.Equal(want, rest[len(rest)-36:len(rest)-4]) {
			if session != nil {
				f.t.Errorf("3.4 frame (cmd %d) arrived with a bad integrity field", cmd)
			}
			return
		}
		plain, err := decryptECB(key, payload)
		if err != nil {
			return
		}
		var replyPlain []byte
		replyKey := key
		switch cmd {
		case cmdKeyStart:
			if len(plain) != 16 {
				return
			}
			nonce := plain
			handshake := append(append([]byte(nil), remote...), hmacSHA256(f.key, nonce)...)
			// The session key is the two nonces XORed, encrypted with the real key.
			mixed := make([]byte, 16)
			for i := range mixed {
				mixed[i] = nonce[i] ^ remote[i]
			}
			next, err := encryptECBNoPad(f.key, mixed)
			if err != nil {
				return
			}
			enc, err := encryptECB(f.key, handshake)
			if err != nil {
				return
			}
			body := append(make([]byte, 4), enc...)
			if _, err := conn.Write(packFrame(seq, cmdKeyReply, f.key, body, true)); err != nil {
				return
			}
			// The switch switches keys once the client has proved it holds the real one.
			if !f.awaitFinish(conn, nonce, remote) {
				return
			}
			session = next
			continue
		default:
			if bytes.HasPrefix(plain, []byte("3.4")) && len(plain) > 15 {
				plain = plain[15:]
			}
			reply, ok := f.answer(cmd, plain)
			if !ok {
				return
			}
			replyPlain = reply
		}
		enc, err := encryptECB(replyKey, replyPlain)
		if err != nil {
			return
		}
		body := append(make([]byte, 4), enc...)
		if _, err := conn.Write(packFrame(seq, cmd, replyKey, body, true)); err != nil {
			return
		}
	}
}

// awaitFinish reads the client's key-finish frame and checks that it proves the
// client holds the real key and saw this switch's nonce.
func (f *fakeLAN) awaitFinish(conn net.Conn, nonce, remote []byte) bool {
	header, rest, err := readClientFrame(conn)
	if err != nil || len(rest) < 36 {
		return false
	}
	if binary.BigEndian.Uint32(header[8:12]) != cmdKeyFinish {
		return false
	}
	payload := rest[:len(rest)-36]
	plain, err := decryptECB(f.key, payload)
	if err != nil {
		return false
	}
	if !bytes.Equal(plain, hmacSHA256(f.key, remote)) {
		f.t.Errorf("key finish did not prove the switch's nonce")
		return false
	}
	return true
}

func lanContext(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	return context.WithTimeout(context.Background(), 5*time.Second)
}

// The real client against a fake switch, for each protocol: read the state,
// switch it on and off, and read it back.
func TestLANReadAndSwitchOverEachProtocol(t *testing.T) {
	for _, version := range []string{"3.3", "3.4"} {
		t.Run(version, func(t *testing.T) {
			dev, sw := startFakeLAN(t, version, map[string]any{"1": false})
			ctx, cancel := lanContext(t)
			defer cancel()

			on, dp, err := localRead(ctx, sw, "")
			if err != nil || on || dp != "1" {
				t.Fatalf("first read on=%v dp=%q err=%v", on, dp, err)
			}
			if err := localSet(ctx, sw, "", true); err != nil {
				t.Fatal(err)
			}
			if got := dev.state()["1"]; got != true {
				t.Fatalf("switch state after On is %v", got)
			}
			if on, _, err := localRead(ctx, sw, "1"); err != nil || !on {
				t.Fatalf("read after On on=%v err=%v", on, err)
			}
			if err := localSet(ctx, sw, "1", false); err != nil {
				t.Fatal(err)
			}
			if got := dev.state()["1"]; got != false {
				t.Fatalf("switch state after Off is %v", got)
			}
			if got := dev.appliedCommands(); len(got) != 2 {
				t.Fatalf("commands applied %v", got)
			}
		})
	}
}

// A plug whose on/off point is 20 is read and switched on 20, not on 1.
func TestLANSwitchOnDataPointTwenty(t *testing.T) {
	for _, version := range []string{"3.3", "3.4"} {
		t.Run(version, func(t *testing.T) {
			dev, sw := startFakeLAN(t, version, map[string]any{"20": true})
			ctx, cancel := lanContext(t)
			defer cancel()
			on, dp, err := localRead(ctx, sw, "")
			if err != nil || !on || dp != "20" {
				t.Fatalf("read on=%v dp=%q err=%v", on, dp, err)
			}
			if err := localSet(ctx, sw, dp, false); err != nil {
				t.Fatal(err)
			}
			if got := dev.state()["20"]; got != false {
				t.Fatalf("data point 20 is %v", got)
			}
			if _, has := dev.state()["1"]; has {
				t.Fatalf("data point 1 was written %v", dev.state())
			}
		})
	}
}

// A switch saved with the wrong protocol still works: the client tries the
// others, and remembers the one that answered.
func TestLANFindsTheRightProtocolAndRemembersIt(t *testing.T) {
	cases := []struct{ device, saved string }{{"3.3", "3.5"}, {"3.3", "3.4"}, {"3.4", "3.3"}, {"3.4", "3.5"}}
	for _, tc := range cases {
		t.Run("device "+tc.device+" saved as "+tc.saved, func(t *testing.T) {
			dev, sw := startFakeLAN(t, tc.device, map[string]any{"1": false})
			sw.Protocol = tc.saved
			ctx, cancel := lanContext(t)
			defer cancel()
			if _, _, err := localRead(ctx, sw, ""); err != nil {
				t.Fatalf("read with the wrong protocol saved: %v", err)
			}
			if got, _ := learnedProtocol.Load("127.0.0.1"); got != tc.device {
				t.Fatalf("remembered protocol %v, want %s", got, tc.device)
			}
			before := dev.connectionCount()
			if err := localSet(ctx, sw, "", true); err != nil {
				t.Fatal(err)
			}
			if used := dev.connectionCount() - before; used != 1 {
				t.Fatalf("the next command used %d connections, want 1 (no repeated guessing)", used)
			}
		})
	}
}

func TestLANWrongKeyFailsWithAnError(t *testing.T) {
	for _, version := range []string{"3.3", "3.4"} {
		t.Run(version, func(t *testing.T) {
			dev, sw := startFakeLAN(t, version, map[string]any{"1": false})
			sw.LocalKey = "ffffffffffffffff"
			ctx, cancel := lanContext(t)
			defer cancel()
			if _, _, err := localRead(ctx, sw, ""); err == nil {
				t.Fatal("read with the wrong key succeeded")
			}
			if err := localSet(ctx, sw, "", true); err == nil {
				t.Fatal("command with the wrong key succeeded")
			}
			if got := dev.appliedCommands(); len(got) != 0 {
				t.Fatalf("a wrong key changed the switch %v", got)
			}
		})
	}
}

// A switch that takes the connection and never answers is given up on when the
// caller's time is up, and does not hold the caller.
func TestLANSilentSwitchIsGivenUpOn(t *testing.T) {
	dev, sw := startFakeLAN(t, "3.3", map[string]any{"1": false})
	dev.mu.Lock()
	dev.hang = true
	dev.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, _, err := localRead(ctx, sw, ""); err == nil {
		t.Fatal("read of a silent switch succeeded")
	}
	if err := localSet(ctx, sw, "", true); err == nil {
		t.Fatal("command to a silent switch succeeded")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("gave up after %v", took)
	}
}

func TestLANUnreachableSwitchFailsFast(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	_ = ln.Close() // nothing listens there now
	old := tuyaPort
	tuyaPort = port
	t.Cleanup(func() { tuyaPort = old })
	learnedProtocol.Delete("127.0.0.1")
	sw := Switch{ID: "a", DeviceID: "dev-a", IP: "127.0.0.1", LocalKey: lanKey, Protocol: "3.4"}
	ctx, cancel := lanContext(t)
	defer cancel()
	start := time.Now()
	_, _, err = localRead(ctx, sw, "")
	if err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("err=%v after %v", err, time.Since(start))
	}
	// The error names each protocol tried, so the page can show a reason.
	for _, version := range []string{"3.4", "3.5", "3.3"} {
		if !strings.Contains(err.Error(), version+":") {
			t.Fatalf("error does not mention %s: %v", version, err)
		}
	}
}

func TestLANSwitchThatRejectsTheCommandIsAnError(t *testing.T) {
	dev, sw := startFakeLAN(t, "3.4", map[string]any{"1": false})
	dev.mu.Lock()
	dev.rejectControl = true
	dev.mu.Unlock()
	ctx, cancel := lanContext(t)
	defer cancel()
	err := localSet(ctx, sw, "", true)
	if err == nil || !strings.Contains(err.Error(), "rejected") {
		t.Fatalf("err %v", err)
	}
}

// A 3.4 switch that refuses the new query is asked the older way.
func TestLANOlderQueryShapeIsUsedWhenTheNewOneIsRefused(t *testing.T) {
	dev, sw := startFakeLAN(t, "3.4", map[string]any{"1": true})
	dev.mu.Lock()
	dev.rejectQuery = true
	dev.mu.Unlock()
	ctx, cancel := lanContext(t)
	defer cancel()
	on, dp, err := localRead(ctx, sw, "")
	if err != nil || !on || dp != "1" {
		t.Fatalf("read on=%v dp=%q err=%v", on, dp, err)
	}
	dev.mu.Lock()
	seen := dev.oldQuerySeen
	dev.mu.Unlock()
	if !seen {
		t.Fatal("the older query was never sent")
	}
	if got := dev.appliedCommands(); len(got) != 0 {
		t.Fatalf("a read changed the switch %v", got)
	}
}

// Reading never writes: a status read must not switch anything.
func TestLANReadNeverChangesTheSwitch(t *testing.T) {
	for _, version := range []string{"3.3", "3.4"} {
		t.Run(version, func(t *testing.T) {
			dev, sw := startFakeLAN(t, version, map[string]any{"1": true})
			ctx, cancel := lanContext(t)
			defer cancel()
			for i := 0; i < 3; i++ {
				if _, _, err := localRead(ctx, sw, ""); err != nil {
					t.Fatal(err)
				}
			}
			if got := dev.appliedCommands(); len(got) != 0 {
				t.Fatalf("reads changed the switch %v", got)
			}
		})
	}
}

// The whole path a button press takes, down to the wire: the device client
// reads the switch, learns which data point it uses, and switches that one.
func TestDeviceClientSwitchesTheDataPointItLearnedFromTheLAN(t *testing.T) {
	for _, version := range []string{"3.3", "3.4"} {
		t.Run(version, func(t *testing.T) {
			dev, sw := startFakeLAN(t, version, map[string]any{"20": false})
			d := newDeviceClient()
			ctx, cancel := lanContext(t)
			defer cancel()

			if on, err := d.reach(ctx, sw); err != nil || on {
				t.Fatalf("reach on=%v err=%v", on, err)
			}
			if got := d.cachedDP(sw.DeviceID); got != "20" {
				t.Fatalf("learned data point %q", got)
			}
			if err := d.Set(ctx, sw, true); err != nil {
				t.Fatal(err)
			}
			if got := dev.state()["20"]; got != true {
				t.Fatalf("data point 20 is %v", got)
			}
			if _, has := dev.state()["1"]; has {
				t.Fatalf("data point 1 was written %v", dev.state())
			}
			got := d.States(ctx, []Switch{sw})
			if got["a"].Err != nil || !got["a"].On {
				t.Fatalf("states %#v", got)
			}
		})
	}
}
