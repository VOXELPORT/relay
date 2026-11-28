package main

import (
	"crypto/sha256"
	"fmt"
)

// startBedrock is called with regSerialize held, before publication. Keep the
// TCP listener returned by reservePort and bind UDP on the same numeric port.
// Only publish the endpoint once both binds succeed. Durable ownership remains
// after a failure, just like Java/voice; all active reservations are released.
func (c *client) startBedrock() error {
	if c.rel.ports == nil {
		return fmt.Errorf("Permanent Bedrock ports require a relay data directory.")
	}
	id := fmt.Sprintf("%x", sha256.Sum256([]byte("voxelport/bedrock/"+c.id)))
	ln, port, err := c.rel.reservePort(id)
	if err != nil {
		return fmt.Errorf("Bedrock port unavailable: %w", err)
	}
	if err := c.startUDPChannel(port, false); err != nil {
		ln.Close()
		c.rel.releasePort(port)
		return fmt.Errorf("Bedrock UDP port %d unavailable: %w", port, err)
	}
	c.bedrockLn = ln
	c.bedrockPort = port
	return nil
}
