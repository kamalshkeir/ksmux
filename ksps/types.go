package ksps

import (
	"sync"
	"sync/atomic"
	"time"
	"unique"
	"weak"

	"github.com/kamalshkeir/ksmux/ws"
)

// WsMessage pool for zero-allocation message creation
var wsMessagePool = sync.Pool{
	New: func() interface{} {
		return &WsMessage{}
	},
}

// AcquireWsMessage gets a WsMessage from the pool
func AcquireWsMessage() *WsMessage {
	return wsMessagePool.Get().(*WsMessage)
}

// ReleaseWsMessage returns a WsMessage to the pool
func ReleaseWsMessage(m *WsMessage) {
	// Reset all fields
	m.Action = ""
	m.Topic = ""
	m.From = ""
	m.To = ""
	m.ID = ""
	m.Data = nil
	m.Error = ""
	m.AckID = ""
	m.Status = nil
	m.Responses = nil
	m.rawFrame = nil
	wsMessagePool.Put(m)
}

// Bus - Le pub/sub le plus rapide possible en Go 1.24
type Bus struct {
	// Swiss Tables (Go 1.24) + unique handles pour performance maximale
	topics map[unique.Handle[string]]*dataTopic

	// Weak pointers pour auto-cleanup
	subscribers map[uint64]weak.Pointer[subscriber]

	// WebSocket central registry (une seule goroutine par client)
	wsConns   map[string]*wsConnection
	wsConnsMu sync.RWMutex

	// WebSocket subscribers par topic (optimisé)
	wsSubscribers map[unique.Handle[string]]*wsTopicData

	// Atomic ID generator
	nextID atomic.Uint64

	// ACK system
	ackRequests map[string]*ackRequest // ackID -> request
	ackMu       sync.RWMutex

	// RWMutex pour lectures concurrentes optimales
	mu sync.RWMutex

	// Worker pool avec work stealing
	workers *workerPool

	// Done channel pour arrêter les goroutines
	done      chan struct{}
	closeOnce sync.Once
}

// dataTopic - Optimisé pour cache locality
type dataTopic struct {
	// Hot path data (première cache line - 64 bytes)
	active atomic.Bool // 1 byte
	_      [63]byte    // padding pour cache line alignment

	// Cold path data (deuxième cache line)
	compacting  atomic.Bool // Empêcher les tempêtes de compaction
	eventCh     chan any
	stopCh      chan struct{}
	subscribers []weak.Pointer[subscriber]
	mu          sync.RWMutex // Pour subscribers slice
}

// wsTopicData - Données WebSocket par topic (cache-aligned)
type wsTopicData struct {
	// Hot path (première cache line)
	active atomic.Bool // 1 byte
	_      [63]byte    // padding

	// Cold path
	connections map[string]*wsConnection // clientID -> connection
	mu          sync.RWMutex
}

// wsConnection - Connection WebSocket optimisée avec batching
type wsConnection struct {
	id          string
	conn        *ws.Conn
	topics      map[unique.Handle[string]]bool // topics subscribed
	batchWriter *BatchWriter                   // High-performance batched writer
	active      atomic.Bool
	mu          sync.RWMutex
}

// WsMessage - Message WebSocket optimisé
type WsMessage struct {
	Action    string                 `json:"action"`
	Topic     string                 `json:"topic,omitempty"`
	Data      any                    `json:"data,omitempty"`
	From      string                 `json:"from,omitempty"`
	To        string                 `json:"to,omitempty"`
	ID        string                 `json:"id,omitempty"`    // Pour compatibilité pong/ID
	Error     string                 `json:"error,omitempty"` // Pour compatibilité messages d'erreur
	AckID     string                 `json:"ack_id,omitempty"`
	Status    map[string]bool        `json:"status,omitempty"`
	rawFrame  []byte                 // optional pre-framed server WS payload for broadcasts
	Responses map[string]AckResponse `json:"responses,omitempty"`
}

type Message struct {
	Data          any    `json:"data"`
	From          string `json:"from"`
	internalAckID string
}

// ackRequest - Requête d'acknowledgment
type ackRequest struct {
	remaining atomic.Int32
	id        string
	timestamp time.Time
	timeout   time.Duration
	ackCh     chan AckResponse
	clientIDs []string        // clients qui doivent répondre
	received  map[string]bool // clientID -> ack reçu
	closed    bool
	mu        sync.RWMutex
}

// AckResponse - Réponse d'acknowledgment
type AckResponse struct {
	AckID    string `json:"ack_id"`
	ClientID string `json:"client_id"`
	Success  bool   `json:"success"`
	Error    string `json:"error,omitempty"`
}

// Ack - Handle pour attendre les acknowledgments (serveur)
type Ack struct {
	id      string
	request *ackRequest
	bus     *Bus
}

// ClientAck - Handle pour attendre les acknowledgments côté client
type ClientAck struct {
	id        string
	client    *Client
	timeout   time.Duration
	responses chan map[string]AckResponse // Réponses du serveur
	status    chan map[string]bool        // Statut du serveur
	cancelled atomic.Bool
	done      chan struct{}
}

// subscriber - Structure optimisée
type subscriber struct {
	id       uint64
	callback func(Message, func())
	topic    unique.Handle[string]
	active   atomic.Bool
}

// workerPool - Pool de workers avec work stealing
type workerPool struct {
	workers []chan func()
	next    atomic.Uint64
	size    int
	done    chan struct{}
}
