package main

// ─── Rejecting players while the host's server is asleep ───────────────────────
//
// While a tunnel is asleep (the host's app stopped its idle Minecraft server but kept the tunnel up),
// a connecting player is answered by the relay itself and never bridged. To answer in a way the
// client actually understands, the relay reads the connection's first packet — the Handshake every
// 1.7+ client sends, or a legacy pre-1.7 client's 0xFE ping — and replies with the one packet that
// fits: a Login Disconnect for a join attempt, a Status Response for a server-list refresh, the legacy
// 0xFF kick for a legacy ping, and nothing at all for anything it cannot recognize. Only a join
// attempt wakes the server: a server-list refresh or a port scan is not evidence anyone wants to play.
// The relay never parses past the Handshake and never engages encryption or compression.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"time"
)

const (
	// asleepHandshakeReadTimeout bounds how long a connection may take to send its Handshake. A real
	// client sends it immediately; a silent or slow connection is closed as noise when this passes.
	asleepHandshakeReadTimeout = 3 * time.Second
	// asleepReplyWriteTimeout bounds writing the one reply packet to a stalled player socket.
	asleepReplyWriteTimeout = 2 * time.Second
	// asleepLingerTimeout bounds how long the relay waits for the client to close after the reply.
	asleepLingerTimeout = 2 * time.Second

	// maxAsleepHandshakeLen caps the Handshake packet the relay will read. Vanilla allows a 255-char
	// address (at most 765 UTF-8 bytes); modded clients append short markers ("\x00FML3\x00").
	maxAsleepHandshakeLen = 1024
)

// hostDevice is what a sleeping server's players are told it runs on, from the name the host's app registered with.
func hostDevice(client string) string {
	if strings.HasPrefix(client, "android/") {
		return "phone"
	}
	return "PC"
}

// asleepListText is what the server list shows for a sleeping server (it must fit two short MOTD lines).
// Looking does not wake it.
func asleepListText(device string) string {
	return "Sleeping to save resources on the host's " + device + ".\nJoin to wake it up."
}

// asleepJoinText is what a player is told after a join attempt, which does wake it.
func asleepJoinText(device string) string {
	wait := "about 20 seconds"
	if device == "phone" {
		wait = "about a minute" // a phone took about 45 seconds when measured
	}
	return "This server was sleeping to save resources on the host's " + device + ". It is waking up now: try joining again in " + wait + "."
}

type joinIntent int

const (
	intentUnknown    joinIntent = iota // malformed, unrecognized, or nothing arrived in time
	intentLegacyPing                   // a pre-1.7 client's server-list ping (first byte 0xFE)
	intentStatus                       // Handshake with next_state 1: a server-list refresh
	intentLogin                        // Handshake with next_state 2: a real join attempt
	intentTransfer                     // Handshake with next_state 3: a 1.20.5+ transfer join (only the traffic gate uses it)
)

func (i joinIntent) String() string {
	switch i {
	case intentLegacyPing:
		return "legacy-ping"
	case intentStatus:
		return "status"
	case intentLogin:
		return "login"
	case intentTransfer:
		return "transfer"
	}
	return "unknown"
}

// readJoinIntent reads a connection's first packet and says what the client is trying to do. It
// reads at most one bounded Handshake, and any read error (including a deadline) means intentUnknown.
//
// A first byte of 0xFE is a legacy ping. (A modern Handshake whose VarInt length happened to begin
// 0xFE would be misread the same way; the vanilla server makes the identical first-byte decision.)
func readJoinIntent(r io.Reader) joinIntent {
	if intent := classifyHandshake(r, maxAsleepHandshakeLen); intent != intentTransfer {
		return intent
	}
	return intentUnknown // a sleeping server has no reply for a transfer
}

