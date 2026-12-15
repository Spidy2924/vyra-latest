package relay

import (
	"log"
	"net/http"

	"github.com/gorilla/websocket"
	"github.com/unblink/unblink/node"
)

// StartWebSocketServerAsync starts the WebSocket server for node and worker connections and returns the server
func StartWebSocketServerAsync(r *Relay, addr string) (*http.Server, error) {
	mux := http.NewServeMux()

	// Node connections
	mux.HandleFunc("/node/connect", r.handleNodeWebSocket)

	// Worker connections
	mux.HandleFunc("/worker/connect", r.cvWorkerRegistry.HandleWebSocket)
	mux.HandleFunc("/worker/frames/", r.storageManager.HandleFrameDownload)

	// Snapshot upload — adapter RELAY_HTTP_BASE defaults to port 9020 (this server),
	// so expose the upload endpoint here in addition to the HTTP API (port 8020).
	mux.HandleFunc("/cv/upload-snapshot", func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		handleUploadSnapshot(w, req, r)
	})

	server := &http.Server{
		Addr:    addr,
		Handler: mux,
	}

	log.Printf("[Relay] WebSocket server listening on %s (nodes + workers)", addr)
	go func() {
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("[Relay] WebSocket server error: %v", err)
		}
	}()

	return server, nil
}

// handleNodeWebSocket handles WebSocket upgrade requests from nodes
func (r *Relay) handleNodeWebSocket(w http.ResponseWriter, req *http.Request) {
	// Configure WebSocket upgrader
	upgrader := websocket.Upgrader{
		ReadBufferSize:  65536, // 64 KB — needed for high-res (720p+) stream throughput
		WriteBufferSize: 65536,
		CheckOrigin: func(req *http.Request) bool {
			// Nodes are native clients and send no Origin; a browser origin must
			// be on the allowlist.
			allowed := OriginAllowed(req, r.config.AllowedOrigins)
			if !allowed {
				log.Printf("[Relay] Rejected node WebSocket origin %q", req.Header.Get("Origin"))
			}
			return allowed
		},
	}

	// Upgrade HTTP connection to WebSocket
	wsConn, err := upgrader.Upgrade(w, req, nil)
	if err != nil {
		log.Printf("[Relay] WebSocket upgrade failed from %s: %v", req.RemoteAddr, err)
		return
	}

	// Wrap WebSocket connection in our adapter
	transport := node.NewWebSocketConn(wsConn)

	// Create NodeConn (same structure as TCP)
	nodeConn := &NodeConn{
		conn:        transport,
		relay:       r,
		bridges:     make(map[string]*Bridge),
		bridgeChans: make(map[string]chan []byte),
		shutdown:    make(chan struct{}),
	}

	log.Printf("[Relay] WebSocket connection from %s", req.RemoteAddr)

	// Run protocol handler (unchanged from TCP version)
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		if err := nodeConn.Run(); err != nil {
			log.Printf("[Relay] Connection error: %v", err)
		}
		r.removeNode(nodeConn)
		log.Printf("[Relay] WebSocket connection closed from %s", req.RemoteAddr)
	}()
}
