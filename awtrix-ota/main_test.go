package main

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Small synthetic segment for testing the reader, without executable code.
func fixture(board string) []byte {
	b := make([]byte, 36)
	b[0], b[1], b[23] = 0xe9, 1, 1
	binary.LittleEndian.PutUint32(b[32:], 0xabcd5432)
	b = append(b, []byte("AWTRIX-NG-IMAGE/"+board+"\x00")...)
	binary.LittleEndian.PutUint32(b[28:], uint32(len(b)-32))
	x := byte(0xef)
	for _, v := range b[32:] {
		x ^= v
	}
	for len(b)%16 != 15 {
		b = append(b, 0)
	}
	b = append(b, x)
	sum := sha256.Sum256(b)
	return append(b, sum[:]...)
}
func TestImageValidation(t *testing.T) {
	b := fixture("pixoo64")
	if err := validate(b); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < len(b); i++ {
		if validate(b[:i]) == nil {
			t.Fatalf("truncation %d", i)
		}
	}
	for _, i := range []int{0, 1, 12, 23, 29, 31, 32, 39, len(b) - 33, len(b) - 1} {
		c := bytes.Clone(b)
		c[i] ^= 0xff
		if validate(c) == nil {
			t.Errorf("accepted corruption at %d", i)
		}
	}
	for _, c := range [][]byte{fixture("pixoo64x"), fixture("esp32"), append(b, 1), make([]byte, slotSize+1)} {
		if validate(c) == nil {
			t.Fatal("invalid image accepted")
		}
	}
}
func TestManifestAndDownload(t *testing.T) {
	raw := fixture("pixoo64")
	file := filepath.Join(t.TempDir(), "тест 64.bin")
	if err := os.WriteFile(file, raw, 0600); err != nil {
		t.Fatal(err)
	}
	img, err := readImage(file)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(file, []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	var rel *release
	ts := httptest.NewUnstartedServer(nil)
	origin := "http://" + ts.Listener.Addr().String()
	rel, err = newRelease(img, func() int64 { return 123 }, origin, defaultManifest)
	if err != nil {
		t.Fatal(err)
	}
	ts.Config.Handler = rel
	ts.Start()
	defer ts.Close()
	req, err := http.NewRequest("GET", ts.URL+defaultManifest+"?check=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "wrong.invalid"
	res, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	buf, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 200 || res.ContentLength != int64(len(buf)) || res.Header.Get("Content-Type") != "application/json" || len(res.TransferEncoding) != 0 {
		t.Fatal(res)
	}
	var obj map[string]any
	if err = json.Unmarshal(buf, &obj); err != nil {
		t.Fatal(err)
	}
	if len(obj) != 3 || obj["Version"] != float64(123) || obj["Sha1"] != fmt.Sprintf("%x", sha1.Sum(raw)) || obj["FileId"] != ts.URL+rel.filePath {
		t.Fatal(obj)
	}
	for _, method := range []string{"HEAD", "GET", "GET"} {
		req, err = http.NewRequest(method, obj["FileId"].(string), nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err = ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != 200 || res.ContentLength != int64(len(raw)) || res.Header.Get("Content-Type") != "application/octet-stream" || res.Header.Get("Content-Encoding") != "" || len(res.TransferEncoding) != 0 {
			t.Fatal(res)
		}
		if method == "HEAD" && len(body) != 0 || method == "GET" && !bytes.Equal(raw, body) {
			t.Fatal("body mismatch")
		}
	}
	for _, tc := range []struct {
		method, path string
		status       int
	}{{"POST", defaultManifest, 405}, {"PUT", rel.filePath, 405}, {"GET", "/../file.bin", 404}, {"GET", "/", 404}} {
		w := httptest.NewRecorder()
		rel.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != tc.status {
			t.Error(tc, w.Code)
		}
	}
}
func TestOptions(t *testing.T) {
	// --host-ip: только конкретный локальный IPv4, без порта и схемы.
	for _, s := range []string{"", "x", ":80", "0.0.0.0", "1.2.3.4", "203.0.113.9", "255.255.255.255", "::1", "[::1]:8080", "127.0.0.1:80", "mqtt://127.0.0.1"} {
		if _, err := hostAddress(s); err == nil {
			t.Error(s)
		}
	}
	for _, s := range []string{"127.0.0.1", "192.168.100.100", "10.0.0.5", "169.254.7.7"} {
		if _, err := hostAddress(s); err != nil {
			t.Error(s, err)
		}
	}
	for _, s := range []string{"", "x", "/a/../m", "//test", "/x?y", "/" + strings.Repeat("x", 240)} {
		if _, err := newRelease(&image{}, func() int64 { return 1 }, "http://127.0.0.1:8080", s); err == nil {
			t.Error(s)
		}
	}
	if _, err := newRelease(&image{}, nil, "http://127.0.0.1", defaultManifest); err == nil {
		t.Error("nil version accepted")
	}
	if err := run([]string{"--check"}, io.Discard); err == nil {
		t.Fatal("missing --firmware")
	}
}
