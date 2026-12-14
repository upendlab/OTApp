package apk

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf16"

	"golang.org/x/image/webp"
)

// Metadata holds extracted information from an Android APK file.
type Metadata struct {
	Name        string
	PackageName string
	Version     string
	Build       string
	IconPNG     []byte
}

const (
	chunkNull            = 0x0000
	chunkStringPool      = 0x0001
	chunkTable           = 0x0002
	chunkXML             = 0x0003
	chunkXMLStartNS      = 0x0100
	chunkXMLEndNS        = 0x0101
	chunkXMLStartElement = 0x0102
	chunkXMLEndElement   = 0x0103
	chunkXMLCData        = 0x0104
	chunkXMLResourceMap  = 0x0180
	chunkTablePackage    = 0x0200
	chunkTableType       = 0x0201
	chunkTableTypeSpec   = 0x0202

	stringFlagUTF8 = 1 << 8

	typeNull      = 0x00
	typeReference = 0x01
	typeString    = 0x03
	typeIntDec    = 0x10
	typeIntHex    = 0x11

	// Standard Android framework attribute resource IDs
	attrResLabel       = 0x01010001
	attrResIcon        = 0x01010002
	attrResVersionCode = 0x0101021b
	attrResVersionName = 0x0101021c
	attrResRoundIcon   = 0x0101052c
)

// ParseFile extracts app name, package name, versionName, versionCode, and app icon PNG from an APK.
func ParseFile(apkPath, origFilename string) (*Metadata, error) {
	zr, err := zip.OpenReader(apkPath)
	if err != nil {
		return nil, fmt.Errorf("open apk zip: %w", err)
	}
	defer zr.Close()

	var (
		manifestFile *zip.File
		arscFile     *zip.File
		zipByName    = make(map[string]*zip.File, len(zr.File))
	)

	for _, f := range zr.File {
		zipByName[f.Name] = f
		switch f.Name {
		case "AndroidManifest.xml":
			manifestFile = f
		case "resources.arsc":
			arscFile = f
		}
	}

	if manifestFile == nil {
		return nil, errors.New("AndroidManifest.xml not found in APK")
	}

	rawManifest, err := readZipFile(manifestFile, 8*1024*1024)
	if err != nil {
		return nil, fmt.Errorf("read AndroidManifest.xml: %w", err)
	}

	mf, err := parseManifestXML(rawManifest)
	if err != nil {
		return nil, fmt.Errorf("parse AndroidManifest.xml: %w", err)
	}
	if mf.packageName == "" {
		return nil, errors.New("package name missing in AndroidManifest.xml")
	}

	var resTable *resourceTable
	if arscFile != nil {
		if rawARSC, err := readZipFile(arscFile, 32*1024*1024); err == nil {
			resTable, _ = parseResourceTable(rawARSC)
		}
	}

	name := mf.label
	if name == "" && mf.labelResID != 0 && resTable != nil {
		name = resTable.resolveString(mf.labelResID)
	}
	if name == "" {
		name = fallbackAppName(origFilename, mf.packageName)
	}

	version := mf.versionName
	if version == "" && mf.versionNameRes != 0 && resTable != nil {
		version = resTable.resolveString(mf.versionNameRes)
	}
	if version == "" {
		version = "1.0.0"
	}

	build := mf.versionCode
	if build == "" {
		build = "1"
	}

	iconPNG := extractAPKIcon(zr.File, zipByName, resTable, mf.iconPath, mf.iconResID, mf.roundIconPath, mf.roundIconResID)

	return &Metadata{
		Name:        strings.TrimSpace(name),
		PackageName: strings.TrimSpace(mf.packageName),
		Version:     strings.TrimSpace(version),
		Build:       strings.TrimSpace(build),
		IconPNG:     iconPNG,
	}, nil
}

type manifestInfo struct {
	packageName    string
	versionName    string
	versionNameRes uint32
	versionCode    string
	label          string
	labelResID     uint32
	iconPath       string
	iconResID      uint32
	roundIconPath  string
	roundIconResID uint32
}

type typedVal struct {
	dataType uint8
	data     uint32
	str      string
}

