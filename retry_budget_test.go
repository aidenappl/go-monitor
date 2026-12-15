package monitor

import (
	"bufio"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// flakyIngest is a fake ingest that refuses connections (nothing listening on
// its port) for refuseFor, then answers its first unavailable requests with 503,
// then accepts.
// That is a monitor-core redeploy: the port is unserved while the container is
// replaced, then the new process comes up before it is ready (APL-639).
type flakyIngest struct {
	url      string
	received atomic.Int64 // events accepted (NDJSON lines in 2xx responses)
	refused  atomic.Int64 // requests seen since coming up; the first `unavailable` got 503
	srv      atomic.Pointer[httptest.Server]
}

func newFlakyIngest(t *testing.T, refuseFor time.Duration, unavailable int64) *flakyIngest {
	t.Helper()
	// Reserve a port, then free it: connections to it are refused until the
	// server takes it over.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	addr := l.Addr().String()
	_ = l.Close()

	f := &flakyIngest{url: "http://" + addr + "/v1/events"}
	timer := time.AfterFunc(refuseFor, func() {
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if f.refused.Add(1) <= unavailable {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			sc := bufio.NewScanner(r.Body)
			sc.Buffer(make([]byte, 64<<10), maxBodyBytes)
			var n int64
			for sc.Scan() {
				if len(sc.Bytes()) > 0 {
					n++
				}
			}
			f.received.Add(n)
			w.WriteHeader(http.StatusOK)
		}))
		l2, err := net.Listen("tcp", addr)
		if err != nil {
			t.Errorf("re-listen on %s: %v", addr, err)
			return
		}
		srv.Listener = l2
		srv.Start()
		f.srv.Store(srv)
	})
	t.Cleanup(func() {
		timer.Stop()
		if srv := f.srv.Load(); srv != nil {
			srv.Close()
		}
	})
	return f
}

func quietStderr(t *testing.T) {
	t.Helper()
	orig := stderrWriter
	stderrWriter = discardWriter{}
	t.Cleanup(func() { stderrWriter = orig })
}

type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }

func testEvent(name string) Event {
	return Event{
		Name:      name,
		Service:   "test",
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		Level:     "info",
	}
}

// A monitor-core redeploy — connections refused, then 503s, then healthy —
// loses nothing from an in-memory shipper that keeps emitting throughout.
func TestRetryBudgetRidesOutIngestRestart(t *testing.T) {
	quietStderr(t)
	ingest := newFlakyIngest(t, 3*time.Second, 2)

	s := newShipper(&Config{
		Service:       "test-restart",
		IngestURL:     ingest.url,
		BatchSize:     10,
		FlushEvery:    100 * time.Millisecond,
		DisableStdout: true,
	})
	s.start()
	t.Cleanup(s.stop)

	const total = 100
	for i := 0; i < total; i++ { // emitted over ~5s: before, during and after the outage
		s.send(testEvent("test.restart"))
		time.Sleep(50 * time.Millisecond)
	}

	deadline := time.Now().Add(defaultRetryBudget + 5*time.Second)
	for ingest.received.Load() < total && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}

	if got := ingest.received.Load(); got != total {
		t.Errorf("ingest received %d events, want %d", got, total)
	}
	if d := s.dropped.Load(); d != 0 {
		t.Errorf("dropped = %d, want 0", d)
	}
	if ingest.refused.Load() < 3 {
		t.Error("the fake ingest did not get past its 503 phase; the test did not exercise it")
	}
}