// classifyHandshake is readJoinIntent with a chosen Handshake size cap, and it also recognizes next_state 3
// (transfer). It never reads more than maxLen+5 bytes from r.
func classifyHandshake(r io.Reader, maxLen int32) joinIntent {
	br := bufio.NewReader(io.LimitReader(r, int64(maxLen)+5)) // +5: the length VarInt itself
	first, err := br.Peek(1)
	if err != nil {
		return intentUnknown
	}
	if first[0] == 0xFE {
		return intentLegacyPing
	}

	size, err := readVarInt(br)
	if err != nil || size <= 0 || size > maxLen {
		return intentUnknown
	}
	packet := make([]byte, size)
	if _, err := io.ReadFull(br, packet); err != nil {
		return intentUnknown
	}

	pr := bytes.NewReader(packet)
	if id, err := readVarInt(pr); err != nil || id != 0x00 {
		return intentUnknown
	}
	if _, err := readVarInt(pr); err != nil { // protocol version: not validated
		return intentUnknown
	}
	addrLen, err := readVarInt(pr)
	if err != nil || addrLen < 0 || int(addrLen) > pr.Len() {
		return intentUnknown
	}
	pr.Seek(int64(addrLen), io.SeekCurrent) // server address: not needed
	var port [2]byte                        // server port: not needed
	if _, err := io.ReadFull(pr, port[:]); err != nil {
		return intentUnknown
	}
	next, err := readVarInt(pr)
	if err != nil || pr.Len() != 0 { // a Handshake has exactly these fields
		return intentUnknown
	}
	switch next {
	case 1:
		return intentStatus
	case 2:
		return intentLogin
	case 3:
		return intentTransfer
	}
	return intentUnknown
}

// mcStringPacket frames a clientbound packet whose body is one string: VarInt length, VarInt packet
// id, then the string as a VarInt byte length and UTF-8 bytes.
func mcStringPacket(id int32, s string) []byte {
	body := putVarInt(nil, id)
	body = putVarInt(body, int32(len(s)))
	body = append(body, s...)
	return append(putVarInt(nil, int32(len(body))), body...)
}

// loginDisconnectPacket is the Login-state Disconnect (id 0x00): the reason as a JSON text component.
func loginDisconnectPacket(reason string) []byte {
	js, _ := json.Marshal(struct {
		Text string `json:"text"`
	}{reason})
	return mcStringPacket(0x00, string(js))
}

// statusResponsePacket is a minimal Status Response (id 0x00): no players, the reason as the MOTD.
func statusResponsePacket(reason string) []byte {
	var status struct {
		Version struct {
			Name     string `json:"name"`
			Protocol int    `json:"protocol"`
		} `json:"version"`
		Players struct {
			Max    int `json:"max"`
			Online int `json:"online"`
		} `json:"players"`
		Description struct {
			Text string `json:"text"`
		} `json:"description"`
	}
	status.Version.Name = "VoxelPort"
	status.Description.Text = reason
	js, _ := json.Marshal(status)
	return mcStringPacket(0x00, string(js))
}

// rejectWhileAsleep answers a connection that reached a sleeping tunnel, then closes it. pc was never
// admitted to c.players (admitPlayer returns admitAsleep without inserting it) — only the asleepPending
// in-flight count was taken for host, and this is what gives it back. Every path ends in pc.close(),
// which also stops pc's writer goroutine.
func (c *client) rejectWhileAsleep(pc *playerConn, host string) {
	defer pc.close()
	defer c.releaseAsleepPending(host)

	// A Bedrock signaling connection is not a Java client: a Java-protocol reply means nothing to it.
	// A Bedrock host connecting is still a real join attempt, though.
	if pc.bedrock {
		c.send(Msg{Type: "wake"})
		return
	}

	conn := pc.conn
	conn.SetReadDeadline(time.Now().Add(asleepHandshakeReadTimeout))
	intent := readJoinIntent(conn)
	switch intent {
	case intentLegacyPing:
		writeLegacyDisconnect(conn, asleepListText(c.device))
	case intentStatus:
		conn.SetWriteDeadline(time.Now().Add(asleepReplyWriteTimeout))
		conn.Write(statusResponsePacket(asleepListText(c.device)))
	case intentLogin:
		conn.SetWriteDeadline(time.Now().Add(asleepReplyWriteTimeout))
		conn.Write(loginDisconnectPacket(asleepJoinText(c.device)))
	default:
		return // noise: no reply, no wake
	}

	// Half-close first, so the reply is followed by a clean FIN, then let the client hang up. Closing
	// straight away while the client's next packet (Login Start, Status Request) is still unread makes
	// the OS send a reset instead, and a reset can make the client drop the reply before showing it.
	if hc, ok := conn.(interface{ CloseWrite() error }); ok {
		hc.CloseWrite()
	}
	if intent == intentLogin {
		c.send(Msg{Type: "wake"})
	}
	conn.SetReadDeadline(time.Now().Add(asleepLingerTimeout))
	io.Copy(io.Discard, io.LimitReader(conn, 64<<10))
}
