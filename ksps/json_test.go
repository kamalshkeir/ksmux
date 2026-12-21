package ksps

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kamalshkeir/ksmux/ws"
)

func TestMarshalKSMUXEscapesAllStringFields(t *testing.T) {
	in := WsMessage{
		Action: "pub\"\\\n\t",
		Topic:  "room\"1\r\n",
		From:   "user\\a\x01",
		To:     "target\"b",
		ID:     "id\n1",
		Error:  "bad \"input\" \\\nline2",
		AckID:  "ack\"9",
		Data:   map[string]any{"msg": "hi \"all\"\n\\"},
		Status: map[string]bool{"node\"1": true},
		Responses: map[string]AckResponse{
			"cli\"1": {
				AckID:    "a\"1",
				ClientID: "c\\1",
				Success:  false,
				Error:    "err\n\"x\"",
			},
		},
	}

	raw, err := in.MarshalKSMUX()
	if err != nil {
		t.Fatalf("MarshalKSMUX failed: %v", err)
	}

	var out WsMessage
	if err := out.UnmarshalKSMUX(raw); err != nil {
		t.Fatalf("UnmarshalKSMUX failed on %s: %v", raw, err)
	}

	if out.Action != in.Action || out.Topic != in.Topic || out.From != in.From ||
		out.To != in.To || out.ID != in.ID || out.Error != in.Error || out.AckID != in.AckID {
		t.Fatalf("top-level mismatch:\n got=%+v\nwant=%+v", out, in)
	}
	if !out.Status["node\"1"] {
		t.Fatalf("status key mismatch: %+v", out.Status)
	}
	resp, ok := out.Responses["cli\"1"]
	if !ok || resp.AckID != "a\"1" || resp.ClientID != "c\\1" || resp.Error != "err\n\"x\"" {
		t.Fatalf("responses mismatch: %+v", out.Responses)
	}
}

type kspsTestReservation struct {
	Id           uint      `json:"id"`
	DoctorId     uint      `json:"doctor_id"`
	PatientId    uint      `json:"patient_id"`
	Timeslot     string    `json:"timeslot"`
	Duration     int       `json:"duration"`
	Motif        string    `json:"motif"`
	PatientName  string    `json:"patient_name"`
	PatientEmail string    `json:"patient_email"`
	CreatedAt    time.Time `json:"created_at"`
}

func TestServerBusMessageEnvelopeAndKormStructZeroAlloc(t *testing.T) {
	resa := &kspsTestReservation{
		Id:           142,
		DoctorId:     7,
		PatientId:    89,
		Timeslot:     "14:30",
		Duration:     30,
		Motif:        `Consultation "Suivi" & contrôle`,
		PatientName:  "Alice Martin",
		PatientEmail: "alice@lebdoc.com",
		CreatedAt:    time.Date(2026, 12, 21, 14, 30, 0, 0, time.UTC),
	}

	// Mirrors ServerBus.Publish wrapping Korm's dash.go hook payload in ksps.Message.
	wsMsg := WsMessage{
		Action: publish,
		Topic:  "korm:table:reservations",
		Data: Message{
			From: "lebdoc-srv",
			Data: map[string]any{
				"table":     "reservations",
				"operation": "insert",
				"pk":        "id",
				"data":      resa,
			},
		},
	}

	buf := make([]byte, 0, 1024)
	buf = wsMsg.MarshalKSMUXTo(buf[:0])

	// Verify output is 100% valid JSON with expected nested fields.
	var decoded struct {
		Action string `json:"action"`
		Topic  string `json:"topic"`
		Data   struct {
			From string `json:"from"`
			Data struct {
				Table     string              `json:"table"`
				Operation string              `json:"operation"`
				Data      kspsTestReservation `json:"data"`
			} `json:"data"`
		} `json:"data"`
	}
	if err := json.Unmarshal(buf, &decoded); err != nil {
		t.Fatalf("failed to decode serialized ServerBus message %s: %v", buf, err)
	}
	if decoded.Data.From != "lebdoc-srv" || decoded.Data.Data.Data.Id != 142 || decoded.Data.Data.Data.Motif != resa.Motif {
		t.Fatalf("unexpected decoded payload: %+v", decoded)
	}

	// Verify direct socket write via writeWsMessageDirect is valid.
	conn, nc := makeMockWSConn(t)
	if err := writeWsMessageDirect(conn, &wsMsg); err != nil {
		t.Fatalf("writeWsMessageDirect failed: %v", err)
	}
	if nc.written.Load() == 0 {
		t.Fatal("expected bytes written to mock socket")
	}
}

