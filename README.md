# AWTRIX OTA for Pixoo 64

> [!CAUTION]
> This tool is vibecoded. Only you are in charge of any consequences. God speed.
> If it fails, then you'll have to flash AWTRIX through UART.

> [!WARNING]
> Current AWTRIX firmware tested on 92 revision of Pixoo 64. If our server tells you about hardware revision mismatch, it will be wise to abort. Author can try to help you, but you'll need to dump your original firmware with UART.

Flashing AWTRIX firmware onto a stock Pixoo 64 through a fake Divoom update server.

## Setup

1. **Find your computer and Pixoo IPs.** Check your router's DHCP list.

2. **Reroute Divoom domains to your computer IP via DNS on your router** (AdGuard Home, Pi-hole, dnsmasq, or your router's DNS settings):

   | Domain | Points to |
   |---|---|
   | `app.divoom-gz.com` | your computer IP |
   | `f.divoom-gz.com` | your computer IP |

3. Download [last release of server](https://github.com/Drun555/pixoo64-awtrix-ota/releases/). Download the AWTRIX-Pixoo64-c9bd259.bin from this repo and place it next to the `awtrix-ota` executable.

4. **Flush the DNS cache on your computer:**
   - Windows: `ipconfig /flushdns`
   - macOS: `sudo dscacheutil -flushcache && sudo killall -HUP mDNSResponder`
   - Linux: `sudo resolvectl flush-caches`

5. **Start the awtrix-ota server:**

   ```sh
   ./awtrix-ota --firmware ./AWTRIX-Pixoo64-c9bd259.bin --host-ip 192.168.X.X
   ```

   Replace `192.168.X.X` with your computer IP. On a windows, start Terminal with an administrator. On Linux / macOS you might have to use sudo. This server occupies 80 and 1883 ports.

6. **Turn on your Pixoo 64.** It will contact the fake server, download the firmware, and install it.