func parseManifestXML(data []byte) (*manifestInfo, error) {
	if len(data) < 8 {
		return nil, errors.New("manifest too short")
	}
	rootType := binary.LittleEndian.Uint16(data[0:2])
	rootHeaderSize := int(binary.LittleEndian.Uint16(data[2:4]))
	if rootType != chunkXML {
		return nil, fmt.Errorf("unexpected manifest chunk type 0x%04x", rootType)
	}

	var (
		stringsPool []string
		resourceMap []uint32
		info        manifestInfo
		pos         = rootHeaderSize
	)
	if pos < 8 {
		pos = 8
	}

	for pos+8 <= len(data) {
		cType := binary.LittleEndian.Uint16(data[pos : pos+2])
		cHeaderSize := int(binary.LittleEndian.Uint16(data[pos+2 : pos+4]))
		cSize := int(binary.LittleEndian.Uint32(data[pos+4 : pos+8]))
		if cSize < 8 || pos+cSize > len(data) {
			break
		}

		switch cType {
		case chunkStringPool:
			pool, err := parseStringPool(data[pos : pos+cSize])
			if err != nil {
				return nil, err
			}
			stringsPool = pool

		case chunkXMLResourceMap:
			count := (cSize - cHeaderSize) / 4
			resourceMap = make([]uint32, 0, count)
			for i := 0; i < count; i++ {
				off := pos + cHeaderSize + i*4
				if off+4 > pos+cSize {
					break
				}
				resourceMap = append(resourceMap, binary.LittleEndian.Uint32(data[off:off+4]))
			}

		case chunkXMLStartElement:
			if pos+36 > pos+cSize {
				break
			}
			nameIdx := int(binary.LittleEndian.Uint32(data[pos+20 : pos+24]))
			elemName := getPoolStr(stringsPool, nameIdx)

			attrStart := int(binary.LittleEndian.Uint16(data[pos+24 : pos+26]))
			attrSize := int(binary.LittleEndian.Uint16(data[pos+26 : pos+28]))
			attrCount := int(binary.LittleEndian.Uint16(data[pos+28 : pos+30]))
			if attrSize < 20 {
				attrSize = 20
			}

			// attrStart is relative to the element body (after the 16-byte ResXMLTree_node header)
			attrBase := pos + 16 + attrStart
			if attrStart == 0 {
				attrBase = pos + cHeaderSize
			}

			for i := 0; i < attrCount; i++ {
				aPos := attrBase + i*attrSize
				if aPos+20 > pos+cSize {
					break
				}
				aNameIdx := int(binary.LittleEndian.Uint32(data[aPos+4 : aPos+8]))
				aRawStrIdx := int32(binary.LittleEndian.Uint32(data[aPos+8 : aPos+12]))
				vType := data[aPos+15]
				vData := binary.LittleEndian.Uint32(data[aPos+16 : aPos+20])

				attrName := getPoolStr(stringsPool, aNameIdx)
				var attrResID uint32
				if aNameIdx >= 0 && aNameIdx < len(resourceMap) {
					attrResID = resourceMap[aNameIdx]
				}

				tv := typedVal{dataType: vType, data: vData}
				if vType == typeString {
					tv.str = getPoolStr(stringsPool, int(int32(vData)))
				} else if aRawStrIdx >= 0 {
					tv.str = getPoolStr(stringsPool, int(aRawStrIdx))
				}

				switch elemName {
				case "manifest":
					if attrName == "package" {
						info.packageName = tv.str
					} else if attrName == "versionName" || attrResID == attrResVersionName {
						if tv.dataType == typeReference {
							info.versionNameRes = tv.data
						} else if tv.str != "" {
							info.versionName = tv.str
						}
					} else if attrName == "versionCode" || attrResID == attrResVersionCode {
						if tv.dataType == typeIntDec || tv.dataType == typeIntHex {
							info.versionCode = strconv.FormatInt(int64(int32(tv.data)), 10)
						} else if tv.str != "" {
							info.versionCode = tv.str
						}
					}

				case "application", "com.stub.StubApp":
					if attrName == "label" || attrResID == attrResLabel {
						if tv.dataType == typeReference {
							info.labelResID = tv.data
						} else if tv.str != "" {
							info.label = tv.str
						}
					} else if attrName == "icon" || attrResID == attrResIcon {
						if tv.dataType == typeReference {
							info.iconResID = tv.data
						} else if tv.str != "" {
							info.iconPath = tv.str
						}
					} else if attrName == "roundIcon" || attrResID == attrResRoundIcon {
						if tv.dataType == typeReference {
							info.roundIconResID = tv.data
						} else if tv.str != "" {
							info.roundIconPath = tv.str
						}
					}
				}
			}

		case chunkXMLStartNS, chunkXMLEndNS, chunkXMLEndElement, chunkXMLCData, chunkNull:
			// Ignore
		}

		pos += cSize
	}

	return &info, nil
}

