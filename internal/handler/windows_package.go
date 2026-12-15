package handler

import (
	"debug/pe"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"otapp/internal/db"
)

// Windows packages can change format between releases. Use the release's own
// file name for both storage and downloads, including after a rollback.
func packageExtension(platform, filename string) string {
	switch platform {
	case db.PlatformAndroid:
		return "apk"
	case db.PlatformIOS:
		return "ipa"
	case db.PlatformWindows:
		switch strings.ToLower(filepath.Ext(filename)) {
		case ".exe":
			return "exe"
		case ".zip":
			return "zip"
		}
	}
	return ""
}

func validateWindowsVersion(version, build string) error {
	if version == "" {
		return errors.New("请填写 Windows 版本号（version）")
	}
	if len(version) > 64 || len(build) > 64 || strings.ContainsAny(version+build, "\r\n\x00") {
		return errors.New("Windows 版本号和构建号应为单行文本，各不超过 64 字节")
	}
	return nil
}

// Only inspect the DOS and PE headers. Do not load code or parse arbitrary
// symbol tables and resources from the uploaded executable.
func validateWindowsEXE(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	invalid := errors.New("无效的 Windows EXE 文件")
	var dos [64]byte
	if _, err := f.ReadAt(dos[:], 0); err != nil || string(dos[:2]) != "MZ" {
		return invalid
	}
	offset := int64(binary.LittleEndian.Uint32(dos[0x3c:]))
	var header [26]byte // PE signature, COFF file header and optional header magic
	if _, err := f.ReadAt(header[:], offset); err != nil || string(header[:4]) != "PE\x00\x00" {
		return invalid
	}
	flags := binary.LittleEndian.Uint16(header[22:])
	magic := binary.LittleEndian.Uint16(header[24:])
	sections := int64(binary.LittleEndian.Uint16(header[6:]))
	optionalSize := int64(binary.LittleEndian.Uint16(header[20:]))
	info, err := f.Stat()
	if err != nil || offset < 64 || sections == 0 || optionalSize < 2 || offset+24+optionalSize+sections*40 > info.Size() {
		return invalid
	}
	if flags&pe.IMAGE_FILE_EXECUTABLE_IMAGE == 0 || flags&pe.IMAGE_FILE_DLL != 0 || (magic != 0x10b && magic != 0x20b) {
		return invalid
	}
	return nil
}
