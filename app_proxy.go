package main

import (
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"net"
	"sort"
	"strings"
	"sync"
	"time"
)

// AppProxy acts like an HDHomeRun app
type AppProxy struct {
	codec    *MessageCodec // Encode is stateless, so one is shared by all peers
	tcpMutex sync.Mutex    // guards peers
	peers    map[*tunerPeer]struct{}
	backendRouter
}

// tunerPeer is one connected TunerProxy. Replies go back over the connection
// the query came in on, so several TunerProxies (one per client VLAN) can
// share an AppProxy.
type tunerPeer struct {
	conn    net.Conn
	writeMu sync.Mutex // tunarr and HDHR replies are written from different goroutines
}

// NewAppProxy creates a new AppProxy
func NewAppProxy(store *configStore) *AppProxy {
	return &AppProxy{
		codec: NewMessageCodec(),
		backendRouter: backendRouter{
			name:  "AppProxy",
			store: store,
		},
	}
}

// Run starts the app proxy server
// bindAddr: address to listen on (e.g., "0.0.0.0" or "192.168.1.5")
// directIP: if provided, listen for UDP broadcasts and proxy directly to this HDHomeRun IP
// cfg: configuration object for tuning parameters
func (ap *AppProxy) Run(ctx context.Context, bindAddr, directIP string, store *configStore) error {
	cfg := store.Get()
	ap.directHDHRIP = directIP
	ap.useTunarrOnly = cfg.Tunarr.UseTunarrOnly

	// Initialize Tunarr backend if enabled
	if cfg.Tunarr.Enabled {
		ap.tunarr = NewTunarrBackend(cfg.Tunarr.Host, cfg.Tunarr.Port, cfg.Tunarr.HttpTimeout)
		if ap.checkTunarr(ctx) {
			slog.Info("Tunarr backend available", "host", cfg.Tunarr.Host, "port", cfg.Tunarr.Port)
		} else {
			slog.Warn("Tunarr backend not available", "host", cfg.Tunarr.Host, "port", cfg.Tunarr.Port, "err", ap.Stats().Tunarr.Err)
			if cfg.Tunarr.UseTunarrOnly {
				return fmt.Errorf("tunarr backend required but not available")
			}
		}
	}

	if ap.tunarr != nil {
		go ap.watchTunarr(ctx)
	}

	// HDHR HTTP API on :5004 (discover, lineup, and Tunarr streams)
	go serveHDHREndpoints(ctx, bindAddr, NewHDHREndpointServer(store, ap, ap.tunarr))
	ap.startM3U(ctx, bindAddr, ap)

	if store.Get().LogActiveConnectionsInterval > 0 {
		go ap.logActiveConnections(ctx, store)
	}

	if directIP != "" || (ap.tunarr != nil && ap.useTunarrOnly) {
		// Direct mode: listen for UDP broadcasts and proxy to the HDHomeRun/Tunarr directly
		return ap.runDirectMode(ctx, bindAddr, cfg)
	} else {
		// Tuner proxy mode: listen for TCP connections from the tuner proxy
		return ap.runTunerProxyMode(ctx, bindAddr, cfg)
	}
}

// runDirectMode listens for UDP broadcast queries and sends them directly to HDHomeRun
func (ap *AppProxy) runDirectMode(ctx context.Context, bindAddr string, cfg *Config) error {
	if bindAddr == "" {
		bindAddr = "0.0.0.0"
	}

	addr := net.JoinHostPort(bindAddr, fmt.Sprintf("%d", HDHomeRunDiscoveryUDPPort))
	udpAddr, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		return err
	}

	conn, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		return err
	}
	defer conn.Close()

	slog.Info("App proxy listening for UDP broadcasts", "addr", addr, "direct_hdhomerun_ip", ap.directHDHRIP)

	buf := make([]byte, ap.store.Get().GetUDPReadBuffSize())

	for {
		select {
		case <-ctx.Done():
			return nil
		default:
		}

		conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		n, remoteAddr, err := conn.ReadFromUDP(buf)
		if err != nil {
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				continue
			}
			select {
			case <-ctx.Done():
				return nil
			default:
				slog.Error("Error reading UDP", "err", err)
				continue
			}
		}

		if n > 0 {
			slog.Debug("Request received from app", "bytes", n, "source", remoteAddr.String())

			// Forward the query to HDHR/Tunarr backend
			// Copy: buf is reused by the next read while this goroutine runs.
			go ap.forwardToBackend(append([]byte(nil), buf[:n]...), remoteAddr, conn, ctx)
		}
	}
}

// runTunerProxyMode listens for TCP connections from the tuner proxy
func (ap *AppProxy) runTunerProxyMode(ctx context.Context, bindAddr string, cfg *Config) error {
	if bindAddr == "" {
		bindAddr = "0.0.0.0"
	}

	addr := net.JoinHostPort(bindAddr, fmt.Sprintf("%d", cfg.GetTCPPort()))
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	defer listener.Close()

	slog.Info("App proxy listening for tuner proxy", "addr", addr)
	ap.setLink(false, "")

	// Accept connections in a goroutine
	go func() {
		for {
			select {
			case <-ctx.Done():
				listener.Close()
				return
			default:
			}

			conn, err := listener.Accept()
			if err != nil {
				select {
				case <-ctx.Done():
					return
				default:
					slog.Error("Error accepting connection", "err", err)
				}
				continue
			}

			go ap.handleTunerProxyConnection(ctx, conn)
		}
	}()

	<-ctx.Done()
	return nil
}