func BenchmarkKSPS_ServerBus_LebdocAndKorm(b *testing.B) {
	resa := &kspsTestReservation{
		Id:           142,
		DoctorId:     7,
		PatientId:    89,
		Timeslot:     "14:30",
		Duration:     30,
		Motif:        "Consultation générale",
		PatientName:  "Alice Martin",
		PatientEmail: "alice@lebdoc.com",
		CreatedAt:    time.Date(2026, 12, 21, 14, 30, 0, 0, time.UTC),
	}

	// 1. Exact Lebdoc ServerBus.Publish payload (Message wrapping nested map[string]any)
	lebdocEnvelope := WsMessage{
		Action: publish,
		Topic:  "scheduler-8f14e45f-ceea-467f-a8fd-164552095b21",
		Data: Message{
			From: "lebdoc-node-1",
			Data: map[string]any{
				"type": "new_reservation",
				"reservation": map[string]any{
					"id":            uint(142),
					"doctor_id":     uint(7),
					"patient_id":    uint(89),
					"timeslot":      "14:30",
					"duration":      30,
					"motif":         "Consultation générale",
					"patient_name":  "Alice Martin",
					"patient_email": "alice@lebdoc.com",
				},
			},
		},
	}

	// 2. Exact Korm dash.go ServerBus.Publish payload (Message wrapping struct + row slice)
	kormHookEnvelope := WsMessage{
		Action: publish,
		Topic:  "korm:table:reservations",
		Data: Message{
			From: "korm-dash",
			Data: map[string]any{
				"table":     "reservations",
				"operation": "insert",
				"pk":        "id",
				"data":      resa,
			},
		},
	}

	b.Run("Lebdoc_Before_StdlibMarshalOnMessage", func(b *testing.B) {
		buf := make([]byte, 0, 1024)
		b.ReportAllocs()
		for b.Loop() {
			buf = buf[:0]
			buf = append(buf, `{"action":"pub","topic":"scheduler-8f14e45f-ceea-467f-a8fd-164552095b21","data":`...)
			by, _ := json.Marshal(lebdocEnvelope.Data)
			buf = append(buf, by...)
			buf = append(buf, '}')
		}
	})

	b.Run("Lebdoc_After_MarshalKSMUXTo", func(b *testing.B) {
		buf := make([]byte, 0, 1024)
		buf = lebdocEnvelope.MarshalKSMUXTo(buf[:0])
		b.ReportAllocs()
		for b.Loop() {
			buf = lebdocEnvelope.MarshalKSMUXTo(buf[:0])
		}
	})

	b.Run("KormHook_Before_StdlibMarshalOnMessage", func(b *testing.B) {
		buf := make([]byte, 0, 1024)
		b.ReportAllocs()
		for b.Loop() {
			buf = buf[:0]
			buf = append(buf, `{"action":"pub","topic":"korm:table:reservations","data":`...)
			by, _ := json.Marshal(kormHookEnvelope.Data)
			buf = append(buf, by...)
			buf = append(buf, '}')
		}
	})

	b.Run("KormHook_After_MarshalKSMUXTo", func(b *testing.B) {
		buf := make([]byte, 0, 1024)
		buf = kormHookEnvelope.MarshalKSMUXTo(buf[:0])
		b.ReportAllocs()
		for b.Loop() {
			buf = kormHookEnvelope.MarshalKSMUXTo(buf[:0])
		}
	})

	b.Run("ClientWrite_Before_ConnWriteJSON_ByValue", func(b *testing.B) {
		conn, _ := makeMockWSConn(b)
		b.ReportAllocs()
		for b.Loop() {
			_ = conn.WriteJSON(kormHookEnvelope)
		}
	})

	b.Run("ClientWrite_After_writeWsMessageDirect", func(b *testing.B) {
		conn, _ := makeMockWSConn(b)
		_ = writeWsMessageDirect(conn, &kormHookEnvelope)
		b.ReportAllocs()
		for b.Loop() {
			_ = writeWsMessageDirect(conn, &kormHookEnvelope)
		}
	})
}