func parseStringPool(chunk []byte) ([]string, error) {
	if len(chunk) < 28 {
		return nil, errors.New("string pool chunk too short")
	}
	cType := binary.LittleEndian.Uint16(chunk[0:2])
	if cType != chunkStringPool {
		return nil, fmt.Errorf("expected string pool chunk, got 0x%04x", cType)
	}
	stringCount := int(binary.LittleEndian.Uint32(chunk[8:12]))
	flags := binary.LittleEndian.Uint32(chunk[16:20])
	stringsStart := int(binary.LittleEndian.Uint32(chunk[20:24]))

	isUTF8 := (flags & stringFlagUTF8) != 0
	offsetsBase := 28
	if offsetsBase+stringCount*4 > len(chunk) {
		return nil, errors.New("string pool offsets out of bounds")
	}

	out := make([]string, stringCount)
	for i := 0; i < stringCount; i++ {
		off := int(binary.LittleEndian.Uint32(chunk[offsetsBase+i*4 : offsetsBase+i*4+4]))
		pos := stringsStart + off
		if pos < 0 || pos >= len(chunk) {
			continue
		}
		if isUTF8 {
			_, adv1 := readLen8(chunk[pos:])
			pos += adv1
			byteLen, adv2 := readLen8(chunk[pos:])
			pos += adv2
			if pos+byteLen <= len(chunk) {
				out[i] = string(chunk[pos : pos+byteLen])
			}
		} else {
			charLen, adv := readLen16(chunk[pos:])
			pos += adv
			byteLen := charLen * 2
			if pos+byteLen <= len(chunk) {
				u16 := make([]uint16, charLen)
				for j := 0; j < charLen; j++ {
					u16[j] = binary.LittleEndian.Uint16(chunk[pos+j*2 : pos+j*2+2])
				}
				out[i] = string(utf16.Decode(u16))
			}
		}
	}
	return out, nil
}

func readLen8(b []byte) (int, int) {
	if len(b) == 0 {
		return 0, 0
	}
	v := int(b[0])
	if v&0x80 != 0 && len(b) >= 2 {
		return ((v & 0x7f) << 8) | int(b[1]), 2
	}
	return v, 1
}

func readLen16(b []byte) (int, int) {
	if len(b) < 2 {
		return 0, 0
	}
	v := int(binary.LittleEndian.Uint16(b[0:2]))
	if v&0x8000 != 0 && len(b) >= 4 {
		v2 := int(binary.LittleEndian.Uint16(b[2:4]))
		return ((v & 0x7fff) << 16) | v2, 4
	}
	return v, 2
}

func getPoolStr(pool []string, idx int) string {
	if idx < 0 || idx >= len(pool) {
		return ""
	}
	return pool[idx]
}

type resCandidate struct {
	dataType uint8
	data     uint32
	lang     string
	density  uint16
}

type resourceTable struct {
	globalStrings []string
	entries       map[uint32][]resCandidate
}

func parseResourceTable(data []byte) (*resourceTable, error) {
	if len(data) < 12 {
		return nil, errors.New("resources.arsc too short")
	}
	rootType := binary.LittleEndian.Uint16(data[0:2])
	rootHeaderSize := int(binary.LittleEndian.Uint16(data[2:4]))
	if rootType != chunkTable {
		return nil, fmt.Errorf("unexpected arsc chunk type 0x%04x", rootType)
	}

	rt := &resourceTable{
		entries: make(map[uint32][]resCandidate),
	}

	pos := rootHeaderSize
	for pos+8 <= len(data) {
		cType := binary.LittleEndian.Uint16(data[pos : pos+2])
		cSize := int(binary.LittleEndian.Uint32(data[pos+4 : pos+8]))
		if cSize < 8 || pos+cSize > len(data) {
			break
		}

		switch cType {
		case chunkStringPool:
			if rt.globalStrings == nil {
				pool, err := parseStringPool(data[pos : pos+cSize])
				if err == nil {
					rt.globalStrings = pool
				}
			}
		case chunkTablePackage:
			rt.parsePackage(data[pos : pos+cSize])
		}

		pos += cSize
	}

	return rt, nil
}

