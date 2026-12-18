package main

// ─── Games-only traffic ────────────────────────────────────────────────────────
//
// VoxelPort relays carry games and nothing else: Minecraft on a free tunnel, any
// game on a Supporter's (see the Supporters section below). Every public port
// checks that what arrives looks like the protocol that port is for, and drops
// anything else before the host ever hears about it. On a free tunnel:
//
//   - Java (TCP): the connection's first packet must be a Minecraft Handshake
//     (1.7+, next_state 1 status / 2 login / 3 transfer) or a pre-1.7 server-list
//     ping (first byte 0xFE). Anything else — HTTP, TLS, SSH, SOCKS, a port
//     scanner's probe — is closed without a "connect" ever reaching the host.
//   - Bedrock (UDP, RakNet): a new session's first datagram must be a RakNet
//     offline packet carrying RakNet's 16-byte offline magic (Unconnected Ping or
//     Open Connection Request 1/2). After that, only RakNet datagrams (ACK, NACK,
//     frame sets: high bit set) or more offline packets pass.
//   - Voice (UDP): every datagram must carry the header of Simple Voice Chat
//     (magic byte 0xFF, 16-byte player UUID) or Plasmo Voice (int 0x4E9004E9,
//     packet id, 16-byte secret, 8-byte timestamp).
//
// This only looks at how traffic starts and at fixed headers: the rest is the
// game's own (often encrypted) data and is never parsed. It changes nothing on
// the wire for real players or for the host's app.

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"time"
)

// maxGateHandshakeLen caps the Java Handshake the gate will read. Larger than the asleep path's cap:
// a Handshake can legitimately carry more than a vanilla address, e.g. Forge markers or a
// BungeeCord-forwarded address with the player's UUID and skin properties.
const maxGateHandshakeLen = 8 << 10

// raknetMagic is RakNet's "offline message ID", present in every unconnected/offline packet.
var raknetMagic = []byte{0x00, 0xff, 0xff, 0x00, 0xfe, 0xfe, 0xfe, 0xfe, 0xfd, 0xfd, 0xfd, 0xfd, 0x12, 0x34, 0x56, 0x78}

// readMinecraftOpening reads a new Java connection's first packet within timeout and reports whether
// it is Minecraft, along with every byte consumed from conn so far: those must be forwarded to the
// host unchanged, ahead of anything read later.
func readMinecraftOpening(conn net.Conn, timeout time.Duration) ([]byte, bool) {
	var got bytes.Buffer
	conn.SetReadDeadline(time.Now().Add(timeout))
	intent := classifyHandshake(io.TeeReader(conn, &got), maxGateHandshakeLen)
	return got.Bytes(), intent != intentUnknown
}

// raknetOffline reports whether p is a client-sent RakNet offline packet: Unconnected Ping
// (0x01/0x02: id, 8-byte time, magic) or Open Connection Request 1/2 (0x05/0x07: id, magic).
func raknetOffline(p []byte) bool {
	if len(p) == 0 {
		return false
	}
	switch p[0] {
	case 0x01, 0x02:
		return len(p) >= 25 && bytes.Equal(p[9:25], raknetMagic)
	case 0x05, 0x07:
		return len(p) >= 17 && bytes.Equal(p[1:17], raknetMagic)
	}
	return false
}

// raknetAllowed reports whether a datagram may pass on the Bedrock channel. A session that does not
// exist yet must open with an offline packet; an existing one may also send connected RakNet
// datagrams (frame sets 0x80-0x8f, NACK 0xa0, ACK 0xc0: all have the high bit set).
func raknetAllowed(p []byte, established bool) bool {
	if raknetOffline(p) {
		return true
	}
	return established && len(p) > 0 && p[0]&0x80 != 0
}

// voiceAllowed reports whether a datagram carries a Simple Voice Chat or Plasmo Voice header.
func voiceAllowed(p []byte) bool {
	// Simple Voice Chat: 0xFF, 16-byte player UUID, then a VarInt-framed payload (at least one byte).
	if len(p) >= 19 && p[0] == 0xFF {
		return true
	}
	// Plasmo Voice: int32 0x4E9004E9, packet id, 16-byte secret, int64 timestamp (29 bytes), then the body.
	return len(p) >= 29 && p[0] == 0x4E && p[1] == 0x90 && p[2] == 0x04 && p[3] == 0xE9
}

// ─── Supporters: any game, but no other services ────────────────────────────────
//
// A Supporter's tunnel may carry other games' multiplayer, whose protocols are too many to recognize.
// Instead, its traffic is checked against the opening bytes of well-known services that are not
// games, which the terms of use do not allow over a tunnel: websites (HTTP, HTTP/2, TLS, HTTP/3/QUIC),
// remote shells and desktops (SSH, RDP), proxies and VPNs (SOCKS, HTTP CONNECT, OpenVPN, WireGuard),
// file sharing (SMB, BitTorrent) and databases (PostgreSQL, Redis). Minecraft is always allowed.
// This stops ordinary tools; it cannot stop a protocol deliberately disguised as something else.