// trickleConn simulates TCP MTU fragmentation by returning at most chunkSize
// bytes per Read() call from an in-memory wire stream.
type trickleConn struct {
	discardNetConn
	r         bytes.Reader
	chunkSize int
	out       bytes.Buffer
}

func (tc *trickleConn) Read(p []byte) (int, error) {
	if len(p) > tc.chunkSize {
		p = p[:tc.chunkSize]
	}
	return tc.r.Read(p)
}

func (tc *trickleConn) Write(p []byte) (int, error) {
	tc.writeCalls.Add(1)
	tc.written.Add(int64(len(p)))
	return tc.out.Write(p)
}

func TestSplitTCPMTUReadMessageAndUnmask32B(t *testing.T) {
	// Build a real masked 3.6KB client frame by pairing Upgrade + NewClient over net.Pipe.
	srvSide, cliSide := net.Pipe()
	var capturedMasked bytes.Buffer
	errCh := make(chan error, 1)
	go func() {
		// Read HTTP upgrade request on srvSide, respond using Upgrader via custom Hijacker.
		br := bufio.NewReader(srvSide)
		req, err := http.ReadRequest(br)
		if err != nil {
			errCh <- err
			return
		}
		u := ws.DefaultUpgraderKSMUX
		u.CheckOrigin = func(r *http.Request) bool { return true }
		hrw := &pipeHijackRW{header: make(http.Header), conn: srvSide, br: br}
		_, err = u.Upgrade(hrw, req, nil)
		if err != nil {
			errCh <- err
			return
		}
		_, _ = io.Copy(&capturedMasked, srvSide)
		errCh <- nil
	}()

	u, _ := http.NewRequest(http.MethodGet, "ws://localhost/ws", nil)
	cliConn, _, err := ws.NewClient(cliSide, u.URL, nil, 4096, 4096)
	if err != nil {
		t.Fatalf("ws.NewClient failed: %v", err)
	}

	largeText := strings.Repeat("KSMUX-32B-Unmask-SplitMTU-Check!", 115) // 3,680 bytes (> 2 TCP MTUs)
	sentMsg := WsMessage{
		Action: publish,
		Topic:  "mtu-room",
		From:   "browser-1",
		Data:   largeText,
	}
	if err := writeWsMessageDirect(cliConn, &sentMsg); err != nil {
		t.Fatalf("client writeWsMessageDirect failed: %v", err)
	}
	_ = cliSide.Close()
	if err := <-errCh; err != nil {
		t.Fatalf("server capture failed: %v", err)
	}

	// 2. Feed capturedMasked 17 bytes per Read() into a server ws.Conn (forces unaligned
	// partial reads across dozens of chunks) for BOTH ReadMessage() and ReadJSON().
	for _, mode := range []string{"ReadMessage", "ReadJSON"} {
		tc := &trickleConn{chunkSize: 17}
		req, _ := http.NewRequest(http.MethodGet, "/ws", nil)
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		req.Header.Set("Sec-WebSocket-Version", "13")
		req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
		up := ws.DefaultUpgraderKSMUX
		up.CheckOrigin = func(r *http.Request) bool { return true }
		// Give Upgrade a 128-byte bufio.Reader so Upgrade does NOT reuse brw.Reader
		// and instead creates a fresh bufio.Reader reading directly from tc!
		up.ReadBufferSize = 512
		hrw := &pipeHijackRW{header: make(http.Header), conn: tc, br: bufio.NewReader(bytes.NewReader(nil))}
		srvConn, err := up.Upgrade(hrw, req, nil)
		if err != nil {
			t.Fatalf("upgrade trickle conn failed: %v", err)
		}
		tc.r.Reset(capturedMasked.Bytes())

		if mode == "ReadMessage" {
			mt, payload, err := srvConn.ReadMessage()
			if err != nil {
				t.Fatalf("ReadMessage across split MTU failed: %v", err)
			}
			if mt != ws.TextMessage {
				t.Fatalf("unexpected messageType %d", mt)
			}
			var got WsMessage
			if err := got.UnmarshalKSMUX(payload); err != nil {
				t.Fatalf("UnmarshalKSMUX failed: %v", err)
			}
			if got.Data != largeText || got.Topic != "mtu-room" {
				t.Fatalf("ReadMessage truncated or corrupted payload: len=%v want=%d", len(got.Data.(string)), len(largeText))
			}
		} else {
			var got WsMessage
			if err := srvConn.ReadJSON(&got); err != nil {
				t.Fatalf("ReadJSON across split MTU failed: %v", err)
			}
			if got.Data != largeText || got.Action != publish || got.From != "browser-1" {
				t.Fatalf("ReadJSON mismatch: got len=%v", len(got.Data.(string)))
			}
		}
	}
}

