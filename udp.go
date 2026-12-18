package main

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"log"
	"net"
	"sync"
	"time"
)

// Bedrock players (via Geyser on the host) speak RakNet over UDP. When a host
// registers with udp:true, the relay also listens for UDP on the tunnel's
// public port and bridges each remote address as a "session" over the same
// control WebSocket: udp{conn, ip?, data} frames in both directions, ip only
// on a session's first datagram, udp_close when either side gives up.

const (
	maxUDPSessionsPerTunnel = 256
	maxUDPSessionsPerIP     = 8
	maxUDPDatagram          = 2048 // RakNet MTU tops out around 1500
	udpSessionIdle          = 60 * time.Second
	udpSweepTick            = 15 * time.Second

	// Until a session has sent udpTrustPackets datagrams, the host may send
	// it at most udpPreTrustRatio×(bytes received)+udpPreTrustAllowance — so a
	// spoofed source address can't turn this relay into a traffic amplifier,
	// while a real client's handshake (a small ping answered by a pong carrying
	// the MOTD) still fits comfortably.
	udpTrustPackets      = 4
	udpPreTrustRatio     = 4
	udpPreTrustAllowance = 600
)

type udpSession struct {
	id       string
	raw      [16]byte // id as the 16 bytes a binary frame carries
	addr     *net.UDPAddr
	host     string
	lastSeen time.Time
	inPkts   int
	inBytes  int64
	outBytes int64
	anyGame  bool // opened on a Supporter's tunnel: any game's datagrams, not only RakNet (gate.go)
}

type udpState struct {
	conn  *net.UDPConn
	done  chan struct{}
	once  sync.Once
	voice bool // which wire message type/binary frame kind this channel uses — set once at creation, never changed

	mu     sync.Mutex
	byAddr map[string]*udpSession
	byID   map[string]*udpSession
	perIP  map[string]int // limitKey(player address) -> live sessions
}

func (u *udpState) close() {
	u.once.Do(func() {
		close(u.done)
		u.conn.Close()
	})
}

func (u *udpState) remove(s *udpSession) {
	if u.byID[s.id] != s {
		return
	}
	delete(u.byID, s.id)
	delete(u.byAddr, s.addr.String())
	key := limitKey(s.host)
	if u.perIP[key]--; u.perIP[key] <= 0 {
		delete(u.perIP, key)
	}
}

// startUDP opens the tunnel's legacy UDP listener on its public port (shared with the Java
// TCP port, or the host's sole UDP endpoint when it didn't ask for a separate Bedrock one).
func (c *client) startUDP() error {
	return c.startUDPChannel(c.publicPort, false)
}

// startUDPChannel opens a UDP listener on port and stores it as this tunnel's legacy/Bedrock
// channel (c.udp) or its separate Supporter Plus voice channel (c.voice), per isVoice. The two
// channels share this same session-tracking and admission logic but never share session ids:
// each has its own udpState, so a binary frame or JSON message naming a session id from one
// channel is simply not found when looked up against the other.
//
// This only binds the socket and stores it on c.udp/c.voice; it does not start the read/sweep
// loops. Registration binds every channel this host asked for while holding regSerialize, then
// starts every channel's goroutines together, only after the client is published and its "port"
// reply has gone out — see the registration code calling readUDPChannel/sweepUDPChannel. Starting
// them here instead would let a channel forward traffic (or tear down the client on a write
// failure) before the client exists in r.clients and before its own port reply is sent, which is
// exactly what registration's own ordering is built to prevent.
func (c *client) startUDPChannel(port int, isVoice bool) error {
	conn, err := net.ListenUDP("udp", &net.UDPAddr{Port: port})
	if err != nil {
		return err
	}
	u := &udpState{
		conn:   conn,
		done:   make(chan struct{}),
		voice:  isVoice,
		byAddr: map[string]*udpSession{},
		byID:   map[string]*udpSession{},
		perIP:  map[string]int{},
	}
	if isVoice {
		c.voice = u
	} else {
		c.udp = u
	}
	return nil
}

