package main

import (
	"fmt"
	"log"
)

// Stubs for voice chat and Bedrock UDP channel methods.
// These are implemented fully in the relay-voice-bedrock branch and
// will replace these stubs when that branch is merged into main.

func (c *client) startUDPChannel(port int, bedrock bool) error {
	log.Printf("[stub] startUDPChannel(%d, %v) called but voice/bedrock channels are not enabled in this build", port, bedrock)
	return fmt.Errorf("voice/bedrock UDP channels not available in this build")
}

func (c *client) startVoice() error {
	log.Printf("[stub] startVoice called but voice chat is not enabled in this build")
	return fmt.Errorf("voice chat not available in this build")
}

func (c *client) readUDPChannel(u *udpState) {
	// no-op stub
}

func (c *client) sweepUDPChannel(u *udpState) {
	// no-op stub
}

func (c *client) deliverVoiceUDP(conn string, data []byte) bool {
	// no-op stub: voice not available in this build
	return false
}

func (c *client) closeUDPChannelSession(u *udpState, conn string, notifyHost bool) {
	// no-op stub
}

