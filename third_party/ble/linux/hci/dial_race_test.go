//go:build linux

package hci

import (
	"context"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-ble/ble"
	"github.com/go-ble/ble/linux/hci/evt"
)

const (
	opDisconnect   = 0x0406
	opCreateConn   = 0x200D
	opCreateCancel = 0x200E
)

// fakeController stands in for the Bluetooth chip: every command written to it
// is passed to onCmd, which answers by queueing raw HCI events.
type fakeController struct {
	events chan []byte
	onCmd  func(f *fakeController, op int, params []byte)

	closeOnce sync.Once
	closed    chan struct{}
}

func (f *fakeController) Read(p []byte) (int, error) {
	select {
	case b := <-f.events:
		return copy(p, b), nil
	case <-f.closed:
		return 0, io.EOF
	}
}

func (f *fakeController) Write(p []byte) (int, error) {
	f.onCmd(f, int(p[1])|int(p[2])<<8, append([]byte(nil), p[4:]...))
	return len(p), nil
}

func (f *fakeController) Close() error {
	f.closeOnce.Do(func() { close(f.closed) })
	return nil
}

func (f *fakeController) status(op int, status byte) {
	f.events <- []byte{0x04, 0x0F, 4, status, 1, byte(op), byte(op >> 8)}
}

func (f *fakeController) complete(op int, status byte) {
	f.events <- []byte{0x04, 0x0E, 4, 1, byte(op), byte(op >> 8), status}
}

func (f *fakeController) connected(handle byte, addr string) {
	m, _ := net.ParseMAC(addr)
	f.events <- []byte{0x04, 0x3E, 19, 0x01, 0x00, handle, 0x00, roleMaster, 0x00,
		m[5], m[4], m[3], m[2], m[1], m[0], 0x18, 0, 0, 0, 0x48, 0, 0}
}

func newTestHCI(t *testing.T, onCmd func(f *fakeController, op int, params []byte)) (*HCI, *fakeController) {
	t.Helper()
	h, err := NewHCI()
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeController{events: make(chan []byte, 32), closed: make(chan struct{}), onCmd: onCmd}
	h.skt = f
	// Same handlers as Init, which needs a real adapter.
	h.evth[0x3E] = h.handleLEMeta
	h.evth[evt.CommandCompleteCode] = h.handleCommandComplete
	h.evth[evt.CommandStatusCode] = h.handleCommandStatus
	h.subh[evt.LEConnectionCompleteSubCode] = h.handleLEConnectionComplete
	h.pool = NewPool(64, 4)
	h.setAllowedCommands(1)
	go h.sktLoop()
	t.Cleanup(func() { f.Close() })
	return h, f
}

type dialResult struct {
	client ble.Client
	err    error
}

func dial(h *HCI, timeout time.Duration, addr string) <-chan dialResult {
	ch := make(chan dialResult, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		c, err := h.Dial(ctx, ble.NewAddr(addr))
		ch <- dialResult{c, err}
	}()
	return ch
}

func await(t *testing.T, ch <-chan dialResult) dialResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(6 * time.Second):
		t.Fatal("Dial hangs")
		return dialResult{}
	}
}

const (
	carA = "aa:aa:aa:aa:aa:01"
	carB = "bb:bb:bb:bb:bb:02"
)

// The connection completes while Dial is already giving up. The controller then
// rejects the cancel command, and Dial must return that very connection.
func TestDialConnectionCompletesDuringCancel(t *testing.T) {
	h, _ := newTestHCI(t, func(f *fakeController, op int, _ []byte) {
		switch op {
		case opCreateConn:
			f.status(op, 0)
		case opCreateCancel:
			f.connected(0x40, carA)
			f.complete(op, byte(ErrDisallowed))
		default:
			f.status(op, 0)
		}
	})
	r := await(t, dial(h, 50*time.Millisecond, carA))
	if r.err != nil {
		t.Fatalf("Dial: %v", r.err)
	}
	if got := r.client.Addr().String(); !strings.EqualFold(got, carA) {
		t.Fatalf("connected to %s, want %s", got, carA)
	}
}

// The controller rejects the cancel command, but no connection ever shows up.
func TestDialCancelDisallowedWithoutConnection(t *testing.T) {
	h, _ := newTestHCI(t, func(f *fakeController, op int, _ []byte) {
		switch op {
		case opCreateConn:
			f.status(op, 0)
		case opCreateCancel:
			f.complete(op, byte(ErrDisallowed))
		}
	})
	if r := await(t, dial(h, 50*time.Millisecond, carA)); r.err == nil {
		t.Fatal("Dial succeeded without a connection")
	}
}

// A leftover connection to one vehicle must never be returned for another one.
func TestDialDoesNotReturnStaleConnection(t *testing.T) {
	disconnected := make(chan byte, 4)
	h, f := newTestHCI(t, func(f *fakeController, op int, params []byte) {
		f.status(op, 0)
		switch op {
		case opCreateConn:
			f.connected(0x41, carB)
		case opDisconnect:
			disconnected <- params[0]
		}
	})
	f.connected(0x40, carA)
	time.Sleep(100 * time.Millisecond) // let the event loop process it

	r := await(t, dial(h, 2*time.Second, carB))
	if r.err != nil {
		t.Fatalf("Dial: %v", r.err)
	}
	if got := r.client.Addr().String(); !strings.EqualFold(got, carB) {
		t.Fatalf("connected to %s, want %s", got, carB)
	}
	select {
	case handle := <-disconnected:
		if handle != 0x40 {
			t.Fatalf("disconnected handle %#x, want 0x40", handle)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stale connection was not closed")
	}
}

// A connection that completes while no Dial is waiting must be closed at once.
func TestConnectionWithoutDialIsClosed(t *testing.T) {
	disconnected := make(chan byte, 4)
	_, f := newTestHCI(t, func(f *fakeController, op int, params []byte) {
		f.status(op, 0)
		if op == opDisconnect {
			disconnected <- params[0]
		}
	})
	f.connected(0x40, carA)
	select {
	case <-disconnected:
	case <-time.After(2 * time.Second):
		t.Fatal("connection was left open")
	}
}

// A late connection to one vehicle arrives while another one is being dialed.
func TestDialIgnoresLateConnectionOfOtherDevice(t *testing.T) {
	h, _ := newTestHCI(t, func(f *fakeController, op int, _ []byte) {
		f.status(op, 0)
		if op == opCreateConn {
			f.connected(0x40, carA)
			f.connected(0x41, carB)
		}
	})
	r := await(t, dial(h, 2*time.Second, carB))
	if r.err != nil {
		t.Fatalf("Dial: %v", r.err)
	}
	if got := r.client.Addr().String(); !strings.EqualFold(got, carB) {
		t.Fatalf("connected to %s, want %s", got, carB)
	}
}