// readUDPChannel is the read loop for one UDP channel (legacy/Bedrock or voice), forwarding
// each datagram to the host as the wire message type and binary frame kind that channel uses.
func (c *client) readUDPChannel(u *udpState) {
	msgType, kind := "udp", frameUDP
	if u.voice {
		msgType, kind = "voice_udp", frameVoiceUDP
	}
	// Datagrams are read after room for a binary frame's header, so a v2 tunnel can send the buffer as it is.
	// The read buffer holds one byte more than the largest datagram this relay forwards, so a
	// datagram of exactly maxUDPDatagram bytes is never mistaken for an oversized one (n would
	// equal maxUDPDatagram either way) while anything larger is still detectably oversized
	// (n > maxUDPDatagram) rather than silently truncated to a valid-looking size.
	frame := make([]byte, frameHeaderLen+maxUDPDatagram)
	oversizeBuf := make([]byte, maxUDPDatagram+1)
	buf := frame[frameHeaderLen:]
	for {
		n, addr, err := u.conn.ReadFromUDP(oversizeBuf)
		if err != nil {
			select {
			case <-u.done:
				return
			default:
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			if isMessageTooLarge(err) {
				// Windows reports an over-size datagram as a read error instead of truncating
				// it (unlike Linux, which silently truncates to the buffer size): the datagram
				// is already gone either way, so just drop it and keep the listener alive.
				continue
			}
			log.Printf("[udp] port %d read: %v", u.conn.LocalAddr().(*net.UDPAddr).Port, err)
			// Ports are advertised at registration and cannot be withdrawn individually.
			c.endWith("udp-read-failed")
			c.close(c.rel)
			return
		}
		if n > maxUDPDatagram {
			continue
		}
		copy(buf[:n], oversizeBuf[:n])
		host := addr.IP.String()

		c.mu.Lock()
		blocked := c.blocked[host]
		c.mu.Unlock()
		if blocked {
			continue
		}

		u.mu.Lock()
		s := u.byAddr[addr.String()]
		// Games only (gate.go): voice must carry a Simple Voice Chat or Plasmo Voice header. Otherwise a free tunnel's
		// traffic must be RakNet, and only RakNet's offline handshake may open a session; a Supporter's (other games
		// allowed) must not look like a known non-game service. The rank is read once, when a session opens.
		allowed, anyGame := false, false
		if !u.voice {
			if s != nil {
				anyGame = s.anyGame
			} else {
				anyGame = c.rel.hasSupporter(c.id, "")
			}
		}
		switch {
		case u.voice:
			allowed = voiceAllowed(buf[:n])
		case anyGame:
			allowed = !nonGameUDP(buf[:n])
		default:
			allowed = raknetAllowed(buf[:n], s != nil)
		}
		if !allowed {
			u.mu.Unlock()
			c.droppedDatagrams.Add(1)
			continue
		}
		isNew := false
		if s == nil {
			if len(u.byID) >= maxUDPSessionsPerTunnel || u.perIP[limitKey(host)] >= maxUDPSessionsPerIP {
				u.mu.Unlock()
				continue
			}
			id, err := newID()
			if err != nil {
				u.mu.Unlock()
				continue
			}
			raw, _ := rawID(id)
			s = &udpSession{id: id, raw: raw, addr: addr, host: host, anyGame: anyGame}
			u.byAddr[addr.String()] = s
			u.byID[id] = s
			u.perIP[limitKey(host)]++
			isNew = true
		}
		s.lastSeen = time.Now()
		s.inPkts++
		s.inBytes += int64(n)
		id, raw := s.id, s.raw
		u.mu.Unlock()

		c.bytesIn.Add(int64(n))
		if c.bin {
			putFrameHeader(frame, kind, raw)
			c.sendFramed(frame[:frameHeaderLen+n])
			continue
		}
		m := Msg{Type: msgType, Conn: id, Data: base64.StdEncoding.EncodeToString(buf[:n])}
		if isNew {
			m.IP = host
		}
		c.send(m)
	}
}

// handleHostUDP sends a host's datagram (a JSON udp frame) back to the session's player, on the
// legacy/Bedrock channel.
func (c *client) handleHostUDP(m Msg) {
	data, err := base64.StdEncoding.DecodeString(m.Data)
	if err != nil {
		return
	}
	c.deliverUDP(m.Conn, data)
}

// deliverUDP sends a datagram the host produced for session id, on the legacy/Bedrock channel,
// to the player's address. Both the JSON udp frame and the binary frame end up here.
func (c *client) deliverUDP(id string, data []byte) bool {
	return c.deliverUDPOn(c.udp, id, data)
}

// deliverVoiceUDP is deliverUDP's counterpart for the separate Supporter Plus voice channel.
// Unlike the legacy/Bedrock channel, this re-checks the host's current rank on every datagram
// (not just at registration), so revoking Supporter Plus mid-session cuts voice off immediately
// instead of only blocking new registrations.
func (c *client) deliverVoiceUDP(id string, data []byte) bool {
	if !c.rel.hasVoice(c.id) {
		return false
	}
	return c.deliverUDPOn(c.voice, id, data)
}

// deliverUDPOn sends a datagram the host produced for session id, on channel u, to the player's
// address. It reports false for an empty or over-size datagram, a nil channel, or a session that
// doesn't exist on that specific channel — a session id from the other UDP channel never resolves
// here, since each channel keeps its own, independent session map.
func (c *client) deliverUDPOn(u *udpState, id string, data []byte) bool {
	if u == nil || len(data) == 0 || len(data) > maxUDPDatagram {
		return false
	}
	u.mu.Lock()
	s := u.byID[id]
	if s == nil {
		u.mu.Unlock()
		return false
	}
	if s.inPkts < udpTrustPackets && s.outBytes+int64(len(data)) > udpPreTrustRatio*s.inBytes+udpPreTrustAllowance {
		u.mu.Unlock()
		return true // dropped on purpose (see udpPreTrustRatio), which is not a malformed frame
	}
	s.outBytes += int64(len(data))
	addr := s.addr
	u.mu.Unlock()

	if _, err := u.conn.WriteToUDP(data, addr); err == nil {
		c.bytesOut.Add(int64(len(data)))
	}
	return true
}

// closeUDPSession forgets a session on the legacy/Bedrock channel; notifyHost tells the host it's gone.
func (c *client) closeUDPSession(id string, notifyHost bool) {
	c.closeUDPChannelSession(c.udp, id, notifyHost)
}

// closeUDPChannelSession is closeUDPSession's counterpart for an arbitrary channel (legacy/Bedrock
// or voice), sending the message type that channel uses ("udp_close" or "voice_udp_close").
func (c *client) closeUDPChannelSession(u *udpState, id string, notifyHost bool) {
	if u == nil {
		return
	}
	u.mu.Lock()
	s := u.byID[id]
	if s != nil {
		u.remove(s)
	}
	u.mu.Unlock()
	if s == nil || !notifyHost {
		return
	}
	msgType := "udp_close"
	if u.voice {
		msgType = "voice_udp_close"
	}
	c.send(Msg{Type: msgType, Conn: id})
}

// startVoice is called with regSerialize held, before publication, for a host that asked for
// Supporter Plus voice chat (or opted into it automatically and holds the rank). Unlike Bedrock,
// voice needs no TCP signaling listener — reservePort is only used to get a durable numeric
// port tied to this host's identity, and its TCP listener is closed immediately since nothing
// Java-side ever connects to it; only the UDP channel on that same port number is kept.
func (c *client) startVoice() error {
	if !c.rel.hasVoice(c.id) {
		return fmt.Errorf("Voice chat requires Supporter Plus. Ask the operator to assign your VoxelPort ID.")
	}
	if c.rel.ports == nil {
		return fmt.Errorf("Permanent voice ports require a relay data directory.")
	}
	id := fmt.Sprintf("%x", sha256.Sum256([]byte("voxelport/voice/"+c.id)))
	ln, port, err := c.rel.reservePort(id)
	if err != nil {
		return fmt.Errorf("Voice port unavailable: %w", err)
	}
	ln.Close()
	if err := c.startUDPChannel(port, true); err != nil {
		c.rel.releasePort(port)
		return fmt.Errorf("Voice UDP port %d unavailable: %w", port, err)
	}
	c.voicePort = port
	return nil
}

// sweepUDPChannel periodically closes sessions on channel u that have gone idle.
func (c *client) sweepUDPChannel(u *udpState) {
	t := time.NewTicker(udpSweepTick)
	defer t.Stop()
	for {
		select {
		case <-u.done:
			return
		case <-t.C:
		}
		var idle []string
		u.mu.Lock()
		for id, s := range u.byID {
			if time.Since(s.lastSeen) > udpSessionIdle {
				idle = append(idle, id)
			}
		}
		u.mu.Unlock()
		for _, id := range idle {
			c.closeUDPChannelSession(u, id, true)
		}
	}
}

// udpSessionCount is the number of live Bedrock sessions on this tunnel.
func (c *client) udpSessionCount() int {
	if c.udp == nil {
		return 0
	}
	c.udp.mu.Lock()
	defer c.udp.mu.Unlock()
	return len(c.udp.byID)
}
