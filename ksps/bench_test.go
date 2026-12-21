package ksps

import (
	"bufio"
	"bytes"
	"net"
	"net/http"
	"runtime"
	"runtime/metrics"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
	"unique"

	"github.com/kamalshkeir/ksmux/ws"
)

type discardNetConn struct {
	written    atomic.Int64
	writeCalls atomic.Int64
	closed     atomic.Bool
}

func (d *discardNetConn) Read(p []byte) (int, error) { return 0, net.ErrClosed }
func (d *discardNetConn) Write(p []byte) (int, error) {
	d.writeCalls.Add(1)
	d.written.Add(int64(len(p)))
	return len(p), nil
}
func (d *discardNetConn) Close() error                       { d.closed.Store(true); return nil }
func (d *discardNetConn) LocalAddr() net.Addr                { return dummyAddr{} }
func (d *discardNetConn) RemoteAddr() net.Addr               { return dummyAddr{} }
func (d *discardNetConn) SetDeadline(t time.Time) error      { return nil }
func (d *discardNetConn) SetReadDeadline(t time.Time) error  { return nil }
func (d *discardNetConn) SetWriteDeadline(t time.Time) error { return nil }

type dummyAddr struct{}

func (dummyAddr) Network() string { return "tcp" }
func (dummyAddr) String() string  { return "127.0.0.1:0" }

type mockHijackRW struct {
	header http.Header
	conn   *discardNetConn
}

func (m *mockHijackRW) Header() http.Header         { return m.header }
func (m *mockHijackRW) Write(p []byte) (int, error) { return len(p), nil }
func (m *mockHijackRW) WriteHeader(int)             {}
func (m *mockHijackRW) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	brw := bufio.NewReadWriter(bufio.NewReader(bytes.NewReader(nil)), bufio.NewWriter(m.conn))
	return m.conn, brw, nil
}

