package hub

import (
	"context"
	"sync"
	"time"
)

// Message represents a single SSE frame sent to subscribed clients.
type Message struct {
	Data      []byte
	Keepalive bool
}

// Hub broadcasts periodic JSON snapshots over SSE with strict 0<->1 idle polling lifecycle.
// When zero clients are connected, the collector ticker is stopped completely.
type Hub struct {
	collect   func(ctx context.Context) []byte
	heartbeat time.Duration

	mu            sync.Mutex
	interval      time.Duration
	subs          map[chan Message]struct{}
	latest        []byte
	cancel        context.CancelFunc
	done          chan struct{}
	runIntervalCh chan time.Duration
	runTriggerCh  chan struct{}
	stopped       bool
}

// New creates a Hub that polls collect every interval while at least one client is subscribed.
func New(collect func(ctx context.Context) []byte, interval, heartbeat time.Duration) *Hub {
	if interval <= 0 {
		interval = 2500 * time.Millisecond
	}
	if heartbeat <= 0 {
		heartbeat = 15 * time.Second
	}
	return &Hub{
		collect:   collect,
		interval:  interval,
		heartbeat: heartbeat,
		subs:      make(map[chan Message]struct{}),
	}
}

// SubscriberCount returns the number of active SSE clients.
func (h *Hub) SubscriberCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

// SetInterval updates the polling interval without disconnecting active SSE subscribers.
// Non-positive durations and unchanged intervals are ignored.
func (h *Hub) SetInterval(d time.Duration) {
	if d <= 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if d == h.interval {
		return
	}
	h.interval = d
	if h.runIntervalCh != nil {
		select {
		case <-h.runIntervalCh:
		default:
		}
		select {
		case h.runIntervalCh <- d:
		default:
		}
	}
}

// TriggerNow schedules an immediate snapshot broadcast when at least one subscriber is connected.
// When idle (zero subscribers) or stopped, it is a no-op to preserve zero idle polling.
func (h *Hub) TriggerNow() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopped || h.cancel == nil || len(h.subs) == 0 || h.runTriggerCh == nil {
		return
	}
	select {
	case h.runTriggerCh <- struct{}{}:
	default:
	}
}

// Subscribe registers a new client channel and starts polling if this is the first subscriber.
// The caller MUST invoke the returned unsubscribe function when the client disconnects.
func (h *Hub) Subscribe() (<-chan Message, func()) {
	ch := make(chan Message, 4)

	h.mu.Lock()
	if h.stopped {
		close(ch)
		h.mu.Unlock()
		return ch, func() {}
	}
	h.subs[ch] = struct{}{}
	if len(h.subs) == 1 {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		intervalCh := make(chan time.Duration, 1)
		triggerCh := make(chan struct{}, 1)
		curInterval := h.interval
		h.cancel = cancel
		h.done = done
		h.runIntervalCh = intervalCh
		h.runTriggerCh = triggerCh
		go h.run(ctx, done, curInterval, intervalCh, triggerCh)
	} else if len(h.latest) > 0 {
		select {
		case ch <- Message{Data: h.latest}:
		default:
		}
	}
	h.mu.Unlock()

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			h.mu.Lock()
			if _, ok := h.subs[ch]; ok {
				delete(h.subs, ch)
				close(ch)
			}
			var cancel context.CancelFunc
			var done chan struct{}
			if len(h.subs) == 0 && h.cancel != nil {
				cancel = h.cancel
				done = h.done
				h.cancel = nil
				h.done = nil
				h.runIntervalCh = nil
				h.runTriggerCh = nil
				h.latest = nil
			}
			h.mu.Unlock()

			if cancel != nil {
				cancel()
				<-done
			}
		})
	}
	return ch, unsub
}

// Stop cancels any active polling loop and closes all subscriber channels so graceful shutdown
// does not block waiting for open SSE connections.
func (h *Hub) Stop() {
	h.mu.Lock()
	h.stopped = true
	for ch := range h.subs {
		delete(h.subs, ch)
		close(ch)
	}
	cancel := h.cancel
	done := h.done
	h.cancel = nil
	h.done = nil
	h.runIntervalCh = nil
	h.runTriggerCh = nil
	h.latest = nil
	h.mu.Unlock()

	if cancel != nil {
		cancel()
		<-done
	}
}

func (h *Hub) run(ctx context.Context, done chan struct{}, curInterval time.Duration, intervalCh <-chan time.Duration, triggerCh <-chan struct{}) {
	defer close(done)

	// Send an initial snapshot immediately on 0 -> 1 transition.
	h.tick(ctx)

	ticker := time.NewTicker(curInterval)
	defer ticker.Stop()

	hbTicker := time.NewTicker(h.heartbeat)
	defer hbTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case newInterval := <-intervalCh:
			curInterval = newInterval
			ticker.Reset(curInterval)
		case <-triggerCh:
			h.tick(ctx)
			ticker.Reset(curInterval)
		case <-ticker.C:
			h.tick(ctx)
		case <-hbTicker.C:
			h.broadcast(Message{Keepalive: true})
		}
	}
}

func (h *Hub) tick(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	data := h.collect(ctx)
	if ctx.Err() != nil || len(data) == 0 {
		return
	}
	h.mu.Lock()
	if len(h.subs) == 0 {
		h.mu.Unlock()
		return
	}
	h.latest = data
	for ch := range h.subs {
		select {
		case ch <- Message{Data: data}:
		default:
			// Non-blocking drop keeps slow clients from stalling other subscribers.
		}
	}
	h.mu.Unlock()
}

func (h *Hub) broadcast(msg Message) {
	h.mu.Lock()
	for ch := range h.subs {
		select {
		case ch <- msg:
		default:
		}
	}
	h.mu.Unlock()
}