// readGameOpening reads a Supporter's new TCP connection's first chunk within timeout and reports
// whether it may continue, along with the bytes read (to be forwarded unchanged).
func readGameOpening(conn net.Conn, timeout time.Duration) ([]byte, bool) {
	buf := make([]byte, 4096)
	conn.SetReadDeadline(time.Now().Add(timeout))
	n, _ := conn.Read(buf)
	if n == 0 {
		return nil, false
	}
	return buf[:n], !nonGameTCP(buf[:n])
}

var httpMethods = []string{"GET ", "POST ", "PUT ", "HEAD ", "DELETE ", "OPTIONS ", "PATCH ", "CONNECT ", "TRACE ", "PRI * HTTP/2"}

// nonGameTCP reports whether a TCP connection's first bytes are a known non-game service's.
func nonGameTCP(p []byte) bool {
	for _, m := range httpMethods {
		if bytes.HasPrefix(p, []byte(m)) {
			return true // HTTP/1.x, an HTTP proxy's CONNECT, or the HTTP/2 preface
		}
	}
	switch {
	case len(p) >= 3 && p[0] == 0x16 && p[1] == 0x03 && p[2] <= 0x04:
		return true // TLS ClientHello record (HTTPS and anything else over TLS)
	case bytes.HasPrefix(p, []byte("SSH-")):
		return true
	case len(p) >= 3 && p[0] == 0x05 && p[1] > 0 && len(p) == 2+int(p[1]):
		return true // SOCKS5 greeting: version, method count, methods
	case len(p) >= 9 && p[0] == 0x04 && (p[1] == 0x01 || p[1] == 0x02) && p[len(p)-1] == 0x00:
		return true // SOCKS4/4a request: version, command, port, address, NUL-terminated user id
	case len(p) >= 7 && p[0] == 0x03 && p[1] == 0x00 && int(binary.BigEndian.Uint16(p[2:4])) == len(p) && p[5] == 0xE0:
		return true // RDP: TPKT header carrying an X.224 Connection Request
	case len(p) >= 8 && (bytes.Equal(p[4:8], []byte{0xFF, 'S', 'M', 'B'}) || bytes.Equal(p[4:8], []byte{0xFE, 'S', 'M', 'B'})):
		return true // SMB1/SMB2 over NetBIOS session framing
	case len(p) >= 3 && int(binary.BigEndian.Uint16(p[0:2])) == len(p)-2 && (p[2] == 0x38 || p[2] == 0x50):
		return true // OpenVPN over TCP: length-prefixed P_CONTROL_HARD_RESET_CLIENT_V2/V3
	case bytes.HasPrefix(p, []byte("\x13BitTorrent protocol")):
		return true
	case len(p) >= 8 && int(binary.BigEndian.Uint32(p[0:4])) == len(p) &&
		(bytes.Equal(p[4:8], []byte{0x00, 0x03, 0x00, 0x00}) || bytes.Equal(p[4:8], []byte{0x04, 0xd2, 0x16, 0x2f})):
		return true // PostgreSQL StartupMessage or SSLRequest
	case len(p) >= 4 && p[0] == '*' && p[1] >= '1' && p[1] <= '9' && bytes.Contains(p, []byte("\r\n$")):
		return true // Redis (RESP command array)
	}
	return false
}

// nonGameUDP reports whether a datagram is a known non-game service's.
func nonGameUDP(p []byte) bool {
	switch {
	case len(p) >= 4 && p[0] >= 1 && p[0] <= 4 && p[1] == 0 && p[2] == 0 && p[3] == 0 &&
		(len(p) == 148 || len(p) == 92 || len(p) == 64 || (p[0] == 4 && len(p) >= 32 && (len(p)-32)%16 == 0)):
		return true // WireGuard: handshake initiation (148), response (92), cookie (64) or transport data
	case len(p) >= 1200 && p[0]&0xC0 == 0xC0 && quicVersion(p[1:5]):
		return true // QUIC Initial (HTTP/3 and other QUIC services): long header, padded to 1200+ bytes
	case p0Is(p, 0x38) && (len(p) == 14 || len(p) == 42 || len(p) == 54):
		return true // OpenVPN P_CONTROL_HARD_RESET_CLIENT_V2, with no / SHA1 / SHA256 tls-auth
	}
	return false
}

func p0Is(p []byte, b byte) bool { return len(p) > 0 && p[0] == b }

// quicVersion reports whether v is QUIC version 1 (RFC 9000), 2 (RFC 9369) or an IETF draft.
func quicVersion(v []byte) bool {
	if len(v) < 4 {
		return false
	}
	n := binary.BigEndian.Uint32(v)
	return n == 0x00000001 || n == 0x6b3343cf || n&0xFFFFFF00 == 0xFF000000
}