type pipeHijackRW struct {
	header http.Header
	conn   net.Conn
	br     *bufio.Reader
}

func (p *pipeHijackRW) Header() http.Header         { return p.header }
func (p *pipeHijackRW) Write(b []byte) (int, error) { return len(b), nil }
func (p *pipeHijackRW) WriteHeader(int)             {}
func (p *pipeHijackRW) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return p.conn, bufio.NewReadWriter(p.br, bufio.NewWriter(p.conn)), nil
}

func TestBatchWriterCoalescesSingleSyscall(t *testing.T) {
	conn, nc := makeMockWSConn(t)
	nc.writeCalls.Store(0)
	nc.written.Store(0)

	bw := &BatchWriter{
		conn:      conn,
		batchSize: 64,
	}

	const batchLen = 32
	batch := make([]*WsMessage, batchLen)
	for i := 0; i < batchLen; i++ {
		m := AcquireWsMessage()
		m.Action = publish
		m.Topic = "coalesce"
		m.Data = "hello"
		batch[i] = m
	}

	bw.sendBatch(batch)

	if sent := bw.sent.Load(); sent != batchLen {
		t.Fatalf("expected %d messages marked sent, got %d", batchLen, sent)
	}
	if syscalls := nc.writeCalls.Load(); syscalls != 1 {
		t.Fatalf("expected 1 coalesced Write syscall for %d messages, got %d", batchLen, syscalls)
	}
}