// handleTunerProxyConnection handles a connection from the tuner proxy
func (ap *AppProxy) handleTunerProxyConnection(ctx context.Context, conn net.Conn) {
	defer conn.Close()

	peername := conn.RemoteAddr()
	peer := &tunerPeer{conn: conn}
	ap.addPeer(peer)
	defer ap.removePeer(peer)
	slog.Info("Tuner proxy connected", "addr", peername)

	codec := NewMessageCodec()
	buf := make([]byte, ap.store.Get().GetUDPReadBuffSize())

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		n, err := conn.Read(buf)
		if err != nil {
			slog.Info("Tuner proxy disconnected", "addr", peername)
			return
		}

		if n > 0 {
			slog.Debug("Request received from tuner proxy", "bytes", n, "addr", peername)
			codec.Decode(buf[:n], func(msg []byte) { ap.onReceivedMessage(peer, msg) })
		}
	}
}

func (ap *AppProxy) addPeer(p *tunerPeer) {
	ap.tcpMutex.Lock()
	if ap.peers == nil {
		ap.peers = map[*tunerPeer]struct{}{}
	}
	ap.peers[p] = struct{}{}
	ap.tcpMutex.Unlock()
	ap.updateLink()
}

func (ap *AppProxy) removePeer(p *tunerPeer) {
	ap.tcpMutex.Lock()
	delete(ap.peers, p)
	ap.tcpMutex.Unlock()
	ap.updateLink()
}

// updateLink reports the link as up while any TunerProxy is connected, with
// every connected peer listed.
func (ap *AppProxy) updateLink() {
	ap.tcpMutex.Lock()
	addrs := make([]string, 0, len(ap.peers))
	for p := range ap.peers {
		addrs = append(addrs, p.conn.RemoteAddr().String())
	}
	ap.tcpMutex.Unlock()
	sort.Strings(addrs)
	ap.setLink(len(addrs) > 0, strings.Join(addrs, ", "))
}

// onReceivedMessage handles a message from the tuner proxy
func (ap *AppProxy) onReceivedMessage(peer *tunerPeer, msg []byte) {
	if len(msg) < 6 {
		slog.Warn("Invalid message: too short", "len", len(msg))
		return
	}

	// Unpack the message
	sourceAddr := msg[0:4]
	sourcePort := binary.BigEndian.Uint16(msg[4:6])
	queryData := msg[6:]

	for _, reply := range ap.emulatedDiscoverReplies(queryData, net.IP(sourceAddr)) {
		ap.reply(peer, sourceAddr, sourcePort, reply)
	}
	if ap.tunarr != nil && ap.useTunarrOnly {
		return
	}

	// Perform the query
	ap.queryTuner(queryData, func(replyData []byte) {
		ap.reply(peer, sourceAddr, sourcePort, replyData)
	})
}

// queryTuner sends a broadcast query to tuners
func (ap *AppProxy) queryTuner(queryData []byte, callback func([]byte)) {
	go func() {
		broadcastAddr, err := net.ResolveUDPAddr("udp", fmt.Sprintf("255.255.255.255:%d", HDHomeRunDiscoveryUDPPort))
		if err != nil {
			slog.Error("Error resolving broadcast address", "err", err)
			return
		}

		localAddr, err := net.ResolveUDPAddr("udp", "0.0.0.0:0")
		if err != nil {
			slog.Error("Error resolving local address", "err", err)
			return
		}

		conn, err := net.ListenUDP("udp", localAddr)
		if err != nil {
			slog.Error("Error creating UDP socket", "err", err)
			return
		}
		defer conn.Close()

		_, err = conn.WriteTo(queryData, broadcastAddr)
		if err != nil {
			slog.Error("Error sending broadcast query", "err", err)
			return
		}

		conn.SetReadDeadline(time.Now().Add(time.Duration(ap.store.Get().GetUDPReadTimeout()) * time.Millisecond))
		buf := make([]byte, ap.store.Get().GetUDPReadBuffSize())
		replied := false
		for {
			n, _, err := conn.ReadFromUDP(buf)
			if err != nil {
				if netErr, ok := err.(net.Error); !ok || !netErr.Timeout() {
					slog.Error("Error reading UDP response", "err", err)
					ap.recordHDHR(err.Error())
				} else if !replied {
					ap.recordHDHR(fmt.Sprintf("no HDHomeRun answered the broadcast within %dms", ap.store.Get().GetUDPReadTimeout()))
				}
				return
			}
			if n > 0 {
				replied = true
				ap.recordHDHR("")
				slog.Debug("Reply received from tuner", "bytes", n)
				callback(buf[:n])
			}
		}
	}()
}

// reply sends a reply message back to the tuner proxy that asked
func (ap *AppProxy) reply(peer *tunerPeer, sourceAddr []byte, sourcePort uint16, replyData []byte) {
	// Pack up the reply
	replyMsg := make([]byte, 6+len(replyData))
	copy(replyMsg[0:4], sourceAddr)
	binary.BigEndian.PutUint16(replyMsg[4:6], sourcePort)
	copy(replyMsg[6:], replyData)

	// Encode and send
	encoded := ap.codec.Encode(replyMsg)
	peer.writeMu.Lock()
	_, err := peer.conn.Write(encoded)
	peer.writeMu.Unlock()
	if err != nil {
		// Closing ends the peer's read loop, which removes it.
		slog.Error("Error sending reply", "addr", peer.conn.RemoteAddr(), "err", err)
		peer.conn.Close()
	}
}
