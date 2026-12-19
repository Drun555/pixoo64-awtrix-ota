# AWTRIX OTA for Pixoo 64

[Firmware source files](https://github.com/Drun555/awtrix-ng/tree/pixoo64) - [Showcase clockfaces](https://github.com/Drun555/pixoo64-awtrix-ota/tree/main/clockfaces#pixoo-64-clock-faces)

> [!TIP]
> This tool is vibecoded. Only you are in charge of any consequences. God speed.

> [!WARNING]
> Current AWTRIX firmware tested on 92 revision of Pixoo 64. If our server tells you about hardware revision mismatch, it will be extremely wise to abort. Remember: UART can make a backup of your system, and OTA can't.

This repo contains a highly experimental tool to flash the custom firmware to your Pixoo 64. 

~~It was not tested by the author, you are literally a testing rabbit. I am, however, will be really glad if someone would try this.~~
It [seems like](https://github.com/Drun555/pixoo64-awtrix-ota/issues/1) it's working now, enjoy!

## Setup

1. **Find your computer local IP.** 

2. **Reroute Divoom domains to your computer IP via DNS on your router** (AdGuard Home, Pi-hole, dnsmasq, or your router's DNS settings):

   | Domain | Points to |
   |---|---|
   | `app.divoom-gz.com` | your computer IP |
   | `appin.divoom-gz.com` | your computer IP |
   | `appusa.divoom-gz.com` | your computer IP |
   | `f.divoom-gz.com` | your computer IP |
   | `fin.divoom-gz.com` | your computer IP |

   Point all five domains to the same IP. The Pixoo can use different servers depending on its region. US units may contact `appin.divoom-gz.com` and `appusa.divoom-gz.com` during startup. Leave `api.country.is` unchanged.

3. Download [last release of the server](https://github.com/Drun555/pixoo64-awtrix-ota/releases/) and [AWTRIX-Pixoo64-c9bd259.bin](https://github.com/Drun555/pixoo64-awtrix-ota/blob/main/AWTRIX-Pixoo64-c9bd259.bin) from this repo, then place it next to the `awtrix-ota` executable.

4. **Flush the DNS cache on your computer:**
   - Windows: `ipconfig /flushdns`
   - macOS: `sudo dscacheutil -flushcache && sudo killall -HUP mDNSResponder`
   - Linux: `sudo resolvectl flush-caches`

5. **Start the awtrix-ota server:**

   ```sh
   ./awtrix-ota --firmware ./AWTRIX-Pixoo64-c9bd259.bin --host-ip 192.168.X.X
   ```

   Replace `192.168.X.X` with your computer IP. On a windows, start Terminal with an administrator. On Linux / macOS you might have to use sudo. This server occupies 80 and 1883 ports.

6. **Turn on your Pixoo 64.** Watch the server log for the update offer and an HTTP GET for the firmware. After the Pixoo reboots, check that AWTRIX starts, then remove the DNS redirects.
