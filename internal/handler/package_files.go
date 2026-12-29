package handler

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"otapp/internal/apk"
	"otapp/internal/db"
	"otapp/internal/ipa"
)

func (s *Server) packageDestPath(platform, id string, releaseID int64, version, build, filename string) (string, string, error) {
	ext := packageExtension(platform, filename)
	if ext == "" || releaseID <= 0 {
		return "", "", errors.New("安装包格式或版本 ID 无效")
	}
	ext = "." + ext
	dir := s.packageDir(platform, id, releaseID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", err
	}

	verSafe := safeASCIIFilename(version)
	bldSafe := safeASCIIFilename(build)
	stem := fmt.Sprintf("v%s_b%s", verSafe, bldSafe)
	if platform == db.PlatformWindows && build == "" {
		stem = "v" + verSafe
	}
	if verSafe == "app" && bldSafe == "app" {
		stem = "release"
	}

	base := stem + ext
	candidate := filepath.Join(dir, base)
	for n := 2; ; n++ {
		_, err := os.Stat(candidate)
		if os.IsNotExist(err) {
			break
		}
		if err != nil {
			return "", "", err
		}
		base = fmt.Sprintf("%s_%d%s", stem, n, ext)
		candidate = filepath.Join(dir, base)
	}
	return candidate, base, nil
}

func detectAndParsePackage(up *uploadFormResult) (*parsedPackage, error) {
	pkgPath, origFilename := up.TmpPath, up.OrigFilename
	kind, err := detectPackageKind(pkgPath, origFilename)
	if err != nil {
		return nil, err
	}

	switch kind {
	case db.PlatformWindows:
		if err := validateWindowsVersion(up.Version, up.Build); err != nil {
			return nil, err
		}
		base := filepath.Base(strings.ReplaceAll(origFilename, "\\", "/"))
		name := strings.TrimSpace(strings.TrimSuffix(base, filepath.Ext(base)))
		if name == "" {
			name = "Windows 应用"
		}
		return &parsedPackage{Platform: kind, Name: name, Version: up.Version, Build: up.Build}, nil
	case db.PlatformAndroid:
		meta, err := apk.ParseFile(pkgPath, origFilename)
		if err != nil {
			return nil, fmt.Errorf("解析 APK 失败: %w", err)
		}
		return &parsedPackage{
			Platform: db.PlatformAndroid,
			Name:     meta.Name,
			BundleID: meta.PackageName,
			Version:  meta.Version,
			Build:    meta.Build,
			IconPNG:  meta.IconPNG,
		}, nil
	case db.PlatformIOS:
		meta, err := ipa.ParseFile(pkgPath)
		if err != nil {
			return nil, fmt.Errorf("解析 IPA 失败: %w", err)
		}
		return &parsedPackage{
			Platform: db.PlatformIOS,
			Name:     meta.Name,
			BundleID: meta.BundleID,
			Version:  meta.Version,
			Build:    meta.Build,
			IconPNG:  meta.IconPNG,
		}, nil
	default:
		return nil, errors.New("不支持的安装包格式，请上传 .ipa、.apk、.exe 或 .zip 文件")
	}
}

func detectPackageKind(pkgPath, origFilename string) (string, error) {
	ext := packageExtension(db.PlatformWindows, origFilename)
	if ext == "exe" {
		return db.PlatformWindows, validateWindowsEXE(pkgPath)
	}
	zr, err := zip.OpenReader(pkgPath)
	if err != nil {
		return "", fmt.Errorf("安装包格式无效（非有效 ZIP 压缩包）: %w", err)
	}
	defer zr.Close()

	var hasManifest, hasPayload, hasFile bool
	for _, f := range zr.File {
		if f.Mode().IsRegular() {
			hasFile = true
		}
		if f.Name == "AndroidManifest.xml" {
			hasManifest = true
		} else if strings.HasPrefix(f.Name, "Payload/") && strings.HasSuffix(f.Name, "/Info.plist") {
			hasPayload = true
		}
		if hasManifest && hasPayload {
			break
		}
	}

	lower := strings.ToLower(origFilename)
	if strings.HasSuffix(lower, ".apk") && hasManifest {
		return db.PlatformAndroid, nil
	}
	if strings.HasSuffix(lower, ".ipa") && hasPayload {
		return db.PlatformIOS, nil
	}
	if hasManifest {
		return db.PlatformAndroid, nil
	}
	if hasPayload {
		return db.PlatformIOS, nil
	}
	if ext == "zip" && hasFile {
		return db.PlatformWindows, nil
	}
	return "", errors.New("无法识别安装包，请上传有效的 APK、IPA、EXE 或非空 ZIP 文件")
}

