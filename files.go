package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const fileRetention = 24 * time.Hour

var fileIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

type fileMetadata struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
}

type uploadedFile struct {
	fileMetadata
	ID           string    `json:"id"`
	Size         int64     `json:"size"`
	DownloadPath string    `json:"download_path"`
	ExpiresAt    time.Time `json:"expires_at"`
}

func (s *Server) fileDir() string {
	return filepath.Join(s.cfg.DataDir, "files")
}

func (s *Server) authorizeFileRequest(w http.ResponseWriter, r *http.Request) bool {
	ip := s.clientIP(r)
	switch {
	case s.guard.Banned("ip", ip):
		http.Error(w, "banned", http.StatusForbidden)
	case s.cfg.Token == "":
		http.Error(w, "file transfer requires a configured token", http.StatusServiceUnavailable)
	case !tokenOK(r.Header.Get("X-Token"), s.cfg.Token):
		s.violate(ip, "", "文件接口 Token 错误")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	default:
		return true
	}
	return false
}

func validFileName(name string) bool {
	return name != "" && name != "." && name != ".." && len(name) <= 255 &&
		utf8.ValidString(name) && !strings.ContainsAny(name, "/\\") &&
		strings.IndexFunc(name, unicode.IsControl) == -1
}

func (s *Server) handleFileUpload(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeFileRequest(w, r) {
		return
	}
	name := r.URL.Query().Get("name")
	if !validFileName(name) {
		http.Error(w, "invalid file name", http.StatusBadRequest)
		return
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/octet-stream" {
		http.Error(w, "expected application/octet-stream", http.StatusUnsupportedMediaType)
		return
	}
	if r.ContentLength > s.cfg.MaxFileBytes {
		http.Error(w, "file too large", http.StatusRequestEntityTooLarge)
		return
	}

	root := s.fileDir()
	if err := os.MkdirAll(root, 0700); err != nil {
		fileStorageError(w, err)
		return
	}
	stage, err := os.MkdirTemp(root, ".upload-")
	if err != nil {
		fileStorageError(w, err)
		return
	}
	defer os.RemoveAll(stage)

	content, err := os.OpenFile(filepath.Join(stage, "content"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		fileStorageError(w, err)
		return
	}
	digest := sha256.New()
	body := http.MaxBytesReader(w, r.Body, s.cfg.MaxFileBytes)
	defer body.Close()
	size, copyErr := io.Copy(io.MultiWriter(content, digest), body)
	closeErr := content.Close()
	if copyErr != nil {
		var tooLarge *http.MaxBytesError
		var diskErr *os.PathError
		switch {
		case errors.As(copyErr, &tooLarge):
			http.Error(w, "file too large", http.StatusRequestEntityTooLarge)
		case errors.As(copyErr, &diskErr):
			fileStorageError(w, copyErr)
		default:
			http.Error(w, "incomplete upload", http.StatusBadRequest)
		}
		return
	}
	if closeErr != nil {
		fileStorageError(w, closeErr)
		return
	}
	if r.Context().Err() != nil {
		return
	}

	info, err := os.Stat(content.Name())
	if err != nil {
		fileStorageError(w, err)
		return
	}
	metadata := fileMetadata{Name: name, SHA256: hex.EncodeToString(digest.Sum(nil))}
	raw, err := json.Marshal(metadata)
	if err != nil {
		fileStorageError(w, err)
		return
	}
	if err := os.WriteFile(filepath.Join(stage, "metadata.json"), raw, 0600); err != nil {
		fileStorageError(w, err)
		return
	}
	id := randHex(16)
	if err := os.Rename(stage, filepath.Join(root, id)); err != nil {
		fileStorageError(w, err)
		return
	}

	path := "/api/v1/files/" + id
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Location", path)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(uploadedFile{
		fileMetadata: metadata,
		ID:           id, Size: size, DownloadPath: path,
		ExpiresAt: info.ModTime().Add(fileRetention).UTC(),
	})
}

func (s *Server) handleFileDownload(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeFileRequest(w, r) {
		return
	}
	id := r.PathValue("id")
	if !fileIDPattern.MatchString(id) {
		http.NotFound(w, r)
		return
	}
	dir := filepath.Join(s.fileDir(), id)
	content, err := os.Open(filepath.Join(dir, "content"))
	if errors.Is(err, os.ErrNotExist) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		fileStorageError(w, err)
		return
	}
	defer content.Close()
	info, err := content.Stat()
	if err != nil {
		fileStorageError(w, err)
		return
	}
	if !time.Now().Before(info.ModTime().Add(fileRetention)) {
		http.NotFound(w, r)
		return
	}
	raw, err := os.ReadFile(filepath.Join(dir, "metadata.json"))
	if errors.Is(err, os.ErrNotExist) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		fileStorageError(w, err)
		return
	}
	var metadata fileMetadata
	if err := json.Unmarshal(raw, &metadata); err != nil {
		fileStorageError(w, err)
		return
	}

	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": metadata.Name}))
	w.Header().Set("ETag", `"`+metadata.SHA256+`"`)
	http.ServeContent(w, r, metadata.Name, info.ModTime(), content)
}

func fileStorageError(w http.ResponseWriter, err error) {
	logger.Error("文件存储失败", "err", err)
	http.Error(w, "file storage error", http.StatusInternalServerError)
}

func (s *Server) expireFiles(ctx context.Context) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.cleanupFileStorage(time.Now(), false)
		}
	}
}

func (s *Server) cleanupFileStorage(now time.Time, startup bool) {
	root := s.fileDir()
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		logger.Error("读取文件目录失败", "err", err)
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		expired := startup && strings.HasPrefix(entry.Name(), ".upload-")
		if fileIDPattern.MatchString(entry.Name()) {
			info, err := os.Stat(filepath.Join(dir, "content"))
			if err != nil {
				logger.Warn("读取中转文件失败", "err", err)
				continue
			}
			expired = !now.Before(info.ModTime().Add(fileRetention))
		}
		if expired {
			if err := os.RemoveAll(dir); err != nil {
				logger.Error("清理过期文件失败", "err", err)
			}
		}
	}
}
