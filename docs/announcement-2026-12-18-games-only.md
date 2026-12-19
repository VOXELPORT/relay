## 🛡️ Relay update: games only

**What happened**
We found a few tunnels sending traffic through our relays that wasn't a game: things like websites, proxies and remote access. That's against the rules, and it puts the relays at risk. If the shared relay addresses get flagged for abuse, they slow down or get blocked for **everyone**, including your Minecraft server.

**What we did**
• The hosts behind this traffic have been blocked on all relays (EU, India and LA).
• Every relay now checks that traffic is a game before passing it to a host:
  – **Free:** Minecraft only (Java and Bedrock)
  – **Supporter / Supporter+:** any game, but no websites, proxies, VPNs, remote desktop, SSH, file sharing or databases
  – **Voice chat port:** Simple Voice Chat and Plasmo Voice only
• Anything else is refused at the relay and never reaches your PC.

**What does NOT change for you**
✅ Java and Bedrock players join exactly as before
✅ Modded and plugin servers (Forge, NeoForge, Fabric, Paper) keep working
✅ Voice chat keeps working
✅ Supporters can still host other games (Terraria, Valheim and more)
✅ Your address stays the same, and you don't need to update the app

**What's new**
• Port scanners and bots that don't speak a game's protocol are now turned away at the relay, before they reach your PC.
• We can now see refused traffic for each server, so we can spot abuse quickly.

If you think your server was blocked by mistake, open a ticket and we'll look at it. Thanks for keeping VoxelPort clean for everyone 💚