func (s *Server) readPackageUploadStream(r *http.Request) (*uploadFormResult, error) {
	mr, err := r.MultipartReader()
	if err != nil {
		return nil, fmt.Errorf("解析上传流失败: %w", err)
	}

	res := &uploadFormResult{}
	cleanup := func() {
		if res.TmpPath != "" {
			_ = os.Remove(res.TmpPath)
			res.TmpPath = ""
		}
	}

	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			cleanup()
			return nil, fmt.Errorf("读取上传分段失败: %w", err)
		}

		switch part.FormName() {
		case "package", "ipa", "apk", "exe", "zip", "file":
			if res.TmpPath != "" {
				_ = part.Close()
				continue
			}
			tmpFile, err := os.CreateTemp(s.cfg.Snapshot().Paths.DataDir, "upload_*.pkg")
			if err != nil {
				_ = part.Close()
				cleanup()
				return nil, fmt.Errorf("创建临时文件失败: %w", err)
			}
			res.TmpPath = tmpFile.Name()
			res.OrigFilename = part.FileName()
			hasher := sha256.New()
			dst := &diskWriter{dir: filepath.Dir(res.TmpPath), dst: io.MultiWriter(tmpFile, hasher)}
			n, copyErr := io.Copy(dst, io.LimitReader(part, s.maxPackage+1))
			if n > s.maxPackage {
				copyErr = &http.MaxBytesError{Limit: s.maxPackage}
			}
			closeErr := tmpFile.Close()
			if copyErr == nil {
				_ = part.Close()
			}
			if copyErr != nil {
				cleanup()
				return nil, fmt.Errorf("写入安装包失败: %w", copyErr)
			}
			if closeErr != nil {
				cleanup()
				return nil, closeErr
			}
			res.FileSize = n
			res.SHA256 = hex.EncodeToString(hasher.Sum(nil))

		case "icon":
			raw, readErr := readBounded(part, 8<<20)
			if readErr != nil {
				cleanup()
				return nil, readErr
			}
			_ = part.Close()
			if len(raw) > 0 {
				clean, normErr := normalizePNG(raw)
				if normErr != nil {
					cleanup()
					return nil, fmt.Errorf("自定义图标格式无效: %w", normErr)
				}
				res.CustomIconPNG = clean
			}

		case "name":
			raw, _ := io.ReadAll(io.LimitReader(part, 1024))
			_ = part.Close()
			res.CustomName = strings.TrimSpace(string(raw))

		case "release_notes":
			raw, _ := io.ReadAll(io.LimitReader(part, 64<<10))
			_ = part.Close()
			res.ReleaseNotes = strings.TrimSpace(string(raw))
			res.HasReleaseNotes = true

		case "app_id", "project_id", "version", "build":
			raw, readErr := io.ReadAll(io.LimitReader(part, 129))
			if readErr != nil || len(raw) > 128 || part.FileName() != "" {
				cleanup()
				return nil, fmt.Errorf("%s 格式无效", part.FormName())
			}
			_ = part.Close()
			value := strings.TrimSpace(string(raw))
			switch part.FormName() {
			case "app_id":
				res.AppID = value
			case "project_id":
				res.ProjectID = value
			case "version":
				res.Version = value
			case "build":
				res.Build = value
			}

		default:
			_ = part.Close()
		}
	}

	if res.TmpPath == "" {
		return nil, errors.New("请选择 .ipa、.apk、.exe 或 .zip 文件上传")
	}
	return res, nil
}

func normalizePNG(raw []byte) ([]byte, error) {
	img, err := ipa.DecodePNG(raw)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func stageFile(dir, src string, data []byte) (string, error) {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, ".publish-*")
	if err != nil {
		return "", err
	}
	path := f.Name()
	if src == "" {
		_, err = f.Write(data)
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if src != "" && err == nil {
		err = moveFile(src, path)
	}
	if err != nil {
		os.Remove(path)
		return "", err
	}
	return path, nil
}

func moveFile(src, dst string) error {
	_ = os.Remove(dst)
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()

	if _, err := io.Copy(&diskWriter{dir: filepath.Dir(dst), dst: out}, in); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	_ = os.Remove(src)
	return nil
}

func (s *Server) packageRoot(platform, id string) string {
	switch platform {
	case db.PlatformIOS:
		return s.cfg.AppRawIPADir(id)
	case db.PlatformAndroid:
		return s.cfg.AppRawAPKDir(id)
	case db.PlatformWindows:
		return s.cfg.AppRawWindowsDir(id)
	}
	return ""
}

func (s *Server) packageDir(platform, id string, releaseID int64) string {
	var dir string
	switch platform {
	case db.PlatformIOS:
		dir = s.cfg.ReleaseRawIPADir(id, releaseID)
	case db.PlatformAndroid:
		dir = s.cfg.ReleaseRawAPKDir(id, releaseID)
	case db.PlatformWindows:
		dir = s.cfg.ReleaseRawWindowsDir(id, releaseID)
	}
	return dir
}

type parsedPackage struct {
	Platform string
	Name     string
	BundleID string
	Version  string
	Build    string
	IconPNG  []byte
}

type uploadFormResult struct {
	AppID           string
	ProjectID       string
	TmpPath         string
	OrigFilename    string
	FileSize        int64
	SHA256          string
	CustomIconPNG   []byte
	CustomName      string
	Version         string
	Build           string
	ReleaseNotes    string
	HasReleaseNotes bool
}