func makeMockWSConn(t testing.TB) (*ws.Conn, *discardNetConn) {
	t.Helper()
	nc := &discardNetConn{}
	rw := &mockHijackRW{header: make(http.Header), conn: nc}
	req, err := http.NewRequest(http.MethodGet, "/ws/bus", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	u := ws.DefaultUpgraderKSMUX
	u.CheckOrigin = func(r *http.Request) bool { return true }
	c, err := u.Upgrade(rw, req, nil)
	if err != nil {
		t.Fatalf("upgrade mock ws failed: %v", err)
	}
	return c, nc
}

func TestIdleConnectionsFootprint(t *testing.T) {
	const numConns = 100
	runtime.GC()
	var mBefore runtime.MemStats
	runtime.ReadMemStats(&mBefore)
	gBefore := runtime.NumGoroutine()

	bus := New()
	conns := make([]*discardNetConn, numConns)
	for i := 0; i < numConns; i++ {
		c, nc := makeMockWSConn(t)
		conns[i] = nc
		bus.subscribeWebSocket("c"+strconv.Itoa(i), "room", c)
	}

	runtime.GC()
	time.Sleep(50 * time.Millisecond)
	var mAfter runtime.MemStats
	runtime.ReadMemStats(&mAfter)
	gAfter := runtime.NumGoroutine()

	heapDiff := int64(mAfter.HeapAlloc) - int64(mBefore.HeapAlloc)
	goroutineDiff := gAfter - gBefore
	t.Logf("idle_conns=%d heap_total=%dB heap_per_conn=%dB goroutines_added=%d (%.2f/conn)",
		numConns, heapDiff, heapDiff/numConns, goroutineDiff, float64(goroutineDiff)/numConns)

	// Measure idle CPU usage over 200ms with zero messages (cross-platform runtime/metrics).
	samples := []metrics.Sample{
		{Name: "/cpu/classes/user:cpu-seconds"},
		{Name: "/cpu/classes/gc/total:cpu-seconds"},
	}
	metrics.Read(samples)
	cpuBefore := samples[0].Value.Float64() + samples[1].Value.Float64()
	var s1, s2 runtime.MemStats
	runtime.ReadMemStats(&s1)
	time.Sleep(200 * time.Millisecond)
	runtime.ReadMemStats(&s2)
	metrics.Read(samples)
	cpuAfter := samples[0].Value.Float64() + samples[1].Value.Float64()
	t.Logf("idle_200ms cpu_ms=%.1f allocs=%d bytes=%d", (cpuAfter-cpuBefore)*1000, s2.Mallocs-s1.Mallocs, s2.TotalAlloc-s1.TotalAlloc)

	bus.Close()
}

func TestBroadcastDelivery(t *testing.T) {
	const numConns = 50
	const numMsgs = 100
	bus := New()
	defer bus.Close()

	ncs := make([]*discardNetConn, numConns)
	for i := 0; i < numConns; i++ {
		c, nc := makeMockWSConn(t)
		ncs[i] = nc
		bus.subscribeWebSocket("c"+strconv.Itoa(i), "news", c)
	}

	payload := map[string]any{"event": "update", "id": 42, "text": "hello broadcast"}
	for m := 0; m < numMsgs; m++ {
		bus.Publish("news", payload)
	}

	deadline := time.Now().Add(2 * time.Second)
	var totalSent uint64
	for time.Now().Before(deadline) {
		totalSent = 0
		bus.wsConnsMu.RLock()
		for _, conn := range bus.wsConns {
			if conn.batchWriter != nil {
				s, _ := conn.batchWriter.Stats()
				totalSent += s
			}
		}
		bus.wsConnsMu.RUnlock()
		if totalSent == numConns*numMsgs {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	if totalSent != numConns*numMsgs {
		t.Fatalf("expected %d messages sent, got %d", numConns*numMsgs, totalSent)
	}
	t.Logf("delivered=%d across %d clients", totalSent, numConns)
}

func BenchmarkKSPS_Broadcast_100(b *testing.B) {
	benchmarkKSPSBroadcast(b, 100)
}

func BenchmarkKSPS_Broadcast_500(b *testing.B) {
	benchmarkKSPSBroadcast(b, 500)
}

func benchmarkKSPSBroadcast(b *testing.B, numConns int) {
	bus := New()
	defer bus.Close()

	for i := 0; i < numConns; i++ {
		c, _ := makeMockWSConn(b)
		bus.subscribeWebSocket("c"+strconv.Itoa(i), "bench", c)
	}

	bus.mu.RLock()
	td := bus.wsSubscribers[unique.Make("bench")]
	bus.mu.RUnlock()

	payload := map[string]any{"event": "tick", "symbol": "BTCUSD", "price": 98765.43, "vol": 12.5}

	b.ReportAllocs()
	for b.Loop() {
		bus.publishToWebSocket("bench", payload, td)
	}
	b.StopTimer()
}

func BenchmarkKSPS_BroadcastE2E_100(b *testing.B) {
	const numConns = 100
	bus := New()
	defer bus.Close()

	conns := make([]*wsConnection, numConns)
	for i := 0; i < numConns; i++ {
		c, _ := makeMockWSConn(b)
		id := "c" + strconv.Itoa(i)
		bus.subscribeWebSocket(id, "e2e", c)
		bus.wsConnsMu.RLock()
		conns[i] = bus.wsConns[id]
		bus.wsConnsMu.RUnlock()
	}

	bus.mu.RLock()
	td := bus.wsSubscribers[unique.Make("e2e")]
	bus.mu.RUnlock()

	payload := map[string]any{"event": "tick", "symbol": "BTCUSD", "price": 98765.43, "vol": 12.5}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		bus.publishToWebSocket("e2e", payload, td)
	}
	// Wait until every single queued message is actually serialized & written.
	want := uint64(b.N)
	for {
		done := true
		for _, conn := range conns {
			sent, dropped := conn.batchWriter.Stats()
			if sent+dropped < want {
				done = false
				break
			}
		}
		if done {
			break
		}
		runtime.Gosched()
	}
	b.StopTimer()
}
