package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func fileRequest(t *testing.T, client *http.Client, method, address, token, byteRange string, body io.Reader) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, address, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Token", token)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
	}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })
	return res
}

func TestFileTransfer(t *testing.T) {
	s, ts := testServer(t, nil)
	client := ts.Client()
	name := "设备 配置.bin"
	payload := bytes.Repeat([]byte{1, 2, 3, 4}, 256<<10)
	address := ts.URL + "/api/v1/files?name=" + url.QueryEscape(name)
	upload := fileRequest(t, client, http.MethodPost, address, "tk", "", bytes.NewReader(payload))
	if upload.StatusCode != http.StatusCreated {
		t.Fatalf("upload status: %d", upload.StatusCode)
	}
	var file uploadedFile
	if err := json.NewDecoder(upload.Body).Decode(&file); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(payload)
	if file.Name != name || file.Size != int64(len(payload)) || file.SHA256 != hex.EncodeToString(digest[:]) ||
		file.DownloadPath != upload.Header.Get("Location") || !file.ExpiresAt.After(time.Now()) {
		t.Fatalf("unexpected metadata: %+v", file)
	}

	downloadURL := ts.URL + file.DownloadPath
	unauthorized := fileRequest(t, client, http.MethodGet, downloadURL, "", "", nil)
	if unauthorized.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthorized download status: %d", unauthorized.StatusCode)
	}
	download := fileRequest(t, client, http.MethodGet, downloadURL, "tk", "", nil)
	data, err := io.ReadAll(download.Body)
	if err != nil || download.StatusCode != http.StatusOK || !bytes.Equal(data, payload) {
		t.Fatalf("download status: %d, bytes: %d, err: %v", download.StatusCode, len(data), err)
	}
	partial := fileRequest(t, client, http.MethodGet, downloadURL, "tk", "bytes=1-3", nil)
	data, err = io.ReadAll(partial.Body)
	if err != nil || partial.StatusCode != http.StatusPartialContent || !bytes.Equal(data, payload[1:4]) {
		t.Fatalf("range status: %d, bytes: %v, err: %v", partial.StatusCode, data, err)
	}

	contentPath := filepath.Join(s.fileDir(), file.ID, "content")
	expired := time.Now().Add(-fileRetention - time.Minute)
	if err := os.Chtimes(contentPath, expired, expired); err != nil {
		t.Fatal(err)
	}
	stale := fileRequest(t, client, http.MethodGet, downloadURL, "tk", "", nil)
	if stale.StatusCode != http.StatusNotFound {
		t.Fatalf("expired download status: %d", stale.StatusCode)
	}
	s.cleanupFileStorage(time.Now(), false)
	if _, err := os.Stat(contentPath); !os.IsNotExist(err) {
		t.Fatalf("expired file should be removed, stat error: %v", err)
	}
}

func TestFileUploadLimitWithoutContentLength(t *testing.T) {
	s, ts := testServer(t, func(cfg *Config) { cfg.MaxFileBytes = 4 })
	// NopCloser hides the reader's size from http.NewRequest.
	body := io.NopCloser(bytes.NewReader([]byte("12345")))
	res := fileRequest(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/files?name=test.bin", "tk", "", body)
	if res.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize upload status: %d", res.StatusCode)
	}
	entries, err := os.ReadDir(s.fileDir())
	if err != nil || len(entries) != 0 {
		t.Fatalf("partial upload left on disk: %v, err: %v", entries, err)
	}
}
