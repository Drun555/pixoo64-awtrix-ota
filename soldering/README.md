> [!TIP]
> As introduction - sorry. It was my second soldering job in my life, and I don't really like writing guides. Hope you'll succeed.

## Prerequisites

1. Install [esptool 5.x](https://docs.espressif.com/projects/esptool/en/latest/esp32/installation.html)
2. Get the **3.3 V TTL** USB-to-UART adapter, three wires and a jumper
3. Download ["AWTRIX-Pixoo64-c9bd259.bin"](https://github.com/Drun555/pixoo64-awtrix-ota/blob/main/AWTRIX-Pixoo64-c9bd259.bin) and rename it to `awtrix.bin`.

## 1. Wire the adapter

Solder three wires as shown. **Leave 5V, VCC and 3V3 disconnected.** It's very important to note that you can do much better job than shown in the picture. I don't really recommend using two cables (as shown there) between USB and board, since it can malform the signal. 

<img src="photos/2160.jpg" width="270" alt="Board pads from left to right: IO2, IO0, SW1, RX, TX, GND"> <img src="photos/2182.jpg" width="270" alt="Brown, white and black wires soldered to the Pixoo 64 board"> <img src="photos/2181.jpg" width="270" alt="Adapter with GND, RXD and TXD connected">

| Pixoo 64 | Adapter | Wire in photo |
| --- | --- | --- |
| RX | TXD | Brown |
| TX | RXD | White |
| GND | GND | Black |

## 2. Enter and check download mode

Plug in the adapter and [find its COM port (Windows) or /dev/ttyUSB (Linux / macOS)](https://docs.espressif.com/projects/esp-idf/en/latest/esp32/get-started/establish-serial-connection.html#check-port-on-windows). Use the correct port in place of `COM5`. Run all commands from the folder with `awtrix.bin`.

This command will help you to understand when the board will actually boot into Download mode:
```sh 
esptool -p COM5 --before no-reset --after no-reset --no-stub --connect-attempts 0 flash-id
```

While esptool waits:
- connect **IO0** to **GND**
- power the Pixoo via USB-C
- after one or two seconds, remove only the jumper between **IO0** and **GND**.

**Connected to ESP32** confirms download mode. Check for `Detected flash size: 8MB`. If stuck at `Connecting...`, press `Ctrl+C`, unplug both devices, check the wiring and retry.

If you saw "Connected to ESP32" and "Detected flash size: 8MB", press `Ctrl+C` and continue.

<img src="photos/2192.jpg" width="220" alt="Jumper touching GND"> <img src="photos/2191.jpg" width="220" alt="Jumper touching IO0">

## 3. Back up the stock firmware

```sh
esptool -p COM5 -b 460800 read-flash 0 ALL pixoo-stock.bin
```

**Continue only if the read succeeds.** Keep it safe - this file is your insurance in case something will go wrong.

## 4. Flash both slots

```sh
esptool -p COM5 -b 460800 write-flash 0x10000 awtrix.bin 0x290000 awtrix.bin
```

Wait for both writes to verify. You can disconnect the adapter and replug the power to the board.

Join `awtrixng-xxxxxx` Wi-Fi network, open [192.168.4.1](http://192.168.4.1/), enter your Wi-Fi details and select **Save**, then reboot. Congratulations!