func (rt *resourceTable) parsePackage(pkg []byte) {
	if len(pkg) < 288 {
		return
	}
	headerSize := int(binary.LittleEndian.Uint16(pkg[2:4]))
	pkgID := binary.LittleEndian.Uint32(pkg[8:12])

	pos := headerSize
	for pos+8 <= len(pkg) {
		cType := binary.LittleEndian.Uint16(pkg[pos : pos+2])
		cHeaderSize := int(binary.LittleEndian.Uint16(pkg[pos+2 : pos+4]))
		cSize := int(binary.LittleEndian.Uint32(pkg[pos+4 : pos+8]))
		if cSize < 8 || pos+cSize > len(pkg) {
			break
		}

		if cType == chunkTableType && pos+20 <= pos+cSize {
			typeChunk := pkg[pos : pos+cSize]
			typeID := uint32(typeChunk[8])
			entryCount := int(binary.LittleEndian.Uint32(typeChunk[12:16]))
			entriesStart := int(binary.LittleEndian.Uint32(typeChunk[16:20]))

			var lang string
			var density uint16
			// ResTable_config starts at offset 20
			if cHeaderSize >= 28 && len(typeChunk) >= 28 {
				// language[2] at offset 28, country[2] at 30, density at 36 (if configSize >= 20)
				if cHeaderSize >= 32 && len(typeChunk) >= 32 {
					l0, l1 := typeChunk[28], typeChunk[29]
					if l0 != 0 && l1 != 0 {
						lang = string([]byte{l0, l1})
					}
				}
				if cHeaderSize >= 40 && len(typeChunk) >= 40 {
					density = binary.LittleEndian.Uint16(typeChunk[36:38])
				}
			}

			offsetsStart := cHeaderSize
			for idx := 0; idx < entryCount; idx++ {
				offPos := offsetsStart + idx*4
				if offPos+4 > len(typeChunk) {
					break
				}
				entryOff := binary.LittleEndian.Uint32(typeChunk[offPos : offPos+4])
				if entryOff == 0xffffffff {
					continue
				}
				ePos := entriesStart + int(entryOff)
				if ePos+8 > len(typeChunk) {
					continue
				}
				entrySize := int(binary.LittleEndian.Uint16(typeChunk[ePos : ePos+2]))
				entryFlags := binary.LittleEndian.Uint16(typeChunk[ePos+2 : ePos+4])
				if entryFlags&0x0001 != 0 { // FLAG_COMPLEX
					continue
				}
				valPos := ePos + entrySize
				if valPos+8 > len(typeChunk) {
					continue
				}
				dataType := typeChunk[valPos+3]
				valData := binary.LittleEndian.Uint32(typeChunk[valPos+4 : valPos+8])
				resID := (pkgID << 24) | (typeID << 16) | uint32(idx)
				rt.entries[resID] = append(rt.entries[resID], resCandidate{
					dataType: dataType,
					data:     valData,
					lang:     lang,
					density:  density,
				})
			}
		}

		pos += cSize
	}
}

func (rt *resourceTable) resolveString(resID uint32) string {
	return rt.resolveStringDepth(resID, 0)
}

func (rt *resourceTable) resolveStringDepth(resID uint32, depth int) string {
	if depth > 5 || rt == nil {
		return ""
	}
	cands := rt.entries[resID]
	if len(cands) == 0 {
		return ""
	}

	// Score candidates: default (empty lang) > zh > en > anything else
	best := ""
	bestScore := -1
	for _, c := range cands {
		var val string
		switch c.dataType {
		case typeString:
			val = getPoolStr(rt.globalStrings, int(c.data))
		case typeReference:
			if c.data != resID {
				val = rt.resolveStringDepth(c.data, depth+1)
			}
		}
		if strings.TrimSpace(val) == "" {
			continue
		}
		score := 1
		switch c.lang {
		case "":
			score = 4
		case "zh":
			score = 3
		case "en":
			score = 2
		}
		if score > bestScore {
			bestScore = score
			best = val
		}
	}
	return best
}

