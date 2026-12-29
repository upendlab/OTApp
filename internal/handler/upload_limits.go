package handler

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

const reserveBytes = 128 << 20

var errDiskFull = errors.New("数据目录可用空间不足，请至少保留 128 MiB")

func packageLimit() (int64, error) {
	value := os.Getenv("OTAPP_MAX_PACKAGE_MB")
	if value == "" {
		return 2 << 30, nil
	}
	n, err := strconv.ParseInt(value, 10, 32)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("OTAPP_MAX_PACKAGE_MB 必须是正整数")
	}
	return n << 20, nil
}

// Check periodically even for chunked uploads, without allocating a package-sized buffer.
type diskWriter struct {
	dir       string
	dst       io.Writer
	remaining int
}

func (d *diskWriter) Write(p []byte) (int, error) {
	if len(p) > d.remaining {
		free, err := freeSpace(d.dir)
		if err == nil {
			if free < reserveBytes+uint64(len(p)) {
				return 0, errDiskFull
			}
			d.remaining = int(min(free-reserveBytes, 8<<20))
		} else {
			d.remaining = 8 << 20
		}
	}
	d.remaining -= len(p)
	return d.dst.Write(p)
}

func (s *Server) receivePackage(w http.ResponseWriter, r *http.Request) (*uploadFormResult, bool) {
	select {
	case s.uploads <- struct{}{}:
		defer func() { <-s.uploads }()
	default:
		writeJSONError(w, 429, "上传任务繁忙，请稍后重试")
		return nil, false
	}
	limit := s.maxPackage + (10 << 20)
	if r.ContentLength > limit {
		writeJSONError(w, 413, "上传请求过大")
		return nil, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	rc := http.NewResponseController(w)
	if rc.SetReadDeadline(time.Now().Add(30*time.Minute)) == nil {
		defer rc.SetReadDeadline(time.Time{})
	}
	up, err := s.readPackageUploadStream(r)
	if err == nil {
		return up, true
	}
	var big *http.MaxBytesError
	switch {
	case errors.As(err, &big):
		writeJSONError(w, 413, fmt.Sprintf("上传超出限制，安装包最大 %d MiB", s.maxPackage>>20))
	case errors.Is(err, errDiskFull):
		writeJSONError(w, 507, err.Error())
	default:
		writeJSONError(w, 400, err.Error())
	}
	return nil, false
}

// Run only before accepting requests. Never remove live temporary files during a transfer.
func CleanStaleUploads(dir string) {
	cleanOldFiles(dir, "upload_*.pkg")
	for _, root := range []string{"raw_apk", "raw_ipa", "raw_windows", "icons"} {
		base := filepath.Join(dir, root)
		apps, _ := os.ReadDir(base)
		for _, app := range apps {
			if app.IsDir() {
				cleanOldFiles(filepath.Join(base, app.Name()), ".publish-*")
			}
		}
	}
}

func cleanOldFiles(dir, pattern string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		match, _ := filepath.Match(pattern, entry.Name())
		if !match || !entry.Type().IsRegular() {
			continue
		}
		if info, err := entry.Info(); err == nil && time.Since(info.ModTime()) > time.Hour {
			if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
				log.Printf("cleanup upload: %v", err)
			}
		}
	}
}

func readBounded(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if int64(len(b)) > limit {
		return nil, &http.MaxBytesError{Limit: limit}
	}
	return b, err
}
