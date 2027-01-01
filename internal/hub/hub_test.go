package hub

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestHubZeroIdlePollingLifecycle(t *testing.T) {
	var ticks atomic.Int32
	h := New(func(ctx context.Context) []byte {
		ticks.Add(1)
		return []byte(`{"ok":true}`)
	}, 25*time.Millisecond, 50*time.Millisecond)

	// With zero subscribers, no ticks should occur.
	time.Sleep(80 * time.Millisecond)
	if got := ticks.Load(); got != 0 {
		t.Fatalf("expected 0 ticks with 0 subscribers, got %d", got)
	}

	// First subscriber starts polling immediately.
	ch1, unsub1 := h.Subscribe()
	select {
	case msg := <-ch1:
		if msg.Keepalive || string(msg.Data) != `{"ok":true}` {
			t.Fatalf("unexpected initial message: %+v", msg)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for initial snapshot")
	}

	// Second subscriber receives cached snapshot and stays active.
	ch2, unsub2 := h.Subscribe()
	select {
	case msg := <-ch2:
		if string(msg.Data) != `{"ok":true}` {
			t.Fatalf("unexpected cached message for sub2: %+v", msg)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for cached snapshot")
	}

	// Expect at least one keepalive heartbeat.
	sawHB := false
	deadline := time.After(300 * time.Millisecond)
	for !sawHB {
		select {
		case msg := <-ch1:
			if msg.Keepalive {
				sawHB = true
			}
		case <-deadline:
			t.Fatal("did not receive keepalive heartbeat")
		}
	}

	// Unsubscribing only one keeps polling running.
	unsub1()
	before := ticks.Load()
	time.Sleep(70 * time.Millisecond)
	if ticks.Load() <= before {
		t.Fatal("polling stopped while a subscriber was still connected")
	}

	// Unsubscribing last subscriber stops polling completely.
	unsub2()
	stoppedAt := ticks.Load()
	time.Sleep(90 * time.Millisecond)
	if got := ticks.Load(); got != stoppedAt {
		t.Fatalf("polling continued after last unsubscribe: %d -> %d", stoppedAt, got)
	}
	if h.SubscriberCount() != 0 {
		t.Fatalf("expected 0 subscribers, got %d", h.SubscriberCount())
	}
}

func TestHubSlowClientDoesNotBlock(t *testing.T) {
	h := New(func(ctx context.Context) []byte {
		return []byte(`{"n":1}`)
	}, 10*time.Millisecond, time.Second)

	// Slow client never reads from chSlow.
	_, unsubSlow := h.Subscribe()
	defer unsubSlow()

	chFast, unsubFast := h.Subscribe()
	defer unsubFast()

	received := 0
	timeout := time.After(300 * time.Millisecond)
	for received < 3 {
		select {
		case <-chFast:
			received++
		case <-timeout:
			t.Fatalf("fast client starved by slow client (received %d)", received)
		}
	}
}

func TestHubStopClosesActiveSubscribers(t *testing.T) {
	h := New(func(ctx context.Context) []byte {
		return []byte(`{"ok":true}`)
	}, 20*time.Millisecond, time.Second)

	ch, unsub := h.Subscribe()
	defer unsub()

	// Drain initial message if already sent.
	select {
	case <-ch:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("expected initial snapshot")
	}

	h.Stop()

	// Channel must be closed promptly after Stop.
	deadline := time.After(200 * time.Millisecond)
	for {
		select {
		case _, open := <-ch:
			if !open {
				// Subscribe after Stop must return an already-closed channel.
				chAfter, unsubAfter := h.Subscribe()
				defer unsubAfter()
				if _, openAfter := <-chAfter; openAfter {
					t.Fatal("expected closed channel when subscribing after Stop")
				}
				return
			}
		case <-deadline:
			t.Fatal("subscriber channel stayed open after Hub.Stop()")
		}
	}
}

func TestHubLiveSetIntervalWithoutDroppingClients(t *testing.T) {
	var ticks atomic.Int32
	h := New(func(ctx context.Context) []byte {
		ticks.Add(1)
		return []byte(`{"tick":true}`)
	}, 500*time.Millisecond, time.Second)
	defer h.Stop()

	ch, unsub := h.Subscribe()
	defer unsub()

	// Drain initial snapshot.
	select {
	case msg, open := <-ch:
		if !open || msg.Keepalive {
			t.Fatalf("unexpected initial message: open=%v msg=%+v", open, msg)
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatal("timed out waiting for initial snapshot")
	}

	// Speed up polling live without closing the subscriber channel.
	h.SetInterval(20 * time.Millisecond)

	received := 0
	deadline := time.After(300 * time.Millisecond)
	for received < 3 {
		select {
		case msg, open := <-ch:
			if !open {
				t.Fatal("subscriber channel closed on SetInterval")
			}
			if !msg.Keepalive {
				received++
			}
		case <-deadline:
			t.Fatalf("expected faster ticks after SetInterval(20ms), got only %d frames", received)
		}
	}
}

func TestHubTriggerNowActiveAndIdle(t *testing.T) {
	var ticks atomic.Int32
	h := New(func(ctx context.Context) []byte {
		ticks.Add(1)
		return []byte(`{"v":1}`)
	}, 5*time.Second, time.Second)
	defer h.Stop()

	// Idle TriggerNow must be a complete no-op.
	h.TriggerNow()
	time.Sleep(40 * time.Millisecond)
	if got := ticks.Load(); got != 0 {
		t.Fatalf("expected 0 collect calls when TriggerNow is called while idle, got %d", got)
	}

	// With an active subscriber on a long 5s interval, TriggerNow pushes promptly.
	ch, unsub := h.Subscribe()
	defer unsub()

	select {
	case <-ch:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("timed out waiting for initial snapshot")
	}

	before := ticks.Load()
	h.TriggerNow()

	select {
	case msg, open := <-ch:
		if !open || msg.Keepalive {
			t.Fatalf("unexpected triggered message: open=%v msg=%+v", open, msg)
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatal("timed out waiting for TriggerNow snapshot")
	}
	if got := ticks.Load(); got <= before {
		t.Fatalf("expected collect count to advance after TriggerNow: %d -> %d", before, got)
	}
}

func TestHubSetIntervalWhileIdleAppliesOnSubscribe(t *testing.T) {
	h := New(func(ctx context.Context) []byte {
		return []byte(`{"ok":true}`)
	}, 5*time.Second, time.Second)
	defer h.Stop()

	// Non-positive interval is ignored; 20ms applies when next subscriber joins.
	h.SetInterval(0)
	h.SetInterval(-10 * time.Millisecond)
	h.SetInterval(20 * time.Millisecond)

	ch, unsub := h.Subscribe()
	defer unsub()

	received := 0
	deadline := time.After(300 * time.Millisecond)
	for received < 3 {
		select {
		case msg, open := <-ch:
			if !open {
				t.Fatal("subscriber channel closed unexpectedly")
			}
			if !msg.Keepalive {
				received++
			}
		case <-deadline:
			t.Fatalf("expected 20ms interval set while idle to apply on subscribe, got %d frames", received)
		}
	}
}