// One batch survives a refusal much longer than the old 1+2+4+8s (~15s)
// schedule allowed, as long as it is inside the configured budget. The budget
// here is scaled down; the property is the same at the 20s default.
func TestRetryBudgetIsConfigurable(t *testing.T) {
	quietStderr(t)

	t.Run("outage shorter than the budget: delivered", func(t *testing.T) {
		ingest := newFlakyIngest(t, 2500*time.Millisecond, 0)
		s := newShipper(&Config{Service: "test-budget", IngestURL: ingest.url, RetryBudget: 4 * time.Second, DisableStdout: true})

		batch := []Event{testEvent("a"), testEvent("b"), testEvent("c")}
		s.shipBatch(batch)

		if got := ingest.received.Load(); got != int64(len(batch)) {
			t.Errorf("received %d, want %d", got, len(batch))
		}
		if d := s.dropped.Load(); d != 0 {
			t.Errorf("dropped = %d, want 0", d)
		}
	})

	t.Run("outage longer than the budget: dropped and counted on time", func(t *testing.T) {
		ingest := newFlakyIngest(t, time.Hour, 0) // never comes back
		s := newShipper(&Config{Service: "test-budget", IngestURL: ingest.url, RetryBudget: 1500 * time.Millisecond, DisableStdout: true})

		batch := []Event{testEvent("a"), testEvent("b")}
		started := time.Now()
		s.shipBatch(batch)
		took := time.Since(started)

		if d := s.dropped.Load(); d != int64(len(batch)) {
			t.Errorf("dropped = %d, want %d", d, len(batch))
		}
		// The last attempt lands at the deadline: not earlier (budget unused),
		// not much later (the delay is clamped to what is left).
		if took < 1400*time.Millisecond || took > 4*time.Second {
			t.Errorf("gave up after %v, want ~1.5s", took)
		}
	})

	t.Run("zero means the default", func(t *testing.T) {
		if got := retryBudget(&Config{}); got != defaultRetryBudget {
			t.Errorf("retryBudget(zero) = %v, want %v", got, defaultRetryBudget)
		}
		if got := retryBudget(&Config{RetryBudget: -time.Second}); got != defaultRetryBudget {
			t.Errorf("retryBudget(negative) = %v, want %v", got, defaultRetryBudget)
		}
	})
}

// memoryBackoff: exponential from 1s, capped, with jitter in [d/2, d].
func TestMemoryBackoffSchedule(t *testing.T) {
	for n := 1; n <= 40; n++ {
		d := memoryBackoffCap
		if n < 4 {
			d = time.Second << uint(n-1)
		}
		for i := 0; i < 50; i++ {
			got := memoryBackoff(n)
			if got < d/2 || got > d {
				t.Fatalf("memoryBackoff(%d) = %v, want within [%v, %v]", n, got, d/2, d)
			}
		}
	}

	// Jitter: a fleet that lost Monitor together does not retry in lockstep.
	seen := map[time.Duration]bool{}
	for i := 0; i < 20; i++ {
		seen[memoryBackoff(3)] = true
	}
	if len(seen) < 2 {
		t.Error("memoryBackoff(3) returned the same delay 20 times; want jitter")
	}
}

// While the flush worker is busy retrying, run() buffers up to
// maxPendingBatches batches and then lets eventsCh fill, so send() drops and
// counts — memory stays bounded however long the outage.
func TestRunBoundsBufferWhileRetrying(t *testing.T) {
	quietStderr(t)
	s := newShipper(&Config{Service: "test-bound", IngestURL: "http://127.0.0.1:1", BatchSize: 2, FlushEvery: time.Hour, DisableStdout: true})

	// Stand in for a flush worker stuck retrying: batchCh is full, nobody reads.
	for len(s.batchCh) < cap(s.batchCh) {
		s.batchCh <- flushWork{}
	}
	go s.run()

	maxPending := batchSize(s.cfg) * maxPendingBatches
	waitEmpty := func() {
		for i := 0; len(s.eventsCh) > 0 && i < 1000; i++ {
			time.Sleep(time.Millisecond)
		}
	}
	for i := 0; i < maxPending; i++ {
		s.send(testEvent("buffered"))
		waitEmpty()
	}
	// The accumulator is full: run() stops reading, eventsCh fills...
	for i := 0; i < cap(s.eventsCh); i++ {
		s.send(testEvent("queued"))
	}
	time.Sleep(20 * time.Millisecond)
	if d := s.dropped.Load(); d != 0 {
		t.Fatalf("dropped = %d before eventsCh was full, want 0", d)
	}
	// ...and only then does send() drop, through the existing overflow path.
	const extra = 3
	for i := 0; i < extra; i++ {
		s.send(testEvent("overflow"))
	}
	if d := s.dropped.Load(); d != extra {
		t.Errorf("dropped = %d, want %d", d, extra)
	}
	if e := s.enqueued.Load(); e != int64(maxPending+cap(s.eventsCh)) {
		t.Errorf("enqueued = %d, want %d", e, maxPending+cap(s.eventsCh))
	}

	// Release run(): consume batchCh until drainAndStop closes it.
	go func() {
		for range s.batchCh {
		}
	}()
	close(s.stopCh)
	select {
	case <-s.runDoneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("run() did not stop")
	}
}