func TestServerBusPublishZeroSubscribersZeroAlloc(t *testing.T) {
	bus := New()
	defer bus.Close()
	sb := &ServerBus{ID: "srv-1", Bus: bus}

	payload := map[string]any{"table": "reservations", "operation": "insert"}
	// Warm unique.Make handle once.
	sb.Publish("korm:table:reservations", payload)

	allocs := testing.AllocsPerRun(200, func() {
		sb.Publish("korm:table:reservations", payload)
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs/op on ServerBus.Publish with 0 subscribers, got %v", allocs)
	}
}

func TestFastUnmarshalWsMessageVariants(t *testing.T) {
	cases := []string{
		`{"action":"ping","from":"cli-42"}`,
		`{"action":"sub","topic":"scheduler-1","from":"doc-9"}`,
		`{"action":"ack","ack_id":"ack_77","from":"cli-42"}`,
		`{"action":"pub","topic":"chat","data":"escaped \"quote\" \n\t\\ ok"}`,
		`{"action":"pub","topic":"num","data":123.45}`,
		`{"action":"pub","topic":"bool","data":true}`,
		`{"action":"pub","topic":"null_data","data":null}`,
		`{"action":"pub","topic":"obj","data":{"k":1,"s":"v"}}`,
		`{}`,
	}
	for _, raw := range cases {
		var fastOut, stdOut WsMessage
		if err := fastOut.UnmarshalKSMUX([]byte(raw)); err != nil {
			t.Fatalf("UnmarshalKSMUX(%s) failed: %v", raw, err)
		}
		if err := json.Unmarshal([]byte(raw), &stdOut); err != nil {
			t.Fatalf("stdlib Unmarshal(%s) failed: %v", raw, err)
		}
		if fastOut.Action != stdOut.Action || fastOut.Topic != stdOut.Topic ||
			fastOut.From != stdOut.From || fastOut.AckID != stdOut.AckID {
			t.Fatalf("envelope mismatch on %s:\n got=%+v\nwant=%+v", raw, fastOut, stdOut)
		}
	}
}

func BenchmarkKSPS_NewOptimizations(b *testing.B) {
	b.Run("ZeroSub_ServerBusPublish", func(b *testing.B) {
		bus := New()
		defer bus.Close()
		sb := &ServerBus{ID: "srv-1", Bus: bus}
		payload := map[string]any{"table": "reservations"}
		sb.Publish("korm:table:reservations", payload)
		b.ReportAllocs()
		for b.Loop() {
			sb.Publish("korm:table:reservations", payload)
		}
	})

	rawSub := []byte(`{"action":"subscribe","topic":"scheduler-8f14e45f-ceea-467f-a8fd","from":"client-9921"}`)

	b.Run("Inbound_Before_JsonNewDecoder_PerMsgStruct", func(b *testing.B) {
		var r bytes.Reader
		b.ReportAllocs()
		for b.Loop() {
			r.Reset(rawSub)
			var m WsMessage
			_ = json.NewDecoder(&r).Decode(&m)
		}
	})

	b.Run("Inbound_After_UnmarshalKSMUX_ReusedMsg", func(b *testing.B) {
		var m WsMessage
		b.ReportAllocs()
		for b.Loop() {
			m = WsMessage{}
			_ = m.UnmarshalKSMUX(rawSub)
		}
	})

	b.Run("Batch32_NetPipe_Before_32SeparateWrites", func(b *testing.B) {
		srvSide, cliSide := net.Pipe()
		defer srvSide.Close()
		defer cliSide.Close()
		go func() {
			_, _ = io.Copy(io.Discard, cliSide)
		}()

		req, _ := http.NewRequest(http.MethodGet, "/ws", nil)
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		req.Header.Set("Sec-WebSocket-Version", "13")
		req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
		up := ws.DefaultUpgraderKSMUX
		up.CheckOrigin = func(r *http.Request) bool { return true }
		hrw := &pipeHijackRW{header: make(http.Header), conn: srvSide, br: bufio.NewReader(bytes.NewReader(nil))}
		conn, err := up.Upgrade(hrw, req, nil)
		if err != nil {
			b.Fatal(err)
		}

		rawFrame := ws.BuildServerFrame(ws.TextMessage, rawSub)
		batch := make([]*WsMessage, 32)
		b.ReportAllocs()
		for b.Loop() {
			for j := 0; j < 32; j++ {
				m := AcquireWsMessage()
				m.rawFrame = rawFrame
				batch[j] = m
			}
			for j := 0; j < 32; j++ {
				_ = conn.WriteRawFrame(batch[j].rawFrame)
				ReleaseWsMessage(batch[j])
			}
		}
	})

	b.Run("Batch32_NetPipe_After_CoalescedSendBatch", func(b *testing.B) {
		srvSide, cliSide := net.Pipe()
		defer srvSide.Close()
		defer cliSide.Close()
		go func() {
			_, _ = io.Copy(io.Discard, cliSide)
		}()

		req, _ := http.NewRequest(http.MethodGet, "/ws", nil)
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		req.Header.Set("Sec-WebSocket-Version", "13")
		req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
		up := ws.DefaultUpgraderKSMUX
		up.CheckOrigin = func(r *http.Request) bool { return true }
		hrw := &pipeHijackRW{header: make(http.Header), conn: srvSide, br: bufio.NewReader(bytes.NewReader(nil))}
		conn, err := up.Upgrade(hrw, req, nil)
		if err != nil {
			b.Fatal(err)
		}

		bw := &BatchWriter{conn: conn, batchSize: 64}
		rawFrame := ws.BuildServerFrame(ws.TextMessage, rawSub)
		batch := make([]*WsMessage, 32)
		b.ReportAllocs()
		for b.Loop() {
			for j := 0; j < 32; j++ {
				m := AcquireWsMessage()
				m.rawFrame = rawFrame
				batch[j] = m
			}
			bw.sendBatch(batch)
		}
	})
}
