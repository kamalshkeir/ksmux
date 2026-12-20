package ksps

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBusCloseIdempotentAndConcurrentSubmit(t *testing.T) {
	bus := New()
	bus.Subscribe("t", func(m Message, unsub func()) {})

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				bus.Publish("t", i)
			}
		}()
	}

	time.Sleep(time.Millisecond)
	bus.Close()
	bus.Stop()
	bus.Close()
	wg.Wait()
}

func TestFastMPMCNoLoss(t *testing.T) {
	const producers = 4
	const perProducer = 500
	const total = producers * perProducer

	q := NewFastMPMC[int](1024)
	var seen [total]atomic.Bool
	var consumed atomic.Int64

	var cwg sync.WaitGroup
	for c := 0; c < 4; c++ {
		cwg.Add(1)
		go func() {
			defer cwg.Done()
			buf := make([]int, 16)
			for consumed.Load() < total {
				n := q.PopBatch(buf)
				if n == 0 {
					if v, ok := q.Pop(); ok {
						if !seen[v].CompareAndSwap(false, true) {
							t.Errorf("duplicate item %d", v)
						}
						consumed.Add(1)
					}
					continue
				}
				for i := 0; i < n; i++ {
					v := buf[i]
					if !seen[v].CompareAndSwap(false, true) {
						t.Errorf("duplicate item %d", v)
					}
					consumed.Add(1)
				}
			}
		}()
	}

	var pwg sync.WaitGroup
	for p := 0; p < producers; p++ {
		pwg.Add(1)
		go func(id int) {
			defer pwg.Done()
			base := id * perProducer
			for i := 0; i < perProducer; i++ {
				for !q.Push(base + i) {
				}
			}
		}(p)
	}
	pwg.Wait()
	cwg.Wait()

	for i := 0; i < total; i++ {
		if !seen[i].Load() {
			t.Fatalf("missing item %d", i)
		}
	}
}

func TestBatchWriterConcurrentProducersNoLoss(t *testing.T) {
	c, _ := makeMockWSConn(t)
	defer c.Close()

	bw := NewBatchWriter(c, 4096, 64, time.Millisecond)
	const producers = 8
	const perProducer = 300
	const total = producers * perProducer

	var wg sync.WaitGroup
	for p := 0; p < producers; p++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			msg := WsMessage{Action: publish, Topic: "conc", Data: 1}
			for i := 0; i < perProducer; i++ {
				if !bw.Send(msg) {
					t.Error("unexpected drop")
				}
			}
		}()
	}
	wg.Wait()
	bw.Close()

	sent, dropped := bw.Stats()
	if dropped != 0 || sent != total {
		t.Fatalf("expected sent=%d dropped=0, got sent=%d dropped=%d", total, sent, dropped)
	}
}
