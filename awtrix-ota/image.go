package main

import (
	"bytes"
	"crypto/sha1" // Required for interoperability with the local manifest reader.
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"os"
)

const slotSize = 0x280000

type image struct {
	data         []byte
	sha1, sha256 string
}

// Keep one immutable snapshot for all downloads, even if a build replaces the file.
func readImage(path string) (*image, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("expected a regular firmware file")
	}
	if info.Size() > slotSize {
		return nil, fmt.Errorf("size %d exceeds the slot size %d", info.Size(), slotSize)
	}
	data, err := io.ReadAll(io.LimitReader(f, slotSize+1))
	if err != nil {
		return nil, err
	}
	if err = validate(data); err != nil {
		return nil, err
	}
	return &image{data, fmt.Sprintf("%x", sha1.Sum(data)), fmt.Sprintf("%x", sha256.Sum256(data))}, nil
}

func validate(data []byte) error {
	if len(data) < 36 || len(data) > slotSize || data[0] != 0xe9 || binary.LittleEndian.Uint32(data[32:36]) != 0xabcd5432 {
		return fmt.Errorf("an ESP32 app image firmware.bin for Pixoo 64 is required")
	}
	if binary.LittleEndian.Uint16(data[12:14]) != 0 {
		return fmt.Errorf("unsupported chip, ESP32 expected")
	}
	if data[1] == 0 || data[1] > 16 || data[23] != 1 {
		return fmt.Errorf("expected an image with 1-16 segments and an embedded SHA-256")
	}
	pos := 24
	check := byte(0xef)
	for i := 0; i < int(data[1]); i++ {
		if len(data)-pos < 8 {
			return fmt.Errorf("missing segment header %d", i)
		}
		length := binary.LittleEndian.Uint32(data[pos+4 : pos+8])
		pos += 8
		if length > uint32(len(data)-pos) || (i == 0 && length < 4) {
			return fmt.Errorf("invalid segment length %d", i)
		}
		for _, v := range data[pos : pos+int(length)] {
			check ^= v
		}
		pos += int(length)
	}
	end := (pos + 16) &^ 15
	if end+sha256.Size != len(data) {
		return fmt.Errorf("unexpected image size after the last segment")
	}
	if check != data[end-1] {
		return fmt.Errorf("ESP32 checksum mismatch")
	}
	sum := sha256.Sum256(data[:end])
	if !bytes.Equal(sum[:], data[end:]) {
		return fmt.Errorf("embedded SHA-256 mismatch")
	}
	if bytes.Count(data[:pos], []byte("AWTRIX-NG-IMAGE/")) != 1 || !bytes.Contains(data[:pos], []byte("AWTRIX-NG-IMAGE/pixoo64\x00")) {
		return fmt.Errorf("a single AWTRIX-NG-IMAGE/pixoo64 marker is expected")
	}
	return nil
}