func (rt *resourceTable) resolvePaths(resID uint32, depth int) []string {
	if depth > 5 || rt == nil || resID == 0 {
		return nil
	}
	cands := rt.entries[resID]
	var paths []string
	seen := make(map[string]struct{})
	for _, c := range cands {
		switch c.dataType {
		case typeString:
			p := getPoolStr(rt.globalStrings, int(c.data))
			if p != "" {
				if _, ok := seen[p]; !ok {
					seen[p] = struct{}{}
					paths = append(paths, p)
				}
			}
		case typeReference:
			if c.data != resID {
				for _, p := range rt.resolvePaths(c.data, depth+1) {
					if _, ok := seen[p]; !ok {
						seen[p] = struct{}{}
						paths = append(paths, p)
					}
				}
			}
		}
	}
	return paths
}

func extractAPKIcon(allFiles []*zip.File, byName map[string]*zip.File, rt *resourceTable, iconPath string, iconResID uint32, roundIconPath string, roundIconResID uint32) []byte {
	var candidateFiles []*zip.File
	addPath := func(p string) {
		p = strings.TrimPrefix(p, "/")
		if f, ok := byName[p]; ok {
			candidateFiles = append(candidateFiles, f)
		}
	}

	if iconPath != "" {
		addPath(iconPath)
	}
	if iconResID != 0 && rt != nil {
		for _, p := range rt.resolvePaths(iconResID, 0) {
			addPath(p)
		}
	}
	if roundIconPath != "" {
		addPath(roundIconPath)
	}
	if roundIconResID != 0 && rt != nil {
		for _, p := range rt.resolvePaths(roundIconResID, 0) {
			addPath(p)
		}
	}

	if pngBytes := pickLargestRasterIcon(candidateFiles); len(pngBytes) > 0 {
		return pngBytes
	}

	// Fallback: search standard mipmap/drawable launcher icons inside res/
	var fallbackPrimary []*zip.File
	var fallbackSecondary []*zip.File
	for _, f := range allFiles {
		lower := strings.ToLower(f.Name)
		if !strings.HasPrefix(lower, "res/") {
			continue
		}
		if !strings.HasSuffix(lower, ".png") && !strings.HasSuffix(lower, ".webp") {
			continue
		}
		base := path.Base(lower)
		if strings.Contains(base, "ic_launcher") {
			if strings.Contains(base, "background") || strings.Contains(base, "monochrome") {
				fallbackSecondary = append(fallbackSecondary, f)
			} else {
				fallbackPrimary = append(fallbackPrimary, f)
			}
		}
	}

	if pngBytes := pickLargestRasterIcon(fallbackPrimary); len(pngBytes) > 0 {
		return pngBytes
	}
	return pickLargestRasterIcon(fallbackSecondary)
}

func pickLargestRasterIcon(files []*zip.File) []byte {
	var (
		bestImg   image.Image
		bestScore int64
	)

	for _, f := range files {
		lower := strings.ToLower(f.Name)
		if !strings.HasSuffix(lower, ".png") && !strings.HasSuffix(lower, ".webp") {
			continue
		}
		raw, err := readZipFile(f, 8*1024*1024)
		if err != nil {
			continue
		}
		img, err := decodeRasterIcon(raw, lower)
		if err != nil {
			continue
		}
		b := img.Bounds()
		w, h := b.Dx(), b.Dy()
		if w <= 0 || h <= 0 {
			continue
		}
		score := int64(w) * int64(h)
		if w == h {
			score *= 2
		}
		if score > bestScore {
			bestScore = score
			bestImg = img
		}
	}

	if bestImg == nil {
		return nil
	}

	var out bytes.Buffer
	if err := png.Encode(&out, bestImg); err != nil {
		return nil
	}
	return out.Bytes()
}

func decodeRasterIcon(raw []byte, lowerName string) (image.Image, error) {
	if strings.HasSuffix(lowerName, ".webp") {
		return webp.Decode(bytes.NewReader(raw))
	}
	return png.Decode(bytes.NewReader(raw))
}

func fallbackAppName(origFilename, pkgName string) string {
	if origFilename != "" {
		base := filepath.Base(origFilename)
		ext := filepath.Ext(base)
		stem := strings.TrimSpace(strings.TrimSuffix(base, ext))
		if stem != "" {
			return stem
		}
	}
	if pkgName != "" {
		parts := strings.Split(pkgName, ".")
		last := strings.TrimSpace(parts[len(parts)-1])
		if last != "" {
			return last
		}
		return pkgName
	}
	return "Android App"
}

func readZipFile(f *zip.File, maxBytes int64) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(io.LimitReader(rc, maxBytes))
}
